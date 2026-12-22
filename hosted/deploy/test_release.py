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

from release import Container, DOCKER, ENDPOINTS, GRACE_SECONDS, Host, IMAGE, MARKER, NANO, NGINX_MAP
from release import PROTOCOL, Probe, Refusal, RUN_LABEL, SLOTS, Slot, WAIT_SECONDS, inventory, route_text


A, B, C, D, E = ('sha256:' + c * 64 for c in 'abcde')
FIRST = 'sha256:' + '0' * 64  # The digest that the operator started by hand.
GENESIS = 67  # Synthetic network magic.
PRIVATE_PORTS = {metrics: port for port, (_, metrics) in SLOTS.items()}
FAMILY_ENV = {
    'identity': ('VECTOR_IDENTITY_LEGACY_ROOT', 'f' * 64),
    'governance': ('GOV_PROPOSAL_SPEND_HASH', 'a' * 56),
    'module1': ('VECTOR_MODULE1_MANIFEST', 'https://manifests.invalid/module.json'),
    'jury': ('VECTOR_JURY_MANIFESTS', 'https://manifests.invalid/jury.json'),
}
TOOLS = ['vector_get_utxos', 'vector_build_marketplace_accept']
TOOL_HASH = inventory(TOOLS)


class LocalProbe(Probe):
    def __init__(self, ports):
        self.hostname = 'release-test.invalid'
        self.token = 'local-test-token'
        self.ports = ports

    def connect(self, port, routed, timeout):
        return http.client.HTTPConnection('127.0.0.1', self.ports['proxy' if routed else port], timeout=min(2, timeout))


class Origin(Host):
    def __init__(self, case, families=('identity',)):
        tmp = tempfile.TemporaryDirectory()
        case.addCleanup(tmp.cleanup)
        base = Path(tmp.name)
        endpoints = {name: f"https://{name.lower().replace('_', '-')}.testnet.invalid" for name in ENDPOINTS}
        (base / 'release.json').write_text(json.dumps(dict(
            network='testnet', network_magic=GENESIS, docker_network='fixture-bridge',
            proxy_hostname='release-test.invalid', endpoints=endpoints, families=families,
        )))
        super().__init__('testnet', settings=base, state_dir=base)
        self.route_file.write_text(route_text(3000))
        self.env = dict(endpoints, **dict(FAMILY_ENV[family] for family in families))
        self.write_env()
        self.clock = 100 * NANO
        self.live_port = 3000
        self.reloads = []
        self.pulls = []
        self.stops = []
        # The operator starts the first container of a new origin by hand, on the routed slot.
        self.containers = {3000: Container('1' * 64, f'{IMAGE}@{FIRST}', True, 'operator', '')}
        self.creation_count = 2
        self.environments = {'1' * 64: dict(self.env)}
        self.bad_inventory = set()
        self.readiness = {}
        self.fail_after_switch = set()
        self.sockets = []
        self.busy_worker = False
        self.interrupt_reload = None
        self.interrupt_stage = False
        self.prepared = True
        self.inflight = threading.Event()
        self.finish = threading.Event()
        self.work = []
        self.ports = {}
        for endpoint in ('proxy', *SLOTS, *PRIVATE_PORTS):
            self.listen(case, endpoint)
        self.probe = LocalProbe(self.ports)

    def write_env(self, assignments=None):
        self.env_file.write_text(''.join(f'{k}={v}\n' for k, v in (self.env if assignments is None else assignments).items()))
        self.env_file.chmod(0o600)

    def now(self):
        return self.clock

    def advance_to_drain(self):
        self.clock = max(self.clock, self.state(self.live_port).reuse_after)

    def deploy_current(self, digest):
        self.deploy(digest, TOOL_HASH, self.route_guard(self.state(self.selected())))

    def release(self, digest):
        self.advance_to_drain()
        self.deploy_current(digest)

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
                target = origin.live_port if endpoint == 'proxy' else endpoint
                port = PRIVATE_PORTS.get(target, target)
                current = origin.containers.get(port)
                if self.path == '/metrics':
                    self.respond(200 if target in PRIVATE_PORTS and current and current.running else 404)
                elif self.path == '/readyz' and target in PRIVATE_PORTS and current and current.running:
                    digest = current.image.rsplit('@', 1)[1]
                    if digest in origin.fail_after_switch and origin.live_port == port:
                        self.respond(503)
                        return
                    env = origin.environments[current.id]
                    body = dict(status='ok', ogmios_magic=GENESIS, koios_magic=GENESIS,
                                families=[name for name, (key, _) in FAMILY_ENV.items() if env.get(key)])
                    body.update(origin.readiness.get(digest, {}))
                    self.respond(200, json.dumps(body).encode())
                elif self.path == '/health' and current and current.running:
                    self.respond(200, b'{"status":"ok","version":"1"}', slot=port)
                else:
                    self.respond(404, slot=port)

            def do_POST(self):
                port = origin.live_port if endpoint == 'proxy' else endpoint
                payload = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                if payload['method'] == 'tools/call':
                    if payload['params'] != {'name': 'fixture'}:
                        self.respond(400, slot=port)
                        return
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
                    names = TOOLS[:1] if origin.containers[port].image.rsplit('@', 1)[-1] in origin.bad_inventory else TOOLS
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

    def command(self, label, *args, timeout=15, input_text=None):
        if args == ('nginx', '-T', '-q'):
            return (f'# configuration file {self.route_file}:\nworker_shutdown_timeout {GRACE_SECONDS}s;\n'
                    + (NGINX_MAP if self.prepared else ''))
        if args == ('systemctl', 'reload', 'nginx'):
            self.live_port = self.selected()
            self.reloads.append(self.live_port)
            if self.interrupt_reload:
                error, self.interrupt_reload = self.interrupt_reload, None
                raise error
            return ''
        if args[0] == 'ss':
            def matches(predicate, source, destination):
                field, value = predicate.split(' ', 1)
                if field in ('src', 'dst'):
                    return (source if field == 'src' else destination) == value
                assert field in ('sport', 'dport')
                return (source if field == 'sport' else destination).endswith(value.removeprefix('= '))

            filters = args[-1].strip('() ').split(' or ')
            return '\n'.join(f'{state} 0 0 {src} {dst}' for state, src, dst in self.sockets
                             if any(matches(f, src, dst) for f in filters))
        if args == ('ps', '-eo', 'args='):
            return 'nginx: worker process is shutting down\n' if self.busy_worker else ''
        if args in (('nginx', '-t', '-q'), ('systemctl', 'is-active', '--quiet', 'nginx')):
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
        if op[0] in ('container', 'stop', 'rm'):
            (port, found), = [(p, c) for p, c in self.containers.items() if c.id in op]
            if op[0] == 'container':
                if op[-2] == '{{json .Config.Env}}':
                    return json.dumps([f'{k}={v}' for k, v in self.environments[found.id].items()])
                bindings = {'3000/tcp': [{'HostIp': '127.0.0.1', 'HostPort': str(port)}],
                            '9090/tcp': [{'HostIp': '127.0.0.1', 'HostPort': str(SLOTS[port][1])}]}
                return '\n'.join(map(json.dumps, [found.image, found.running, found.started, bindings,
                                                  self.bridge, {self.bridge: {}}, found.ticket]))
            assert port != self.live_port
            if op[0] == 'stop':
                self.stops.append(port)
                self.containers[port] = replace(found, running=False)
            else:
                self.environments.pop(found.id, None)
                del self.containers[port]
            return ''
        if op[0] == 'pull' or (op[0] == '--config' and op[2] == 'pull'):
            # The origin's saved registry login cannot read the public Go image.
            if op[0] == 'pull' or (Path(op[1]) / 'config.json').exists():
                raise Refusal('Registry denied the saved login.')
            self.pulls.append(op[-1])
            return ''
        if op[0] == 'run':
            port = next(p for p, (name, _) in SLOTS.items() if name in op)
            assert port != self.live_port and op[-1] == self.pulls[-1]
            assignment = op[op.index('--label') + 1]
            key, _, ticket = assignment.partition('=')
            assert key == RUN_LABEL
            cid = f'{self.creation_count:064x}'
            self.creation_count += 1
            self.containers[port] = Container(cid, op[-1], True, f'fixture-{cid}', ticket)
            self.environments[cid] = dict(line.split('=', 1) for line in input_text.splitlines())
            if self.interrupt_stage:
                self.interrupt_stage = False
                raise SystemExit
            return ''
        raise AssertionError(f'Unexpected fixture operation: {label}')

    def work_fixture(self):
        conn = http.client.HTTPConnection('127.0.0.1', self.ports['proxy'], timeout=4)
        try:
            conn.request('POST', '/mcp', json.dumps({'method': 'tools/call', 'params': {'name': 'fixture'}}))
            return conn.getresponse().status
        finally:
            conn.close()


class ReleaseTest(unittest.TestCase):
    def assert_slots_recorded(self, origin):
        state = origin.state(origin.live_port)
        expected = {s.port: s.container for s in (state.active, state.previous, state.retired) if s}
        self.assertEqual({port: c.id for port, c in origin.containers.items()}, expected)
        self.assertIsNone(state.stage)
        self.assertEqual(state.active.port, origin.live_port)

    def test_first_release_adopts_the_operator_container(self):
        origin = Origin(self)
        adopted = Slot(3000, origin.containers[3000].id)
        # The operator container has this digest, but no release checked it. So a new candidate starts.
        guard = origin.wait(FIRST, TOOL_HASH)
        origin.deploy(FIRST, TOOL_HASH, guard)
        state = origin.state(origin.live_port)
        self.assertEqual(origin.reloads, [3001])
        self.assertEqual(state.active.tools, TOOL_HASH)
        self.assertEqual(state.previous, adopted)
        self.assert_slots_recorded(origin)
        origin.rollback()
        self.assertEqual(origin.state(origin.live_port).active, adopted)
        self.assert_slots_recorded(origin)

    def test_first_release_refuses_without_a_running_operator_container(self):
        for case, change, refusal in (
            ('missing', None, 'No release state'),
            ('stopped', {'running': False}, 'No release state'),
            ('image tag', {'image': f'{IMAGE}:{"0" * 40}'}, 'Unknown slot image'),
            ('other image', {'image': f'registry.invalid/other@{FIRST}'}, 'Unknown slot image'),
        ):
            with self.subTest(case):
                origin = Origin(self)
                container = origin.containers.pop(3000)
                if change:
                    origin.containers[3000] = replace(container, **change)
                with self.assertRaisesRegex(Refusal, refusal):
                    origin.deploy(A, TOOL_HASH, '0' * 64)
                self.assertEqual((origin.pulls, origin.reloads), ([], []))

    def test_switch_and_later_rollback_keep_the_old_request(self):
        origin = Origin(self)
        with ThreadPoolExecutor() as pool:
            old_request = pool.submit(origin.work_fixture)
            try:
                self.assertTrue(origin.inflight.wait(2))
                origin.deploy_current(A)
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

    def test_later_failure_keeps_go_rollback_working(self):
        for immediate in (False, True):
            with self.subTest(after_switch=immediate):
                origin = Origin(self)
                origin.release(A)
                fallback = origin.state(origin.live_port).active
                origin.release(B)
                current = origin.state(origin.live_port).active
                if immediate:
                    origin.fail_after_switch.add(C)
                    refusal = 'Restored and verified'
                else:
                    origin.bad_inventory.add(C)
                    refusal = 'tool inventory'
                with self.assertRaisesRegex(Refusal, refusal):
                    origin.release(C)
                state = origin.state(origin.live_port)
                self.assertEqual(state.active, current)
                self.assertEqual(state.previous, fallback)
                self.assertTrue(origin.containers[fallback.port].running)
                self.assertEqual(origin.reloads, [3001, 3002, 3000, 3002] if immediate else [3001, 3002])
                self.assertEqual(bool(state.retired), immediate)
                self.assert_slots_recorded(origin)
                origin.rollback()
                self.assertEqual(origin.state(origin.live_port).active, fallback)
                self.assert_slots_recorded(origin)
                origin.release(D)
                self.assertEqual(origin.state(origin.live_port).previous, fallback)
                self.assertNotIn(f'{IMAGE}@{C}', {c.image for c in origin.containers.values()})
                self.assert_slots_recorded(origin)

    def test_rollback_checks_target_and_resumes_in_the_same_direction(self):
        origin = Origin(self)
        origin.release(A)
        target = origin.state(origin.live_port).active
        origin.release(B)
        source = origin.state(origin.live_port).active
        origin.readiness[A] = {'koios_magic': 1}
        with self.assertRaisesRegex(Refusal, 'wrong network'):
            origin.rollback()
        self.assertEqual(origin.live_port, source.port)
        del origin.readiness[A]
        origin.interrupt_reload = KeyboardInterrupt
        with self.assertRaises(KeyboardInterrupt):
            origin.rollback()
        self.assertEqual(origin.live_port, target.port)
        self.assertTrue(origin.state(target.port).rolling_back)
        origin.containers[source.port] = replace(origin.containers[source.port], running=False)
        origin.rollback()
        self.assertEqual(origin.reloads[-2:], [target.port, target.port])
        self.assertFalse(origin.state(target.port).rolling_back)
        self.assert_slots_recorded(origin)

    def test_interrupted_switch_can_recover_to_previous_when_active_is_unready(self):
        origin = Origin(self)
        origin.release(A)
        fallback = origin.state(origin.live_port).active
        origin.release(B)
        original = origin.state(origin.live_port).active
        origin.interrupt_reload = SystemExit
        with self.assertRaises(SystemExit):
            origin.release(C)
        candidate = origin.state(origin.live_port).stage.target
        self.assertEqual(origin.live_port, candidate.port)
        origin.readiness[B] = {'koios_magic': 1}
        with ThreadPoolExecutor() as pool:
            request = pool.submit(origin.work_fixture)
            try:
                self.assertTrue(origin.inflight.wait(2))
                origin.interrupt_reload = KeyboardInterrupt
                with self.assertRaises(KeyboardInterrupt):
                    origin.rollback()
                self.assertEqual(origin.live_port, fallback.port)
                del origin.readiness[B]
                origin.rollback()
            finally:
                origin.finish.set()
            self.assertEqual(request.result(timeout=2), 200)
        state = origin.state(origin.live_port)
        self.assertEqual(state.active, fallback)
        self.assertEqual(state.previous, original)
        self.assertEqual(state.retired, candidate)
        self.assertTrue(origin.containers[candidate.port].running)
        self.assertTrue(origin.containers[original.port].running)
        self.assertEqual(origin.reloads, [3001, 3002, 3000, 3001, 3001])
        self.assert_slots_recorded(origin)

    def test_interrupted_staging_removes_only_the_unserved_candidate(self):
        origin = Origin(self)
        origin.release(A)
        origin.release(B)
        current = origin.state(origin.live_port).active
        origin.interrupt_stage = True
        with self.assertRaises(SystemExit):
            origin.release(C)
        self.assertIsNotNone(origin.state(origin.live_port).stage)
        origin.rollback()
        self.assertEqual(origin.live_port, current.port)
        self.assertEqual(origin.reloads, [3001, 3002])
        self.assert_slots_recorded(origin)

    def test_running_provider_network_and_deployment_families_gate_switch(self):
        origin = Origin(self, families=tuple(FAMILY_ENV))
        for result, error in (
            ({'ogmios_magic': 1}, 'wrong network'),
            ({'koios_magic': 1}, 'wrong network'),
            ({'families': ['identity', 'governance']}, 'approved deployment families'),
        ):
            with self.subTest(result=result):
                origin.readiness[A] = result
                with self.assertRaisesRegex(Refusal, error):
                    origin.deploy_current(A)
                self.assertEqual(origin.reloads, [])
                self.assert_slots_recorded(origin)
        del origin.readiness[A]
        origin.deploy_current(A)
        self.assertEqual(origin.reloads, [3001])

    def test_origin_rejects_unapproved_submit_and_missing_family(self):
        origin = Origin(self)
        for assignments, error in (
            ({k: v for k, v in origin.env.items() if k != 'VECTOR_SUBMIT_URL'}, 'VECTOR_SUBMIT_URL'),
            (dict(origin.env, VECTOR_SUBMIT_URL='https://submit.mainnet.invalid/api/submit/tx'), 'VECTOR_SUBMIT_URL'),
            ({k: v for k, v in origin.env.items() if k != FAMILY_ENV['identity'][0]}, 'approved deployment families'),
            (dict(origin.env, VECTOR_JURY_MANIFESTS='/var/lib/vector-mcp/jury.json'), 'HTTPS manifests'),
        ):
            with self.subTest(error=error):
                origin.write_env(assignments)
                with self.assertRaisesRegex(Refusal, error):
                    origin.deploy_current(A)
        self.assertEqual(origin.pulls, [])
        self.assertEqual(origin.reloads, [])

    def test_same_digest_refreshes_after_a_config_change(self):
        origin = Origin(self)
        origin.release(A)
        original = origin.state(origin.live_port).active
        origin.deploy_current(A)
        self.assertEqual(origin.state(origin.live_port).active, original)
        origin.env['VECTOR_RATE_LIMIT_PER_MINUTE'] = '7'
        origin.write_env()
        origin.release(A)
        state = origin.state(origin.live_port)
        self.assertNotEqual(state.active.container, original.container)
        self.assertEqual(state.previous, original)
        self.assertEqual(origin.environments[state.active.container]['VECTOR_RATE_LIMIT_PER_MINUTE'], '7')
        self.assertEqual(origin.containers[state.active.port].image, f'{IMAGE}@{A}')
        self.assert_slots_recorded(origin)

    def test_unprepared_proxy_refuses_before_candidate_start(self):
        origin = Origin(self)
        origin.prepared = False
        with self.assertRaisesRegex(Refusal, 'Prepare the nginx include'):
            origin.deploy_current(A)
        self.assertEqual(origin.live_port, 3000)
        self.assertEqual(set(origin.containers), {3000})

    def test_wait_uses_monotonic_drain_time_and_checks_for_old_requests(self):
        origin = Origin(self)
        origin.release(A)
        origin.release(B)
        eligible = origin.state(origin.live_port).reuse_after
        origin.clock = eligible - NANO // 4
        with self.assertRaisesRegex(Refusal, 'has not drained'):
            origin.deploy_current(C)
        origin.sockets = [
            ('ESTAB', '172.17.0.1:54321', '172.17.0.3:3000'),  # The live slot's Docker proxy.
            ('TIME-WAIT', '127.0.0.1:3000', '127.0.0.1:41000'),
            ('ESTAB', '127.0.0.1:3000', '127.0.0.1:49000'),
        ]

        def advance(seconds):
            with origin.lock():  # An operator can acquire the lock during the wait.
                origin.clock += round(seconds * NANO)
                if origin.clock == eligible + NANO:
                    origin.sockets[-1] = ('ESTAB', '127.0.0.1:49001', '127.0.0.1:3000')
                elif origin.clock == eligible + 2 * NANO:
                    origin.sockets.pop()

        with patch('release.time.sleep', side_effect=advance):
            guard = origin.wait(C, TOOL_HASH)
        self.assertEqual(origin.clock, eligible + 2 * NANO)
        self.assertEqual(origin.stops, [])
        origin.deploy(C, TOOL_HASH, guard)
        self.assertEqual(origin.stops, [3000])
        origin.release(D)
        origin.release(E)
        self.assertEqual(origin.reloads, [3001, 3002, 3000, 3001, 3002])
        self.assertEqual(origin.stops, [3000, 3001, 3002])
        self.assert_slots_recorded(origin)

    def test_wait_stops_if_operator_rolls_back(self):
        origin = Origin(self)
        origin.release(A)
        fallback = origin.state(origin.live_port).active
        origin.release(B)
        rolled_back = False

        def advance(seconds):
            nonlocal rolled_back
            if not rolled_back:
                with origin.lock():
                    origin.clock += NANO
                    origin.rollback()
                rolled_back = True
            origin.clock += round(seconds * NANO)

        with patch('release.time.sleep', side_effect=advance):
            with self.assertRaisesRegex(Refusal, 'route changed during the wait'):
                origin.wait(C, TOOL_HASH)
        self.assertEqual(origin.state(origin.live_port).active, fallback)
        self.assertEqual(origin.pulls, [f'{IMAGE}@{A}', f'{IMAGE}@{B}'])

    def test_deploy_refuses_a_wait_guard_after_two_rollbacks_to_same_slot(self):
        origin = Origin(self)
        origin.release(A)
        origin.release(B)
        original = origin.state(origin.live_port).active
        origin.advance_to_drain()
        guard = origin.wait(C, TOOL_HASH)
        origin.rollback()
        origin.rollback()
        origin.advance_to_drain()
        self.assertEqual(origin.state(origin.live_port).active, original)
        with self.assertRaisesRegex(Refusal, 'route changed after the wait'):
            origin.deploy(C, TOOL_HASH, guard)
        self.assertEqual(origin.state(origin.live_port).active, original)
        self.assertEqual(origin.pulls, [f'{IMAGE}@{A}', f'{IMAGE}@{B}'])

    def test_wait_refuses_if_workers_do_not_drain_by_the_deadline(self):
        origin = Origin(self)
        origin.release(A)
        origin.release(B)
        origin.busy_worker = True
        then = origin.clock

        def advance(seconds):
            origin.clock += round(seconds * NANO)

        with patch('release.time.sleep', side_effect=advance):
            with self.assertRaisesRegex(Refusal, 'release deadline'):
                origin.wait(C, TOOL_HASH)
        self.assertEqual(origin.clock - then, WAIT_SECONDS * NANO)
        self.assertEqual(origin.stops, [])
        self.assert_slots_recorded(origin)
