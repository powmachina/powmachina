"""Optional loopback login adapter. v1.0.3 has a fixed Stratum password of x."""
import json
import select
import socket
import ssl
import sys
import threading
from urllib.parse import urlsplit


class PhoneLogin:
    def __init__(self, cfg):
        self.target = urlsplit(cfg['pool'])
        self.login = cfg['address'] + '.' + cfg['worker']
        self.password = cfg['password']
        self.closed = threading.Event()

    def __enter__(self):
        self.listener = socket.socket()
        self.listener.bind(('127.0.0.1', 0))
        self.listener.listen(2)
        self.listener.settimeout(0.5)
        self.thread = threading.Thread(target=self.serve, daemon=True)
        self.thread.start()
        return 'stratum+tcp://127.0.0.1:%d' % self.listener.getsockname()[1]

    def __exit__(self, *_):
        self.closed.set()
        self.listener.close()
        self.thread.join(timeout=1)

    def serve(self):
        while not self.closed.is_set():
            try:
                client, _ = self.listener.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            try:
                with client:
                    self.session(client)
            except (OSError, ValueError, RecursionError) as exc:
                # Do not log request data or the password.
                print('Paired Stratum connection failed:', type(exc).__name__, file=sys.stderr, flush=True)

    def session(self, client):
        client.settimeout(8)
        head = bytearray()
        while b'\n' not in head:
            chunk = client.recv(4096)
            if not chunk or len(head) + len(chunk) > 16384:
                return
            head.extend(chunk)
        first, _, tail = head.partition(b'\n')
        message = json.loads(first)
        params = message.get('params') if isinstance(message, dict) else None
        if (not isinstance(params, dict) or message.get('method') != 'login'
                or params.get('login') != self.login or params.get('pass') != 'x'):
            raise ValueError('Unexpected login')
        params['pass'] = self.password
        host = self.target.hostname
        with socket.create_connection((host, self.target.port), timeout=10) as raw:
            if self.target.scheme == 'stratum+ssl':
                remote = ssl.create_default_context().wrap_socket(raw, server_hostname=host)
            else:
                remote = raw
            with remote:
                remote.sendall(json.dumps(message, separators=(',', ':')).encode()+b'\n'+tail)
                # After the login, forward both directions unchanged, including finality.
                while not self.closed.is_set():
                    if isinstance(remote, ssl.SSLSocket) and remote.pending():
                        ready = [remote]
                    else:
                        ready, _, _ = select.select([client, remote], [], [], 0.5)
                    for source in ready:
                        data = source.recv(65536)
                        if not data:
                            return
                        (remote if source is client else client).sendall(data)
