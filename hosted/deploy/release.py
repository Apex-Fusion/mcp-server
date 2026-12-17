#!/usr/bin/env python3
"""Switch the prepared nginx route between two loopback slots. Run on the origin."""

import argparse
from dataclasses import asdict, dataclass
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import signal
import ssl
import stat
import subprocess
import sys
import tempfile
import time


IMAGE = "ghcr.io/apex-fusion/web3-mcp-go"
LEGACY_IMAGE = "ghcr.io/apex-fusion/web3-mcp"
SLOTS = {3000: ("vector-mcp", 9300), 3001: ("vector-mcp-go-3001", 9301)}
GRACE_SECONDS = 370
PROTOCOL = "2025-06-18"
MARKER = "x-vector-mcp-upstream"
MAX_RESPONSE = 512 * 1024
DOCKER = ("docker", "--host", "unix:///var/run/docker.sock")
HEX = r"[a-f0-9]{64}"
NGINX_MAP = '''map $remote_addr $vector_mcp_probe_upstream {
    default "";
    127.0.0.1 $upstream_addr;
}
'''


class Refusal(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise Refusal(reason)


def route_text(port):
    require(port in SLOTS, "Invalid slot.")
    return f'''# Vector MCP single upstream
proxy_pass http://127.0.0.1:{port};
proxy_http_version 1.1;
proxy_set_header Connection "";
proxy_set_header Host $host;
proxy_set_header X-Real-IP $remote_addr;
proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;
proxy_buffering off;
proxy_cache off;
proxy_next_upstream off;
proxy_intercept_errors off;
proxy_read_timeout {GRACE_SECONDS}s;
proxy_hide_header X-Vector-MCP-Upstream;
add_header X-Vector-MCP-Upstream $vector_mcp_probe_upstream always;
'''


def inventory(names):
    names = sorted(names)
    require(names and all(re.fullmatch(r"vector_[a-z0-9_]+", n) for n in names)
            and len(set(names)) == len(names), "Invalid tool inventory.")
    return hashlib.sha256("\n".join(names).encode()).hexdigest()


def atomic_text(path, value, mode):
    with tempfile.NamedTemporaryFile(dir=path.parent, prefix=f".{path.name}.", delete=False) as f:
        tmp = Path(f.name)
        try:
            os.fchmod(f.fileno(), mode)
            f.write(value.encode())
            f.flush()
            os.fsync(f.fileno())
            os.replace(tmp, path)
            directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
        finally:
            tmp.unlink(missing_ok=True)


def protected(path, kind=stat.S_ISREG, private=False):
    info = path.lstat()
    require(kind(info.st_mode) and info.st_uid == os.geteuid() and not (info.st_mode & (0o077 if private else 0o022)),
            "A required release path has unsafe ownership, type or permissions.")


@dataclass(frozen=True)
class Slot:
    port: int
    container: str
    tools: str = ""

    def __post_init__(self):
        require(self.port in SLOTS and re.fullmatch(HEX, self.container)
                and (not self.tools or re.fullmatch(HEX, self.tools)), "Invalid release state.")


@dataclass(frozen=True)
class State:
    active: Slot
    previous: Slot = None
    pending: Slot = None
    reuse_after: int = 0

    def __post_init__(self):
        require(all(slot is None or slot.port != self.active.port for slot in (self.previous, self.pending))
                and type(self.reuse_after) is int and self.reuse_after >= 0, "Invalid release state.")


@dataclass(frozen=True)
class Container:
    id: str
    image: str
    running: bool
    legacy: bool


class LoopbackTLS(http.client.HTTPConnection):
    def __init__(self, hostname, port, context):
        super().__init__("127.0.0.1", port, timeout=3)
        self.hostname = hostname
        self.context = context

    def connect(self):
        super().connect()
        self.sock = self.context.wrap_socket(self.sock, server_hostname=self.hostname)


def response_value(response, request_id):
    if response.getheader("Content-Type", "").split(";", 1)[0] == "text/event-stream":
        size, data = 0, []
        while line := response.readline(MAX_RESPONSE - size + 1):
            size += len(line)
            require(size <= MAX_RESPONSE, "The probe response is too large.")
            line = line.rstrip(b"\r\n")
            if line.startswith(b"data:"):
                data.append(line[5:].lstrip(b" "))
            elif not line and data:
                value = json.loads(b"\n".join(data))
                if isinstance(value, dict) and value.get("id") == request_id:
                    return value
                data.clear()
        raise Refusal("No reply to the MCP probe.")
    raw = response.read(MAX_RESPONSE + 1)
    require(len(raw) <= MAX_RESPONSE, "The probe response is too large.")
    return json.loads(raw)


class Probe:
    def __init__(self, hostname, ca_file, token):
        self.hostname = hostname
        self.context = ssl.create_default_context(cafile=ca_file)
        self.token = token

    def connect(self, port, routed):
        return (LoopbackTLS(self.hostname, 443, self.context) if routed
                else http.client.HTTPConnection("127.0.0.1", port, timeout=3))

    def request(self, port, method, path, data=None, session=None, routed=False, parse_json=False):
        conn = self.connect(port, routed)
        headers = {"Host": self.hostname, "Connection": "close", "Cache-Control": "no-store"}
        if path == "/mcp":
            headers["Accept"] = "application/json, text/event-stream"
            if self.token:
                headers["Authorization"] = "Bearer " + self.token
            if session:
                headers.update({"Mcp-Session-Id": session, "Mcp-Protocol-Version": PROTOCOL})
        try:
            if data is not None:
                headers["Content-Type"] = "application/json"
            conn.request(method, path, json.dumps(data) if data is not None else None, headers)
            response = conn.getresponse()
            if routed and path != "/metrics" and response.getheader(MARKER) != f"127.0.0.1:{port}":
                raise WrongRoute("nginx does not serve the requested slot.")
            value = response_value(response, data.get("id") if data else None) if parse_json and response.status == 200 else None
            return response.status, response.getheader("Mcp-Session-Id"), value
        except (OSError, http.client.HTTPException, ValueError) as error:
            if path == "/health" and isinstance(error, (OSError, http.client.HTTPException)):
                raise Unreachable("Cannot open the health probe.") from None
            raise Refusal("The HTTP probe did not return a valid response.") from None
        finally:
            conn.close()

    def health(self, port, routed, wait):
        deadline = time.monotonic() + wait
        while True:
            try:
                status, _, value = self.request(port, "GET", "/health", routed=routed, parse_json=True)
                require(status == 200 and isinstance(value, dict) and value.get("status") == "ok"
                        and isinstance(value.get("version"), str), "The health check failed.")
                return
            except (WrongRoute, Unreachable):
                if time.monotonic() >= deadline:
                    raise
                # nginx reload returns before the new workers start. Retry only GET /health.
                time.sleep(0.25)

    def check(self, slot, routed=False, wait=0, metrics=False):
        self.health(slot.port, routed, wait)

        def call(method, params, request_id=None, session=None):
            data = {"jsonrpc": "2.0", "method": method, "params": params}
            if request_id is not None:
                data["id"] = request_id
            status, sid, value = self.request(slot.port, "POST", "/mcp", data, session, routed,
                                              parse_json=request_id is not None)
            if request_id is None:
                require(status == 202, "The server refused the MCP notification.")
                return None, None
            require(status == 200 and isinstance(value, dict) and value.get("jsonrpc") == "2.0"
                    and value.get("id") == request_id and "error" not in value
                    and isinstance(value.get("result"), dict), "The MCP check failed.")
            return sid, value["result"]

        sid, result = call("initialize", {"protocolVersion": PROTOCOL, "capabilities": {},
                                          "clientInfo": {"name": "release-probe", "version": "1"}}, 1)
        require(sid and re.fullmatch(r"[!-~]{1,128}", sid)
                and result.get("protocolVersion") == PROTOCOL, "The server did not open an MCP session.")
        try:
            call("notifications/initialized", {}, session=sid)
            _, listed = call("tools/list", {}, 2, sid)
            tools = listed.get("tools")
            require(isinstance(tools, list) and tools and not listed.get("nextCursor")
                    and all(isinstance(t, dict) and isinstance(t.get("name"), str) for t in tools),
                    "The server did not list its tools.")
            digest = inventory(t["name"] for t in tools)
            require(not slot.tools or digest == slot.tools, "The tool inventory does not match the checked source.")
        finally:
            try:
                self.request(slot.port, "DELETE", "/mcp", session=sid, routed=routed)
            except Refusal:
                pass  # Idle sessions are also expired by the service.
        require(self.request(slot.port, "GET", "/metrics", routed=routed)[0] == 404,
                "The MCP listener must not serve metrics.")
        if metrics:
            require(self.request(SLOTS[slot.port][1], "GET", "/metrics")[0] == 200,
                    "The private metrics listener is not ready.")


class WrongRoute(Refusal):
    pass


class Unreachable(Refusal):
    pass


class Host:
    def __init__(self, network, settings=Path("/etc/vector-mcp"), state_dir=Path("/var/lib/vector-mcp")):
        protected(settings, stat.S_ISDIR)
        protected(state_dir, stat.S_ISDIR)
        config_path = settings / "release.json"
        protected(config_path)
        config = json.loads(config_path.read_text())
        require(config["network"] == network, "The release is for a different network.")
        self.bridge = config["docker_network"]
        require(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*", self.bridge)
                and self.bridge not in ("bridge", "host", "none"), "A dedicated Docker bridge is required.")
        hostname = config["proxy_hostname"]
        require(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.-]*", hostname), "Invalid proxy hostname.")
        token_file = settings / "probe-token"
        token = None
        if token_file.exists():
            protected(token_file, private=True)
            token = token_file.read_text().rstrip("\n")
            require(re.fullmatch(r"[!-~]+", token), "Invalid probe credential file.")
        self.probe = Probe(hostname, config.get("proxy_ca_file"), token)
        self.env_file = settings / "env"
        protected(self.env_file, private=True)
        self.route_file = settings / "active-upstream.conf"
        self.state_file = state_dir / "release-state.json"
        self.lock_file = state_dir / "release.lock"

    def command(self, label, *args, timeout=15):
        try:
            return subprocess.run(args, check=True, timeout=timeout, stdin=subprocess.DEVNULL,
                                  capture_output=True, text=True).stdout
        except (OSError, subprocess.SubprocessError):
            raise Refusal(label + " failed. Check the origin logs.") from None

    def docker(self, label, *args, timeout=15):
        return self.command(label, *DOCKER, *args, timeout=timeout)

    def nginx_ready(self):
        self.command("nginx service check", "systemctl", "is-active", "--quiet", "nginx")
        dump = self.command("nginx configuration check", "nginx", "-T", "-q")
        match = re.search(r"(?m)^\s*worker_shutdown_timeout\s+(\d+)s\s*;", dump)
        require(f"# configuration file {self.route_file}:" in dump
                and " ".join(NGINX_MAP.split()) in " ".join(dump.split())
                and match and int(match[1]) >= GRACE_SECONDS, "Prepare the nginx include, probe map and worker drain timeout first.")

    def selected(self):
        protected(self.route_file)
        content = self.route_file.read_text()
        port = next((p for p in SLOTS if content == route_text(p)), None)
        require(port is not None, "The nginx include does not contain a prepared slot.")
        return port

    def point(self, port):
        atomic_text(self.route_file, route_text(port), 0o644)
        self.command("nginx configuration check", "nginx", "-t", "-q")
        self.command("nginx reload", "systemctl", "reload", "nginx")

    def inspect(self, port):
        name, metrics = SLOTS[port]
        ids = self.docker("Find slot container", "ps", "-aq", "--no-trunc", "--filter", f"name=^/{name}$").split()
        if not ids:
            return None
        require(len(ids) == 1 and re.fullmatch(HEX, ids[0]), "The slot has an unexpected container.")
        outputs = self.docker("Inspect slot container", "container", "inspect", "--format",
                              "{{json .Config.Image}}\n{{json .State.Running}}\n"
                              "{{json .HostConfig.PortBindings}}\n{{json .NetworkSettings.Networks}}",
                              ids[0]).splitlines()
        try:
            image, running, bindings, networks = map(json.loads, outputs)
        except ValueError:
            raise Refusal("Docker did not return the slot configuration.") from None
        legacy = port == 3000 and image.startswith((LEGACY_IMAGE + ":", LEGACY_IMAGE + "@"))
        expected = {"3000/tcp": [{"HostIp": "127.0.0.1", "HostPort": str(port)}]}
        if not legacy:
            require(re.fullmatch(re.escape(IMAGE) + "@sha256:" + HEX, image), "Unknown slot image.")
            require(set(networks or {}) == {self.bridge}, "The Go slot must use only the dedicated Docker bridge.")
            expected["9090/tcp"] = [{"HostIp": "127.0.0.1", "HostPort": str(metrics)}]
        require(bindings == expected, "A slot does not bind its ports solely to loopback.")
        return Container(ids[0], image, running, legacy)

    def check_bridge(self):
        version = self.docker("Check Docker version", "version", "--format", "{{.Server.Version}}")
        match = re.match(r"(\d+)\.", version)
        require(match and int(match[1]) >= 28, "Docker Engine 28 or later is required for loopback isolation.")
        network = json.loads(self.docker("Inspect Docker bridge", "network", "inspect", self.bridge))[0]
        options = network.get("Options") or {}
        require(network["Driver"] == "bridge" and network["Scope"] == "local"
                and not network["Internal"] and not network["EnableIPv6"]
                and options.get("com.docker.network.bridge.gateway_mode_ipv4", "nat") == "nat"
                and not options.get("com.docker.network.bridge.trusted_host_interfaces")
                and all(c["Name"] in {value[0] for value in SLOTS.values()}
                        for c in (network.get("Containers") or {}).values()),
                "The Docker bridge is not dedicated to the slots or does not use isolated NAT.")

    def stage(self, port, image, tools, reuse_after):
        self.check_bridge()
        old = self.inspect(port)
        if old:
            require(time.time() >= reuse_after, "The idle slot is still in its drain window. Try again after it drains.")
            sockets = self.command("Check draining connections", "ss", "-Htn",
                                   f"( dport = :{port} or sport = :{port} )")
            workers = self.command("Check draining workers", "ps", "-eo", "args=")
            require(not any(row.split()[0] != "TIME-WAIT" for row in sockets.splitlines() if row.split())
                    and "nginx: worker process is shutting down" not in workers,
                    "The idle slot still has draining connections or workers.")
        self.docker("Pull approved digest", "pull", image, timeout=180)
        if old:
            if old.running:
                self.docker("Stop drained slot", "stop", "--time", str(GRACE_SECONDS), old.id,
                            timeout=GRACE_SECONDS + 10)
            if old.legacy:
                self.docker("Keep the legacy rollback container", "rename", old.id, "vector-mcp-ts-rollback")
            else:
                self.docker("Remove drained Go slot", "rm", old.id)
        name, metrics = SLOTS[port]
        self.docker("Start candidate", "run", "-d", "--pull", "never", "--name", name,
                    "--restart", "unless-stopped", "--stop-timeout", str(GRACE_SECONDS),
                    "--network", self.bridge, "--env-file", str(self.env_file),
                    "-e", "PORT=3000", "-e", "VECTOR_METRICS_ADDR=0.0.0.0:9090",
                    "-p", f"127.0.0.1:{port}:3000", "-p", f"127.0.0.1:{metrics}:9090", image)
        new = self.inspect(port)
        require(new and new.running and new.image == image, "The candidate did not start at the approved digest.")
        slot = Slot(port, new.id, tools)
        self.probe.check(slot, wait=45, metrics=True)
        live = self.inspect(port)
        require(live == new, "The candidate changed during readiness checks.")
        return slot

    def state(self, port):
        if self.state_file.exists():
            protected(self.state_file, private=True)
            data = json.loads(self.state_file.read_text())
            return State(Slot(**data["active"]), Slot(**data["previous"]) if data["previous"] else None,
                         Slot(**data["pending"]) if data["pending"] else None, data["reuse_after"])
        current = self.inspect(port)
        require(current and current.legacy and current.running, "The prepared route must start at the legacy slot.")
        return State(Slot(port, current.id))

    def save(self, state):
        atomic_text(self.state_file, json.dumps(asdict(state)) + "\n", 0o600)

    def known(self, slot):
        current = self.inspect(slot.port)
        require(current and current.id == slot.container, "The recorded slot was replaced. Do not change the route.")
        return current

    def switch(self, state, target):
        self.save(State(state.active, state.previous, target, int(time.time()) + GRACE_SECONDS))
        try:
            self.point(target.port)
            self.probe.check(target, routed=True, wait=10)
            require(self.known(target).running, "The selected slot stopped during the switch.")
            self.save(State(target, state.active, reuse_after=int(time.time()) + GRACE_SECONDS))
        except (Refusal, OSError, KeyboardInterrupt) as failure:
            try:
                self.restore(state)
            except (Refusal, OSError, KeyboardInterrupt):
                raise Refusal("The switch failed and restoration is not verified. Keep both slots running.") from None
            detail = str(failure) if isinstance(failure, Refusal) else "The switch did not finish."
            raise Refusal(detail + " Restored and verified the previous route.") from None

    def restore(self, state):
        self.known(state.active)
        self.point(state.active.port)
        self.probe.check(state.active, routed=True, wait=10)
        self.save(State(state.active, state.previous, reuse_after=int(time.time()) + GRACE_SECONDS))

    def deploy(self, digest, tools):
        image = f"{IMAGE}@{digest}"
        port = self.selected()
        self.nginx_ready()
        state = self.state(port)
        require(not state.pending and state.active.port == port,
                "An earlier switch is not confirmed. Use rollback before deploying again.")
        current = self.known(state.active)
        require(current.running, "The selected slot is not running.")
        self.probe.check(state.active, routed=True)
        if current.image == image:
            require(state.active.tools == tools, "The active digest has a different checked inventory.")
            self.probe.check(state.active, metrics=True)
            return
        print("Check the candidate on the idle slot.", flush=True)
        target = self.stage(next(p for p in SLOTS if p != port), image, tools, state.reuse_after)
        self.switch(state, target)
        print("The new route passed its checks. Keep the previous slot running to drain.")

    def rollback(self):
        port = self.selected()
        self.nginx_ready()
        state = self.state(port)
        if state.pending:
            self.restore(state)
            print("Restored the last confirmed route.")
            return
        require(state.active.port == port and state.previous, "There is no recorded route to restore.")
        self.known(state.active)
        require(self.known(state.previous).running, "The rollback slot is not running.")
        self.probe.check(state.previous)
        self.switch(state, state.previous)
        print("Restored the previous route. Keep the other slot running to drain.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    commands.add_parser("include").add_argument("port", type=int, choices=SLOTS)
    commands.add_parser("probe-map")
    commands.add_parser("tools-digest").add_argument("snapshot", type=Path)
    deploy = commands.add_parser("deploy")
    rollback = commands.add_parser("rollback")
    for command in (deploy, rollback):
        command.add_argument("network", choices=("testnet", "mainnet"))
    deploy.add_argument("digest")
    deploy.add_argument("tools")
    args = parser.parse_args()
    try:
        if args.action == "include":
            print(route_text(args.port), end="")
            return 0
        if args.action == "probe-map":
            print(NGINX_MAP, end="")
            return 0
        if args.action == "tools-digest":
            print(inventory(json.loads(args.snapshot.read_text())))
            return 0
        if args.action == "deploy":
            require(re.fullmatch("sha256:" + HEX, args.digest) and re.fullmatch(HEX, args.tools),
                    "Use a checked image digest and tool inventory hash.")
        require(os.geteuid() == 0, "Run the release on the origin as root.")
        host = Host(args.network)

        def interrupted(_signal, _frame):
            raise Refusal("The release was interrupted.")

        signal.signal(signal.SIGHUP, interrupted)
        signal.signal(signal.SIGTERM, interrupted)
        with os.fdopen(os.open(host.lock_file, os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o600), "w") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise Refusal("Another release holds the origin lock.") from None
            if args.action == "deploy":
                host.deploy(args.digest, args.tools)
            else:
                host.rollback()
        return 0
    except Refusal as error:
        print(error, file=sys.stderr)
    except (OSError, KeyError, TypeError, ValueError):
        print("A release file or origin setting is missing or invalid. Inspect the origin configuration.", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
