"""Read the AMD runtime's index to PCI mapping for Hive's sensors only."""
import ctypes as c
import json
import re


def mapping():
    for path in ('libamdhip64.so.7', 'libamdhip64.so.6', 'libamdhip64.so',
                 '/opt/rocm/lib/libamdhip64.so.7', '/opt/rocm/lib/libamdhip64.so.6'):
        try:
            hip = c.CDLL(path)
            break
        except OSError:
            continue
    else:
        return {}
    count = c.c_int()
    if hip.hipInit(0) or hip.hipGetDeviceCount(c.byref(count)):
        return {}
    devices = {}
    for idx in range(count.value):
        buf = c.create_string_buffer(32)
        if hip.hipDeviceGetPCIBusId(buf, len(buf), idx):
            continue
        pci = buf.value.decode('ascii').lower()
        match = re.fullmatch(r'[0-9a-f]{4}:([0-9a-f]{2}):[0-9a-f]{2}\.[0-7]', pci)
        if match:
            devices[str(idx)] = dict(pci=pci, bus=int(match[1], 16))
    return devices


if __name__ == '__main__':
    print(json.dumps(mapping()))
