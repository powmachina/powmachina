"""HiveOS launcher for the PowMachina Linux miner.

By SuprTrupr, used with permission. It starts the unmodified miner once per GPU plugin (AMD,
NVIDIA, Pascal/Volta) and once for the CPU, and reports all of them to HiveOS as one.
"""
from contextlib import ExitStack
import queue
from phone import PhoneLogin
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import urlsplit

BASE = Path(__file__).resolve().parent
VERSION = (BASE/'VERSION').read_text().strip()
# HiveOS deletes the package directory when it installs another version, so the finality keys live
# outside it. Losing one costs its seat in the finality quorum.
KEYS = Path(os.environ.get('POWM_KEY_DIR') or '/var/lib/powmachina')
# A miner process that exits while others run is started again after this many seconds, twice as many
# after every further exit, up to the maximum. One that has run for WELL counts as healthy again.
RESTART_FIRST, RESTART_MAX, RESTART_WELL = 5, 300, 600
PLUGINS = {'amd':'libpowm-hip.so', 'cuda':'libpowm-cuda.so', 'volta':'libpowm-cuda-pascal.so'}


def atomic(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=path.name+'.', dir=path.parent)
    try:
        with os.fdopen(fd, 'w') as f:
            json.dump(value, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


def address_valid(address):
    if not isinstance(address, str) or not re.fullmatch(r't?powm1q[a-z0-9]{58}', address):
        return False
    hrp, data = address.rsplit('1', 1)
    try:
        values = [ord(c) >> 5 for c in hrp] + [0] + [ord(c) & 31 for c in hrp] + ['qpzry9x8gf2tvdw0s3jn54khce6mua7l'.index(c) for c in data]
    except ValueError:
        return False
    chk = 1
    for value in values:
        top = chk >> 25
        chk = ((chk & 0x1ffffff) << 5) ^ value
        for i, g in enumerate((0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3)):
            if top >> i & 1:
                chk ^= g
    return chk == 0x2bc830a3


def validate(cfg):
    if not isinstance(cfg, dict) or set(cfg) - {'address', 'pool', 'worker', 'password', 'devices', 'cpu', 'gpu', 'threads'}:
        raise ValueError('Unknown configuration keys; use config.example.json.')
    c = dict(pool='', worker='HiveRig', password='', devices='', cpu=False, gpu=True, threads=0)
    c.update(cfg)
    if not address_valid(c.get('address')):
        raise ValueError('Enter a valid powm1 (mainnet) or tpowm1 (testnet) payout address.')
    if not isinstance(c['pool'], str):
        raise ValueError('Stratum address must be text.')
    url = c['pool'].strip()
    if '://' not in url:
        url = 'stratum+tcp://' + url
    try:
        u = urlsplit(url)
        if not (u.scheme in ('stratum+tcp', 'stratum+ssl') and u.hostname and u.port and u.username is None
                and not u.password and not u.query and not u.fragment and u.path in ('', '/')
                and re.fullmatch(r'[A-Za-z0-9_.:-]+',u.hostname) and not any(ord(ch) < 33 for ch in url)):
            raise ValueError()
        host = '['+u.hostname+']' if ':' in u.hostname else u.hostname
        c['pool'] = '%s://%s:%d' % (u.scheme, host, u.port)
    except ValueError:
        raise ValueError('Use one stratum+tcp://host:port or stratum+ssl://host:port address, without credentials in the URL.') from None
    if not isinstance(c['worker'], str) or not re.fullmatch(r'[A-Za-z0-9_-]{1,48}', c['worker']):
        raise ValueError('Worker name: 1–48 letters, digits, hyphens or underscores.')
    if not isinstance(c['password'], str) or not re.fullmatch(r'(?:[0-9a-fA-F]{64}|x)?', c['password']):
        raise ValueError('Use 64 hex digits for a paired phone, or x for a node without a password.')
    if type(c['cpu']) is not bool or type(c['gpu']) is not bool:
        raise ValueError('cpu and gpu must be JSON booleans (true or false).')
    if not c['cpu'] and not c['gpu']:
        raise ValueError('Enable CPU or GPU. To stop both, stop the miner in HiveOS.')
    validate_threads(c['threads'])
    selectors(c['devices'])
    return c


def validate_threads(value):
    if type(value) is not int or value < 0 or value > (os.cpu_count() or 1):
        raise ValueError('threads must be 0 (auto) or a positive integer up to the number of logical CPUs.')
    return value


def selectors(value):
    if not isinstance(value, str):
        raise ValueError('Devices must be text.')
    if value in ('', 'all'):
        return []
    entries = value.split(',')
    if any(not re.fullmatch(r'(?:(?:amd|nvidia):)?(?:0|[1-9][0-9]{0,2})', i) for i in entries):
        raise ValueError('Use all, 0,1 or amd:0,nvidia:0.')
    if len(set(entries)) != len(entries):
        raise ValueError('Duplicate GPU indexes.')
    return entries


def configure():
    # Hive variables arrive as strings, not executable extra arguments.
    extra = json.loads(os.environ.get('CUSTOM_USER_CONFIG') or '{}')
    if not isinstance(extra, dict) or set(extra) - {'devices', 'worker', 'cpu', 'gpu', 'threads'}:
        raise ValueError('Extra config accepts only cpu, gpu, threads, devices and worker in JSON.')
    template = os.environ.get('CUSTOM_TEMPLATE', '').strip()
    address, separator, worker = template.partition('.')
    cfg = dict(address=address, pool=os.environ.get('CUSTOM_URL') or '',
               password=os.environ.get('CUSTOM_PASS', '').strip(),
               worker=worker if separator else os.environ.get('WORKER_NAME') or 'HiveRig')
    cfg.update(extra)
    cfg = validate(cfg)
    # Hive can display CUSTOM_CONFIG_FILENAME. Only point it at a sanitized copy.
    atomic(BASE/'settings.json', dict(cfg, password='[hidden]' if len(cfg['password']) == 64 else 'x'))
    atomic(BASE/'config.json', cfg)
    print('PowMachina settings saved for', network(cfg), '· CPU',(cfg['threads'] or 'auto') if cfg['cpu'] else 'off', '· GPU', (cfg['devices'] or 'all') if cfg['gpu'] else 'off')


def network(cfg):
    return 'testnet' if cfg['address'].startswith('tpowm1') else 'mainnet'


def executable():
    return [str(BASE/'powmachina-miner')]


def cpu_args(threads):
    args = executable() + ['--cpu=true', '--gpu=off']
    if validate_threads(threads):
        args.append('--threads='+str(threads))
    return args


def gpu_args(devices, group='amd'):
    args = executable() + ['--cpu=false', '--gpu=on', '--cuda-lib='+str(BASE/PLUGINS[group])]
    if devices:
        args.append('--gpu-devices='+devices)
    return args


def finality_key(name):
    """The path of a finality key. A key an older package kept in its own directory moves here, its
    record of the last signed block first: a key without the record could sign a second block at
    the same height, and the network stops counting a key that does."""
    KEYS.mkdir(mode=0o700, parents=True, exist_ok=True)
    key, old = KEYS/name, BASE/name
    if not key.exists() and old.is_file() and not old.is_symlink():
        for src, dst in ((Path(str(old)+'.signed'), Path(str(key)+'.signed')), (old, key)):
            if not src.is_file():
                continue
            fd, tmp = tempfile.mkstemp(prefix=dst.name+'.', dir=KEYS)
            with os.fdopen(fd, 'wb') as f:
                f.write(src.read_bytes())
                f.flush()
                os.fsync(f.fileno())
            os.replace(tmp, dst)
        # One key must never be used in two places.
        old.rename(str(old)+'.moved')
    return str(key)


def miner_args(cfg, endpoint=None, group='amd'):
    net = network(cfg)
    suffix = '' if group == 'amd' else '-'+group
    args = cpu_args(cfg['threads']) if group == 'cpu' else gpu_args(cfg['devices'], group)
    return args + [
        '--testnet='+str(net == 'testnet').lower(), '--address='+cfg['address'],
        '--pool='+(endpoint or cfg['pool']), '--worker='+cfg['worker'],
        '--finality-key='+finality_key('finality-'+net+suffix+'.key')]


def child_env(devices=None):
    # Keep upstream tuning defaults and Hive's GPU visibility.
    env = {k:v for k,v in os.environ.items()
           if not k.startswith(('POWM_', 'CUSTOM_')) and k != 'HSA_OVERRIDE_GFX_VERSION'}
    if (BASE/'lib/libamdhip64.so.6').is_file():
        env['LD_LIBRARY_PATH'] = str(BASE/'lib') + ((':'+env['LD_LIBRARY_PATH']) if env.get('LD_LIBRARY_PATH') else '')
    if devices is not None:
        env['CUDA_VISIBLE_DEVICES'] = ','.join(devices)
    return env


def parse_speed(line):
    if 'speed ' not in line:
        return None
    rates = {i: float(n)*{'': .001, 'k': 1, 'M': 1000, 'G': 1000000}[unit]
             for i, n, unit in re.findall(r'GPU(\d+) ([0-9]+(?:\.[0-9]+)?) ([kMG]?)H/s', line)}
    cpu = re.search(r'\bCPU ([0-9]+(?:\.[0-9]+)?) ([kMG]?)H/s', line)
    if cpu:
        rates['cpu'] = float(cpu[1])*{'': .001, 'k': 1, 'M': 1000, 'G': 1000000}[cpu[2]]
    counts = re.search(r'accepted (\d+), rejected (\d+), blocks (\d+)', line)
    if not rates or not counts:
        return None
    return dict(rates=rates, ar=[int(counts[1]), int(counts[2])], blocks=int(counts[3]), sample=time.time())


def detect(vendor):
    try:
        p = subprocess.run([sys.executable,str(BASE/'detect.py'),vendor],
            env=child_env(),capture_output=True,timeout=25,check=False,text=True,errors='replace')
        if p.stderr.strip() and (p.returncode == 0 or Path('/dev/nvidiactl').exists()):
            print(vendor, p.stderr.strip()[:300], file=sys.stderr)
        if p.returncode:
            return {}
        return json.loads(p.stdout)
    except (OSError,ValueError,subprocess.TimeoutExpired) as e:
        print(vendor,'detection failed:',e,file=sys.stderr)
        return {}


def inventory():
    cards = {}
    seen = set()
    for vendor in ('amd','nvidia'):
        detected = detect(vendor)
        if not detected and Path('/dev/kfd' if vendor=='amd' else '/dev/nvidiactl').exists():
            print('No GPUs detected by',vendor,'driver. Check device visibility.',file=sys.stderr)
        for index, info in detected.items():
            group = 'amd'
            if vendor == 'nvidia':
                sm = info['sm']
                if sm in (60,61,70):
                    group = 'volta'
                elif sm >= 75:
                    group = 'cuda'
                else:
                    print('Skipping unsupported NVIDIA GPU %s (sm_%s)' % (index,sm),file=sys.stderr)
                    continue
            if info['pci'] in seen:
                raise ValueError('Duplicate PCI address '+info['pci'])
            seen.add(info['pci'])
            cards[vendor+':'+index] = dict(info,group=group,index=index)
    return cards


def plan(cards, wanted):
    if not cards:
        raise ValueError('No supported GPU visible. Check AMD /dev/kfd or NVIDIA driver (proprietary for TITAN V).')
    # Preserve old numeric AMD selections on mixed rigs, including rx6600.sh.
    default = 'amd' if any(k.startswith('amd:') for k in cards) else 'nvidia'
    names = [s if ':' in s else default+':'+s for s in selectors(wanted)] or list(cards)
    if len(set(names)) != len(names):
        raise ValueError('Duplicate GPU selection.')
    missing = set(names)-set(cards)
    if missing:
        raise ValueError('Unavailable GPU: '+', '.join(sorted(missing)))
    groups = {}
    for name in names:
        card = cards[name]
        group = card['group']
        members = groups.setdefault(group,{})
        # The HIP runtime retains its original indices. CUDA reindexes the
        # UUID list for each process, starting at zero.
        index = card['index'] if group=='amd' else str(len(members))
        members[index] = name
    return groups


def pump(tag, child, q):
    with child.stdout:
        try:
            for line in child.stdout:
                q.put((tag,line))
        finally:
            q.put((tag,None))


def run(seconds=None, selection=''):
    cfg = None
    if seconds is None:
        cfg = validate(json.loads((BASE/'config.json').read_text()))
        selection = cfg['devices']
    cards, groups = {}, {}
    if cfg is None or cfg['gpu']:
        cards = inventory()
        groups = plan(cards,selection)
    if cfg and cfg['cpu']:
        # Exactly one CPU process even when three GPU plugins are in use.
        groups['cpu'] = {}
    for group, members in groups.items():
        for local,name in members.items():
            card = cards[name]
            print(name,card.get('name',''),card['pci'],'->',PLUGINS[group], 'GPU'+local,flush=True)
    if seconds == 0:
        return 0
    return supervise(cfg, cards, groups, seconds)


def supervise(cfg, cards, groups, seconds):
    mining = cfg is not None
    events = queue.Queue()
    children, samples, results = {}, {}, {}
    # commands: how each group is started; begun: when it was last; due: when it is started again;
    # exits: how many times in a row it went down; past: what its earlier processes had accepted.
    commands, begun, due, exits, past = {}, {}, {}, {}, {}
    failed = stopping = False
    state = dict(start=time.time(), sample=0, rates={}, ar=[0,0], blocks=0, cards={})
    # Hive indexes are global to this launch. Backend-local GPU0 can occur
    # once in each process. Use the PCI address to disambiguate them.
    slots = {}
    for group, members in groups.items():
        for local, name in members.items():
            slot = str(len(slots))
            slots[group,local] = slot
            state['cards'][slot] = dict(cards[name],device=name)

    def total(group):
        """What a group had accepted and rejected and the blocks it found, over all its processes."""
        ar, found = past.get(group, ([0,0],0))
        now = samples.get(group)
        return ([x+y for x,y in zip(ar,now['ar'])], found+now['blocks']) if now else (ar, found)

    def publish():
        if not mining:
            return
        now = time.time()
        rates, counts, blocks = {}, [0,0], 0
        for group in groups:
            ar, found = total(group)
            counts = [x+y for x,y in zip(counts,ar)]
            blocks += found
            if group in children and group in samples:
                for local,rate in samples[group]['rates'].items():
                    if (group,local) in slots:
                        rates[slots[group,local]] = rate
        if 'cpu' in groups:
            cpu = samples.get('cpu', {})
            ar, found = total('cpu')
            state['cpu'] = dict(rate=cpu.get('rates',{}).get('cpu',0) if 'cpu' in children else 0,
                                sample=cpu.get('sample',0), ar=ar,
                                blocks=found, threads=cfg['threads'])
        state.update(sample=now if rates else 0, rates=rates, ar=counts, blocks=blocks,
            stamps={slots[g,i]:samples[g]['sample'] for g,i in slots if g in samples},
            pids={g:p.pid for g,p in children.items()})
        atomic(BASE/'stats.json',state)

    def stop(*_):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGTERM,stop)
    signal.signal(signal.SIGINT,stop)
    with ExitStack() as stack:
        log = None
        if mining:
            logpath=Path(os.environ.get('POWM_LOG_FILE','/var/log/miner/powmachina/miner.log'))
            logpath.parent.mkdir(parents=True,exist_ok=True)
            log = stack.enter_context(logpath.open('w',buffering=1))
            publish()

        def output(group,line):
            if mining and len(cfg['password']) == 64:
                line=line.replace(cfg['password'],'[redacted]')
            line='['+group+'] '+line.rstrip()
            if log:
                print(line,file=log)
            print(line,flush=True)

        def launch(group):
            nonlocal failed
            args, env = commands[group]
            begun[group] = time.monotonic()
            try:
                child=subprocess.Popen(args,env=env,stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True,errors='replace',bufsize=1)
            except OSError as e:
                output(group,'Failed to start: '+str(e))
                failed=True
                down(group)
                return
            children[group]=child
            threading.Thread(target=pump,args=(group,child,events),daemon=True).start()

        def down(group):
            """Plans the restart of a group that is not running. When none is, the launcher ends
            instead and HiveOS starts everything again."""
            if not mining:
                return
            past[group] = total(group)
            samples.pop(group,None)
            if time.monotonic()-begun[group] >= RESTART_WELL:
                exits[group] = 0
            exits[group] = exits.get(group,0)+1
            wait = min(RESTART_FIRST*2**min(exits[group]-1,20), RESTART_MAX)
            due[group] = time.monotonic()+wait

        try:
            for group, members in groups.items():
                if stopping:
                    break
                ids=','.join(members)
                uuids=None if group in ('amd','cpu') else [cards[n]['uuid'] for n in members.values()]
                if mining:
                    worker = cfg['worker']
                    if len(groups)>1:
                        worker = worker[:41]+'-'+group
                    settings = dict(cfg,devices=ids,worker=worker)
                    endpoint = None
                    if cfg['password'] not in ('','x'):
                        endpoint=stack.enter_context(PhoneLogin(settings))
                    args=miner_args(settings,endpoint,group)
                    desc = ('RandomX lane C, threads '+str(cfg['threads'] or 'auto')
                            if group == 'cpu' else PLUGINS[group])
                    output(group,'Starting '+worker+' · '+network(cfg)+' · '+desc)
                else:
                    args=gpu_args(ids,group)+['--benchmark=%ds'%seconds]
                commands[group]=(args,child_env(uuids))
                launch(group)
            publish()
            while children and not stopping:
                for group in [g for g,at in due.items() if at <= time.monotonic()]:
                    del due[group]
                    output(group,'Starting again')
                    launch(group)
                    publish()
                try:
                    group,line=events.get(timeout=.25)
                except queue.Empty:
                    continue
                if line is None:
                    child=children.pop(group)
                    try:
                        code=child.wait(timeout=10)
                    except subprocess.TimeoutExpired: # it closed its output and hangs
                        child.kill()
                        code=child.wait()
                    if mining or code:
                        output(group,'Miner exited (%d)'%code)
                        failed=True
                    down(group)
                    if due.get(group) and children:
                        output(group,'The others mine on; starting it again in %d s'%round(due[group]-time.monotonic()))
                    publish()
                    continue
                output(group,line)
                if mining:
                    update=parse_speed(line)
                    if update:
                        samples[group]=update
                        publish()
                else:
                    match=re.search(r'benchmark GPU (\d+) .* \(lane G\): ([0-9.]+) ([kMG]?)H/s',line)
                    if match and (group,match[1]) in slots:
                        results[group,match[1]]=float(match[2])*{'':.001,'k':1,'M':1000,'G':1000000}[match[3]]
            if not mining and not stopping:
                for key in slots:
                    name=groups[key[0]][key[1]]
                    if key not in results:
                        output(name,'Missing benchmark result')
                        failed=True
                    else:
                        output(name,'%.3f kH/s'%results[key])
                if results:
                    output('total','%.3f kH/s (%d/%d GPUs)'%(sum(results.values()),len(results),len(slots)))
            return 0 if stopping else int(failed)
        finally:
            for child in children.values():
                if child.poll() is None:
                    child.terminate()
            deadline=time.monotonic()+10
            for child in children.values():
                try:
                    child.wait(timeout=max(0,deadline-time.monotonic()))
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.wait()
            children.clear()
            publish()


def stats():
    try:
        state = json.loads((BASE/'stats.json').read_text())
    except (OSError, ValueError):
        state = {}
    fresh = time.time() - state.get('sample', 0) < 90
    cards = state.get('cards', {})
    keys = sorted(set(cards) | set(state.get('rates', {})), key=int)
    temps, fans = [], []
    nv = {}
    if any(c.get('group') in ('cuda','volta') for c in cards.values()):
        try:
            rows = subprocess.check_output(['nvidia-smi','--query-gpu=pci.bus_id,temperature.gpu,fan.speed',
                '--format=csv,noheader,nounits'],stderr=subprocess.DEVNULL,text=True,timeout=2)
            for row in rows.splitlines():
                pci, temp, fan = [v.strip() for v in row.split(',')]
                nv[pci.lower()[-12:]] = (int(temp) if temp.isdigit() else None, int(fan) if fan.isdigit() else None)
        except (OSError,ValueError,subprocess.SubprocessError):
            pass
    for key in keys:
        if key not in cards:
            temps.append(None)
            fans.append(None)
            continue
        sensor = Path('/sys/bus/pci/devices')/cards[key]['pci']/'hwmon'
        temp, fan = nv.get(cards[key]['pci'],(None,None))
        for hw in sensor.glob('hwmon*'):
            try:
                temp = int((hw/'temp1_input').read_text())/1000
            except (OSError, ValueError):
                pass
            try:
                fan = round(100*int((hw/'pwm1').read_text())/int((hw/'pwm1_max').read_text()))
            except (OSError, ValueError, ZeroDivisionError):
                pass
        temps.append(temp); fans.append(fan)
    buses = [cards[i]['bus'] for i in keys] if all(i in cards for i in keys) else []
    report = dict(hs=[state.get('rates', {}).get(i, 0) if fresh and time.time()-state.get('stamps',{}).get(i,state.get('sample',0))<90 else 0 for i in keys], hs_units='khs',
                bus_numbers=buses, temp=temps, fan=fans,
                ar=state.get('ar', [0, 0]), uptime=max(0, int(time.time()-state.get('start', time.time()))),
                algo='machinahash', ver=VERSION)
    # Keep lane C out of GPU PCI slots and out of the lane G hashrate.
    if 'cpu' in state:
        cpu = state['cpu']
        rate = cpu['rate'] if time.time() - cpu['sample'] < 90 else 0
        if keys:
            report.update(algo2='randomx', hs2=[rate], hs_units2='khs', ar2=cpu['ar'])
            report['ar'] = [a-b for a,b in zip(report['ar'],cpu['ar'])]
        else:
            report.update(algo='randomx', hs=[rate], temp=[None], fan=[None])
    return report


if __name__ == '__main__':
    try:
        action = sys.argv[1] if len(sys.argv) > 1 else 'help'
        if action == 'config':
            configure()
        elif action == 'run':
            sys.exit(run())
        elif action == 'devices':
            sys.exit(run(0))
        elif action == 'benchmark':
            seconds = int(sys.argv[3]) if len(sys.argv)>3 else 60
            if not 1 <= seconds <= 86400:
                raise ValueError('Benchmark duration must be 1–86400 seconds.')
            if sys.argv[2:3] == ['cpu']:
                threads = int(sys.argv[4]) if len(sys.argv)>4 else 0
                args = cpu_args(threads) + ['--benchmark=%ds'%seconds]
                os.execve(args[0], args, child_env())
            sys.exit(run(seconds,sys.argv[2] if len(sys.argv)>2 else 'all'))
        elif action == 'stats':
            print(json.dumps(stats()))
        else:
            raise ValueError('Usage: hive.py config|run|stats|devices|benchmark [cpu|all|amd:0,nvidia:0] [seconds] [threads]')
    except (ValueError, OSError, KeyError) as error:
        # Do not echo config contents or raw JSON parser errors.
        print('PowMachina: '+ ('Invalid JSON settings.' if isinstance(error, json.JSONDecodeError) else str(error)), file=sys.stderr)
        sys.exit(1)
