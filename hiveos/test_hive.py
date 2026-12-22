#!/usr/bin/env python3
"""Checks how the HiveOS launcher looks after its miner processes, with a stub in place of the miner.
Needs neither a card nor a network: python3 hiveos/test_hive.py"""
import importlib.util
import json
import os
from pathlib import Path
import shutil
import signal
import sys
import tempfile
import threading
import time
import unittest

HERE = Path(__file__).resolve().parent
# The stub reads what to do from behaviour.json: for each lane a list with one entry per start (the
# last one repeats), how many seconds to run before it exits; null = until it is stopped.
STUB = '''#!%s
import json, pathlib, sys, time
base = pathlib.Path(__file__).parent
lane = 'cpu' if '--cpu=true' in sys.argv else 'gpu'
runs = base/('runs-'+lane)
n = len(runs.read_text()) if runs.exists() else 0
runs.write_text('x'*(n+1))
plan = json.loads((base/'behaviour.json').read_text())[lane]
print('speed '+('CPU 5.0 kH/s' if lane == 'cpu' else 'GPU0 500.0 kH/s')+' accepted 3, rejected 1, blocks 1', flush=True)
wait = plan[min(n, len(plan)-1)]
time.sleep(1000 if wait is None else wait)
sys.exit(1)
''' % sys.executable
CARDS = {'amd:0': dict(pci='0000:01:00.0', uuid='', bus=1, group='amd', index='0')}
CFG = dict(address='tpowm1x', pool='127.0.0.1:1', worker='w', password='x', threads=1, devices='', cpu=True, gpu=True)


class Launcher(unittest.TestCase):
    def setUp(self):
        self.dir = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.dir)
        for f in ('hive.py', 'phone.py'):
            shutil.copy(HERE/f, self.dir)
        (self.dir/'VERSION').write_text('0')
        (self.dir/'powmachina-miner').write_text(STUB)
        (self.dir/'powmachina-miner').chmod(0o755)
        os.environ.update(POWM_KEY_DIR=str(self.dir/'keys'), POWM_LOG_FILE=str(self.dir/'log'))
        sys.path.insert(0, str(self.dir))
        self.addCleanup(sys.path.remove, str(self.dir))
        sys.modules.pop('phone', None)
        spec = importlib.util.spec_from_file_location('hive', self.dir/'hive.py')
        self.hive = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.hive)
        self.hive.RESTART_FIRST, self.hive.RESTART_MAX, self.hive.RESTART_WELL = .3, .6, 600

    def supervise(self, plan, groups, until=lambda: False, limit=60):
        """Runs the launcher; `until` ends it with SIGTERM, as HiveOS does. Says whether it had to."""
        (self.dir/'behaviour.json').write_text(json.dumps(plan))
        done, stopped = threading.Event(), []

        def watch():
            end = time.monotonic()+limit
            while not done.wait(.02):
                late = time.monotonic() > end
                if late or until():
                    stopped.append('late' if late else 'asked')
                    os.kill(os.getpid(), signal.SIGTERM)
                    return
        t = threading.Thread(target=watch)
        t.start()
        try:
            code = self.hive.supervise(CFG, CARDS, groups, None)
        finally:
            done.set()
            t.join()
        self.assertNotIn('late', stopped, self.log())
        return code, bool(stopped)

    def log(self):
        return (self.dir/'log').read_text()

    def runs(self, lane):
        f = self.dir/('runs-'+lane)
        return len(f.read_text()) if f.exists() else 0

    def test_one_of_two_is_started_again(self):
        seen = []

        def until():
            try:
                s = self.hive.stats()
            except (OSError, ValueError, KeyError):
                return False
            seen.append((s['hs'], s.get('hs2'), s['ar'], s.get('ar2')))
            return self.runs('gpu') == 3 and s['hs'] == [500.0] and s['ar'][0] == 9
        code, stopped = self.supervise({'gpu': [.3, .3, None], 'cpu': [None]}, {'amd': {'0': 'amd:0'}, 'cpu': {}}, until)
        self.assertEqual((code, stopped), (0, True))
        self.assertEqual((self.runs('gpu'), self.runs('cpu')), (3, 1), self.log())
        # While it is down its card reports 0 and the CPU its speed; what was accepted never goes back.
        self.assertTrue(any(hs == [0] and hs2 == [5.0] for hs, hs2, _, _ in seen), seen)
        accepted = [ar[0] for _, _, ar, _ in seen]
        self.assertEqual(accepted, sorted(accepted))
        self.assertEqual(seen[-1][2:], ([9, 3], [3, 1]))

    def test_the_launcher_ends_when_nothing_runs(self):
        code, stopped = self.supervise({'gpu': [.1], 'cpu': [None]}, {'amd': {'0': 'amd:0'}})
        self.assertEqual((code, stopped, self.runs('gpu')), (1, False, 1))

    def test_the_launcher_ends_when_the_last_one_goes_too(self):
        self.hive.RESTART_FIRST = self.hive.RESTART_MAX = 60
        code, stopped = self.supervise({'gpu': [.1], 'cpu': [.5]}, {'amd': {'0': 'amd:0'}, 'cpu': {}})
        self.assertEqual((code, stopped, self.runs('gpu')), (1, False, 1))

    def test_the_launcher_ends_when_nothing_can_start(self):
        (self.dir/'powmachina-miner').chmod(0o644)
        code, stopped = self.supervise({}, {'amd': {'0': 'amd:0'}, 'cpu': {}})
        self.assertEqual((code, stopped), (1, False))

    def waits(self):
        return [int(x.rsplit(' ', 2)[1]) for x in self.log().splitlines() if 'starting it again in' in x]

    def test_the_wait_grows_to_a_limit_and_starts_over(self):
        self.hive.RESTART_FIRST, self.hive.RESTART_MAX, self.hive.RESTART_WELL = 5, 30, 600
        ahead = {'waits': 0, 'well': 0}

        class Clock:  # the launcher's clock, which the test moves on past every wait
            def __getattr__(self, name):
                return getattr(time, name)

            @staticmethod
            def monotonic():
                return time.monotonic()+sum(ahead.values())
        self.hive.time = Clock()

        def until():
            ahead['waits'] = 30*len(self.waits()) if (self.dir/'log').exists() else 0
            if self.runs('gpu') == 6:
                ahead['well'] = 600
            return self.runs('gpu') == 7
        self.supervise({'gpu': [.01, .01, .01, .01, .01, 2, None], 'cpu': [None]},
                       {'amd': {'0': 'amd:0'}, 'cpu': {}}, until)
        self.assertEqual(self.waits(), [5, 10, 20, 30, 30, 5])

    def test_stopping_ends_every_child(self):
        self.supervise({'gpu': [None], 'cpu': [None]}, {'amd': {'0': 'amd:0'}, 'cpu': {}},
                       lambda: self.runs('gpu') and self.runs('cpu'))
        self.assertEqual(json.loads((self.dir/'stats.json').read_text())['pids'], {})


if __name__ == '__main__':
    unittest.main()
