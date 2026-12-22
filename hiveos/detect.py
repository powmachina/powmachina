"""Query each driver in an isolated process. Preserve its visible GPU indexes."""
import ctypes as c
import json
import re
import sys
import uuid

import pci


def amd():
    devices = pci.mapping()
    if not devices:
        return {}
    # Use the same library ordering as the bundled plugin.
    for path in ('libamdhip64.so.7','libamdhip64.so.6','libamdhip64.so',
                 '/opt/rocm/lib/libamdhip64.so.7','/opt/rocm/lib/libamdhip64.so.6'):
        try:
            hip = c.CDLL(path)
            break
        except OSError:
            continue
    for i, card in devices.items():
        name = c.create_string_buffer(256)
        if not hip.hipDeviceGetName(name,len(name),int(i)):
            card['name'] = name.value.decode(errors='replace')
    return devices


def nvidia():
    driver = c.CDLL('libcuda.so.1')
    def call(func, *args):
        result = getattr(driver, func)(*args)
        if result:
            raise OSError('%s returned CUDA error %d' % (func, result))
    call('cuInit', 0)
    count = c.c_int()
    call('cuDeviceGetCount', c.byref(count))
    devices = {}
    for i in range(count.value):
        dev, major, minor = c.c_int(), c.c_int(), c.c_int()
        name, bus, uid = c.create_string_buffer(256), c.create_string_buffer(32), c.create_string_buffer(16)
        try:
            call('cuDeviceGet', c.byref(dev), i)
            call('cuDeviceGetName', name, len(name), dev)
            call('cuDeviceComputeCapability', c.byref(major), c.byref(minor), dev)
            call('cuDeviceGetPCIBusId', bus, len(bus), dev)
            call('cuDeviceGetUuid', uid, dev)
            address = bus.value.decode('ascii').lower()
            match = re.fullmatch(r'0*([0-9a-f]{4}):([0-9a-f]{2}):([0-9a-f]{2}\.[0-7])',address)
            if not match:
                raise ValueError('invalid PCI address')
            devices[str(i)] = dict(name=name.value.decode(errors='replace'),
                sm=major.value*10+minor.value, pci=':'.join(match.groups()), bus=int(match[2],16),
                uuid='GPU-'+str(uuid.UUID(bytes=uid.raw)))
        except (OSError,ValueError) as e:
            print('NVIDIA GPU %d: %s' % (i,e),file=sys.stderr)
    return devices


if __name__ == '__main__':
    try:
        print(json.dumps({'amd':amd,'nvidia':nvidia}[sys.argv[1]]()))
    except (OSError,AttributeError) as e:
        print(e,file=sys.stderr)
        sys.exit(1)
