"""Use local HTTP fixtures and an in-process Docker/nginx model. No host commands."""

from concurrent.futures import ThreadPoolExecutor
from dataclasses import replace
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch

from release import Container, DOCKER, GRACE_SECONDS, Host, IMAGE, LEGACY_IMAGE, MARKER, NGINX_MAP
from release import PROTOCOL, Probe, Refusal, SLOTS, inventory, route_text


DIGEST = 'sha256:' + 'a' * 64
NEXT = 'sha256:' + 'b' * 64
TOOLS = ['vector_get_utxos', 'vector_build_marketplace_accept']
TOOL_HASH = inventory(TOOLS)


class LocalProbe(Probe):
    def __init__(self, ports):
        self.hostname = 'release-test.invalid'
        self.token = 'local-test-token'
        self.ports = ports

    def connect(self, port, routed):
        return http.client.HTTPConnection('127.0.0.1', self.ports['proxy' if routed else port], timeout=2)


class Origin(Host):
    def __init__(self, case):
        tmp = tempfile.TemporaryDirectory()
        case.addCleanup(tmp.cleanup)
        base = Path(tmp.name)
        self.route_file = base / 'active-upstream.conf'
        self.route_file.write_text(route_text(3000))
        self.state_file = base / 'release-state.json'
        self.env_file = base / 'env'
        self.bridge = 'fixture-bridge'
        self.live_port = 3000
        self.reloads = []
        self.pulls = []
        self.stops = []
        self.containers = {3000: Container('1' * 64, LEGACY_IMAGE + ':' + '0' * 40, True, True)}
        self.legacy_backup = None
        self.failed_route = None
        self.unready_candidate = False
        self.prepared = True
        self.inflight = threading.Event()
        self.finish = threading.Event()
        self.work = []
        self.ports = {}
        for endpoint in ('proxy', 3000, 3001, 9300, 9301):
            self.listen(case, endpoint)
        self.probe = LocalProbe(self.ports)

    def listen(self, case, endpoint):
        origin = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def respond(self, status, body=b'', kind='application/json', session=None, slot=None):
                self.send_response(status)
                self.send_header('Content-Type', kind)
                self.send_header('Content-Length', str(len(body)))
                if endpoint == 'proxy' and slot is not None:
                    self.send_header(MARKER, f'127.0.0.1:{slot}')
                if session:
                    self.send_header('Mcp-Session-Id', session)
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                port = origin.live_port if endpoint == 'proxy' else endpoint
                if self.path == '/metrics':
                    self.respond(200 if port in (9300, 9301) else 404)
                elif endpoint == 'proxy' and origin.failed_route == port:
                    self.respond(503, slot=port)
                elif self.path == '/health' and port in origin.containers:
                    self.respond(200, b'{"status":"ok","version":"1"}', slot=port)
                else:
                    self.respond(404, slot=port)

            def do_POST(self):
                port = origin.live_port if endpoint == 'proxy' else endpoint
                payload = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                if payload['method'] == 'tools/call':
                    origin.work.append(port)
                    origin.inflight.set()
                    self.respond(200 if origin.finish.wait(3) and origin.containers[port].running else 503, slot=port)
                    return
                if self.headers.get('Authorization') != 'Bearer local-test-token':
                    self.respond(401, slot=port)
                    return
                session = f'fixture-{port}'
                if payload['method'] == 'initialize':
                    result = {'protocolVersion': PROTOCOL}
                elif self.headers.get('Mcp-Session-Id') != session or self.headers.get('Mcp-Protocol-Version') != PROTOCOL:
                    self.respond(404, slot=port)
                    return
                elif payload['method'] == 'notifications/initialized':
                    self.respond(202, slot=port)
                    return
                elif payload['method'] == 'tools/list':
                    names = TOOLS[:1] if port == 3001 and origin.unready_candidate else TOOLS
                    result = {'tools': [{'name': name} for name in names]}
                else:
                    self.respond(400, slot=port)
                    return
                data = json.dumps({'jsonrpc': '2.0', 'id': payload['id'], 'result': result}).encode()
                if port == 3001:
                    self.respond(200, b': heartbeat\r\n\r\ndata: ' + data + b'\r\n\r\n', 'text/event-stream', session, port)
                else:
                    self.respond(200, data, session=session, slot=port)

            def do_DELETE(self):
                self.respond(200, slot=origin.live_port if endpoint == 'proxy' else endpoint)

        listener = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.ports[endpoint] = listener.server_port
        thread = threading.Thread(target=listener.serve_forever, kwargs={'poll_interval': 0.01}, daemon=True)
        thread.start()
        case.addCleanup(thread.join, 1)
        case.addCleanup(listener.server_close)
        case.addCleanup(listener.shutdown)

    def command(self, label, *args, timeout=15):
        if args == ('nginx', '-T', '-q'):
            return (f'# configuration file {self.route_file}:\nworker_shutdown_timeout {GRACE_SECONDS}s;\n'
                    + (NGINX_MAP if self.prepared else ''))
        if args == ('systemctl', 'reload', 'nginx'):
            self.live_port = self.selected()
            self.reloads.append(self.live_port)
            return ''
        if args in (('nginx', '-t', '-q'), ('systemctl', 'is-active', '--quiet', 'nginx'), ('ps', '-eo', 'args=')) or args[0] == 'ss':
            return ''
        assert args[:len(DOCKER)] == DOCKER, label
        op = args[len(DOCKER):]
        if op[0] == 'version':
            return '28.1.0'
        if op[0] == 'network':
            return json.dumps([dict(Driver='bridge', Scope='local', Internal=False, EnableIPv6=False)])
        if op[0] == 'ps':
            for port, (name, _) in SLOTS.items():
                if op[-1] == f'name=^/{name}$':
                    return self.containers[port].id if port in self.containers else ''
        if op[0] in ('container', 'stop', 'rename', 'rm'):
            (port, found), = [(p, c) for p, c in self.containers.items() if c.id in op]
            if op[0] == 'container':
                bindings = {'3000/tcp': [{'HostIp': '127.0.0.1', 'HostPort': str(port)}]}
                if not found.legacy:
                    bindings['9090/tcp'] = [{'HostIp': '127.0.0.1', 'HostPort': str(SLOTS[port][1])}]
                return '\n'.join(map(json.dumps, [found.image, found.running, bindings, {self.bridge: {}}]))
            assert port != self.live_port
            if op[0] == 'stop':
                self.stops.append(port)
                self.containers[port] = replace(found, running=False)
            else:
                if op[0] == 'rename':
                    self.legacy_backup = self.containers[port]
                del self.containers[port]
            return ''
        if op[0] == 'pull':
            self.pulls.append(op[-1])
            return ''
        if op[0] == 'run':
            port = next(p for p, (name, _) in SLOTS.items() if name in op)
            assert port != self.live_port and op[-1] == self.pulls[-1]
            self.containers[port] = Container(op[-1][-64:], op[-1], True, False)
            return ''
        raise AssertionError(f'Unexpected fixture operation: {label}')

    def paid_fixture(self):
        conn = http.client.HTTPConnection('127.0.0.1', self.ports['proxy'], timeout=4)
        try:
            conn.request('POST', '/mcp', json.dumps({'method': 'tools/call', 'params': {'name': 'fixture'}}))
            return conn.getresponse().status
        finally:
            conn.close()


class ReleaseTest(unittest.TestCase):
    def test_switch_and_later_rollback_keep_the_old_request(self):
        origin = Origin(self)
        with ThreadPoolExecutor() as pool:
            old_request = pool.submit(origin.paid_fixture)
            try:
                self.assertTrue(origin.inflight.wait(2))
                origin.deploy(DIGEST, TOOL_HASH)
                self.assertEqual(origin.live_port, 3001)
                self.assertEqual(origin.state(3001).previous.container, '1' * 64)
            finally:
                origin.finish.set()
            self.assertEqual(old_request.result(timeout=2), 200)
        self.assertEqual(origin.work, [3000])
        self.assertEqual(origin.stops, [])
        origin.rollback()
        self.assertEqual(origin.live_port, 3000)
        self.assertTrue(origin.containers[3001].running)

    def test_bad_candidate_inventory_never_switches(self):
        origin = Origin(self)
        origin.unready_candidate = True
        with self.assertRaisesRegex(Refusal, 'tool inventory'):
            origin.deploy(DIGEST, TOOL_HASH)
        self.assertEqual(origin.live_port, 3000)
        self.assertEqual(origin.reloads, [])
        self.assertTrue(origin.containers[3000].running)

    def test_bad_immediate_health_restores_the_previous_route(self):
        origin = Origin(self)
        origin.failed_route = 3001
        with self.assertRaisesRegex(Refusal, 'Restored and verified'):
            origin.deploy(DIGEST, TOOL_HASH)
        self.assertEqual(origin.reloads, [3001, 3000])
        self.assertEqual(origin.live_port, 3000)
        self.assertIsNone(origin.state(3000).previous)
        self.assertEqual(origin.stops, [])

    def test_unprepared_proxy_refuses_before_candidate_start(self):
        origin = Origin(self)
        origin.prepared = False
        with self.assertRaisesRegex(Refusal, 'Prepare the nginx include'):
            origin.deploy(DIGEST, TOOL_HASH)
        self.assertEqual(origin.live_port, 3000)
        self.assertEqual(set(origin.containers), {3000})

    def test_next_release_reuses_only_a_drained_slot(self):
        origin = Origin(self)
        origin.deploy(DIGEST, TOOL_HASH)
        with self.assertRaisesRegex(Refusal, 'drain window'):
            origin.deploy(NEXT, TOOL_HASH)
        self.assertEqual(origin.live_port, 3001)
        self.assertEqual(origin.stops, [])
        with patch('release.time.time', return_value=origin.state(3001).reuse_after + 1):
            origin.deploy(NEXT, TOOL_HASH)
        self.assertEqual(origin.live_port, 3000)
        self.assertEqual(origin.stops, [3000])
        self.assertTrue(origin.legacy_backup.legacy)
        self.assertFalse(origin.legacy_backup.running)
        self.assertEqual(origin.state(3000).previous.container, DIGEST[-64:])
