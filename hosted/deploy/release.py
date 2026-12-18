#!/usr/bin/env python3
"""Switch the prepared nginx route between loopback slots. Run on the origin."""

import argparse
from contextlib import contextmanager
from dataclasses import asdict, dataclass, replace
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
from urllib.parse import urlsplit
from uuid import uuid4


IMAGE = "ghcr.io/apex-fusion/web3-mcp-go"
LEGACY_IMAGE = "ghcr.io/apex-fusion/web3-mcp"
SLOTS = {3000: ("vector-mcp", 9300), 3001: ("vector-mcp-go-3001", 9301), 3002: ("vector-mcp-go-3002", 9302)}
GRACE_SECONDS = 370
WAIT_SECONDS = GRACE_SECONDS + 30
NANO = 10**9
READY_TIMEOUT = 30
PROTOCOL = "2025-06-18"
MARKER = "x-vector-mcp-upstream"
MAX_RESPONSE = 512 * 1024
DOCKER = ("docker", "--host", "unix:///var/run/docker.sock")
HEX = r"[a-f0-9]{64}"
FAMILIES = {"identity", "governance", "module1", "jury"}
ENDPOINTS = {
    "VECTOR_OGMIOS_URL", "VECTOR_KOIOS_URL", "VECTOR_SUBMIT_URL", "VECTOR_EXPLORER_URL",
    "VECTOR_IDENTITY_GATEWAY_URL", "VECTOR_MARKETPLACE_INDEXER_URL", "VECTOR_BLOCKFROST_URL",
}
ALLOWLIST = "VECTOR_IDENTITY_ALLOWLIST_URL"
RUN_LABEL = "org.apex-fusion.vector-mcp.release"
NGINX_MAP = '''map $remote_addr $vector_mcp_probe_upstream {
    default "";
    127.0.0.1 $upstream_addr;
}
'''


class Refusal(Exception):
    pass


class Interrupted(Refusal):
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


def family_set(names):
    require(isinstance(names, (list, tuple)) and all(isinstance(n, str) and n in FAMILIES for n in names)
            and len(set(names)) == len(names), "Invalid release families.")
    return tuple(sorted(names))


def https_url(value):
    if not isinstance(value, str) or not value.startswith("https://") or any(
            c.isspace() or c in "\\?#" or ord(c) < 32 for c in value):
        return False
    try:
        url = urlsplit(value)
        return bool(url.hostname and url.username is None and (url.port is None or url.port > 0))
    except ValueError:
        return False


def environment(path, endpoints, families):
    protected(path, private=True)
    values = {}
    for line in path.read_text().split("\n"):
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        name, sep, value = line.partition("=")
        require(sep and re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name) and name not in values
                and "\0" not in value, "Use unique NAME=value assignments in the release env file.")
        values[name] = value
    required = ENDPOINTS | ({ALLOWLIST} if values.get(ALLOWLIST) else set())
    require(isinstance(endpoints, dict) and set(endpoints) == required,
            "Approve every hosted endpoint explicitly in release.json.")
    for name in sorted(required):
        require(https_url(endpoints[name]) and values.get(name) == endpoints[name],
                f"Set {name} to the approved HTTPS endpoint for this origin.")
    configured = set()
    if any(name.startswith("VECTOR_IDENTITY_") and name != "VECTOR_IDENTITY_GATEWAY_URL" and value.strip()
           for name, value in values.items()):
        configured.add("identity")
    if any(name.startswith("GOV_") and value.strip() for name, value in values.items()):
        configured.add("governance")
    for name, family in (("VECTOR_MODULE1_MANIFEST", "module1"), ("VECTOR_JURY_MANIFESTS", "jury")):
        if source := values.get(name, "").strip():
            sources = [source] if family == "module1" else source.split(",")
            require(all(https_url(u.strip()) for u in sources), f"Use HTTPS manifests in {name} on the hosted image.")
            configured.add(family)
    require(configured == set(families), "The env file does not match the approved deployment families.")
    values.update(PORT="3000", VECTOR_METRICS_ADDR="0.0.0.0:9090")
    return values


@dataclass(frozen=True)
class Slot:
    port: int
    container: str
    tools: str = ""
    config: str = ""
    families: tuple = ()

    def __post_init__(self):
        require(self.port in SLOTS and re.fullmatch(HEX, self.container)
                and (not self.tools and not self.config or re.fullmatch(HEX, self.tools)
                     and re.fullmatch(HEX, self.config)), "Invalid release slot.")
        object.__setattr__(self, "families", family_set(self.families))
        require(self.config or not self.families, "A legacy slot cannot have deployment families.")


@dataclass(frozen=True)
class Stage:
    port: int
    ticket: str
    target: Slot = None

    def __post_init__(self):
        require(self.port in SLOTS and re.fullmatch(r"[a-f0-9]{32}", self.ticket)
                and (self.target is None or self.target.port == self.port and self.target.config),
                "Invalid candidate reservation.")


@dataclass(frozen=True)
class State:
    active: Slot
    previous: Slot = None
    retired: Slot = None
    stage: Stage = None
    rolling_back: bool = False
    reuse_after: int = 0
    boot: str = ""

    def __post_init__(self):
        ports = [s.port for s in (self.active, self.previous, self.retired, self.stage) if s is not None]
        require(len(ports) == len(set(ports)) and (not self.stage or not self.retired)
                and type(self.rolling_back) is bool
                and (not self.rolling_back or self.previous and (not self.stage or self.stage.target))
                and type(self.reuse_after) is int and self.reuse_after >= 0
                and bool(self.boot) == bool(self.reuse_after), "Invalid release state.")


@dataclass(frozen=True)
class Container:
    id: str
    image: str
    running: bool
    legacy: bool
    started: str
    ticket: str


class LoopbackTLS(http.client.HTTPConnection):
    def __init__(self, hostname, port, context, timeout):
        super().__init__("127.0.0.1", port, timeout=timeout)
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

    def connect(self, port, routed, timeout):
        return (LoopbackTLS(self.hostname, 443, self.context, timeout) if routed
                else http.client.HTTPConnection("127.0.0.1", port, timeout=timeout))

    def request(self, port, method, path, data=None, session=None, routed=False, parse_json=False, timeout=3):
        conn = self.connect(port, routed, timeout)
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
            if routed and path not in ("/metrics", "/readyz") and response.getheader(MARKER) != f"127.0.0.1:{port}":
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

    def check(self, slot, routed=False, wait=0, magic=None):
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
        if magic is not None:
            require(self.request(slot.port, "GET", "/readyz", routed=routed)[0] == 404,
                    "The public listener must not serve readiness.")
            port = SLOTS[slot.port][1]
            require(self.request(port, "GET", "/metrics")[0] == 200, "The private metrics listener is not ready.")
            status, _, value = self.request(port, "GET", "/readyz", parse_json=True, timeout=READY_TIMEOUT)
            require(status == 200 and isinstance(value, dict) and value.get("status") == "ok",
                    "The private deployment readiness check failed.")
            require(all(type(value.get(k)) is int and value[k] == magic for k in ("ogmios_magic", "koios_magic")),
                    "The running service reads the wrong network.")
            require(family_set(value.get("families")) == slot.families,
                    "The running service does not verify the approved deployment families.")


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
        self.config = config
        self.magic = config["network_magic"]
        require(type(self.magic) is int and 0 < self.magic < 2**32, "Set the approved network magic.")
        self.boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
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
        self.route_file = settings / "active-upstream.conf"
        self.state_file = state_dir / "release-state.json"
        self.lock_file = state_dir / "release.lock"

    def command(self, label, *args, timeout=15, input_text=None):
        try:
            return subprocess.run(args, check=True, timeout=timeout, input=input_text,
                                  stdin=subprocess.DEVNULL if input_text is None else None,
                                  capture_output=True, text=True).stdout
        except (OSError, subprocess.SubprocessError):
            raise Refusal(label + " failed. Check the origin logs.") from None

    def docker(self, label, *args, timeout=15, input_text=None):
        return self.command(label, *DOCKER, *args, timeout=timeout, input_text=input_text)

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
                              "{{json .Config.Image}}\n{{json .State.Running}}\n{{json .State.StartedAt}}\n"
                              "{{json .HostConfig.PortBindings}}\n{{json .HostConfig.NetworkMode}}\n"
                              "{{json .NetworkSettings.Networks}}\n" + '{{json (index .Config.Labels "' + RUN_LABEL + '")}}',
                              ids[0]).splitlines()
        try:
            image, running, started, bindings, mode, networks, ticket = map(json.loads, outputs)
        except ValueError:
            raise Refusal("Docker did not return the slot configuration.") from None
        legacy = port == 3000 and image.startswith((LEGACY_IMAGE + ":", LEGACY_IMAGE + "@"))
        expected = {"3000/tcp": [{"HostIp": "127.0.0.1", "HostPort": str(port)}]}
        if not legacy:
            require(re.fullmatch(re.escape(IMAGE) + "@sha256:" + HEX, image), "Unknown slot image.")
            expected_networks = {self.bridge} if running or networks else set()
            require(mode == self.bridge and set(networks or {}) == expected_networks,
                    "The Go slot must use only the dedicated Docker bridge.")
            expected["9090/tcp"] = [{"HostIp": "127.0.0.1", "HostPort": str(metrics)}]
        require(bindings == expected, "A slot does not bind its ports solely to loopback.")
        return Container(ids[0], image, running, legacy, started, ticket)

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

    @contextmanager
    def lock(self):
        flags = os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW
        with os.fdopen(os.open(self.lock_file, flags, 0o600), "w") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise Refusal("Another release holds the origin lock.") from None
            yield

    def desired(self):
        families = family_set(self.config["families"])
        env = environment(self.env_file, self.config["endpoints"], families)
        fingerprint = hashlib.sha256(json.dumps(env, sort_keys=True).encode()).hexdigest()
        return env, fingerprint, families

    def now(self):
        return time.monotonic_ns()

    def drain_delay(self, state):
        # Connections cannot survive a kernel restart. Compare monotonic time only on the same boot.
        return max(0, state.reuse_after - self.now()) / NANO if state.boot == self.boot else 0

    def drained(self, state):
        if not state.retired:
            return True
        endpoint = f"127.0.0.1:{state.retired.port}"
        sockets = self.command("Check draining connections", "ss", "-Htn4",
                               f"( src {endpoint} or dst {endpoint} )", timeout=3)
        workers = self.command("Check draining workers", "ps", "-eo", "args=", timeout=3)
        return (not any(row.split()[0] != "TIME-WAIT" for row in sockets.splitlines() if row.split())
                and "nginx: worker process is shutting down" not in workers)

    def retire(self, state):
        if not state.retired:
            return state
        old = self.inspect(state.retired.port)
        if old:
            require(old.id == state.retired.container, "A retired slot was replaced. Do not remove it.")
            if old.legacy:
                # A legacy "always" policy must not reclaim slot 3000 on daemon restart.
                self.docker("Disable the archived container restart policy", "update", "--restart", "no", old.id)
            if old.running:
                self.docker("Stop drained slot", "stop", "--time", str(GRACE_SECONDS), old.id,
                            timeout=GRACE_SECONDS + 10)
            if old.legacy:
                self.docker("Archive the stopped TypeScript container", "rename", old.id, "vector-mcp-ts-rollback")
            else:
                self.docker("Remove drained slot", "rm", old.id)
        state = replace(state, retired=None)
        self.save(state)
        return state

    def stage_candidate(self, state, image, tools, env, fingerprint, families):
        self.check_bridge()
        # GHCR can reject a saved login even when the Go image is public.
        with tempfile.TemporaryDirectory() as config:
            self.docker("Pull approved digest", "--config", config, "pull", image, timeout=180)
        # Retire only the third slot. The last confirmed rollback remains running.
        require(not self.drain_delay(state) and self.drained(state), "The idle slot has not drained.")
        state = self.retire(state)
        port = next(p for p in SLOTS if p not in {s.port for s in (state.active, state.previous) if s})
        stage = Stage(port, uuid4().hex)
        require(not self.inspect(port), "The candidate slot has an unrecorded container.")
        state = replace(state, stage=stage)
        self.save(state)
        name, metrics = SLOTS[port]
        try:
            # Give Docker the exact environment we checked. Do not reread the operator's file.
            env_text = "".join(f"{k}={v}\n" for k, v in env.items())
            self.docker("Start candidate", "run", "-d", "--pull", "never", "--name", name,
                        "--label", f"{RUN_LABEL}={stage.ticket}", "--restart", "unless-stopped",
                        "--stop-timeout", str(GRACE_SECONDS), "--network", self.bridge,
                        "--env-file", "/proc/self/fd/0", "-p", f"127.0.0.1:{port}:3000",
                        "-p", f"127.0.0.1:{metrics}:9090", image, input_text=env_text)
            new = self.inspect(port)
            require(new and new.running and new.image == image and new.ticket == stage.ticket,
                    "The candidate did not start at the approved digest.")
            actual = json.loads(self.docker("Check candidate environment", "container", "inspect",
                                            "--format", "{{json .Config.Env}}", new.id))
            assignments = dict(entry.split("=", 1) for entry in actual)
            require(all(assignments.get(k) == v for k, v in env.items()),
                    "Docker did not apply the approved environment.")
            target = Slot(port, new.id, tools, fingerprint, families)
            self.checked(target, wait=45)
        except (Refusal, OSError, ValueError, KeyboardInterrupt):
            self.discard_stage(state)
            raise
        state = replace(state, stage=replace(stage, target=target))
        self.save(state)
        return state

    def discard_stage(self, state):
        stage = state.stage
        require(not stage.target and self.selected() == state.active.port, "The candidate may have served requests.")
        found = self.inspect(stage.port)
        if found:
            require(not found.legacy and found.ticket == stage.ticket, "The candidate slot was replaced.")
            self.docker("Remove candidate that never served", "rm", "-f", found.id)
        state = replace(state, stage=None)
        self.save(state)
        return state

    def state(self, port):
        if self.state_file.exists():
            protected(self.state_file, private=True)
            data = json.loads(self.state_file.read_text())
            stage = data["stage"]
            if stage and stage["target"]:
                stage["target"] = Slot(**stage["target"])
            return State(
                active=Slot(**data["active"]), previous=Slot(**data["previous"]) if data["previous"] else None,
                retired=Slot(**data["retired"]) if data["retired"] else None, stage=Stage(**stage) if stage else None,
                rolling_back=data["rolling_back"], reuse_after=data["reuse_after"], boot=data["boot"],
            )
        current = self.inspect(port)
        require(current and current.legacy and current.running, "The prepared route must start at the legacy slot.")
        return State(Slot(port, current.id))

    def save(self, state):
        atomic_text(self.state_file, json.dumps(asdict(state)) + "\n", 0o600)

    def known(self, slot):
        current = self.inspect(slot.port)
        require(current and current.id == slot.container and current.legacy == (not slot.config),
                "The recorded slot was replaced. Do not change the route.")
        return current

    def checked(self, slot, routed=False, wait=0, ready=True):
        current = self.known(slot)
        require(current.running, "The recorded slot is not running.")
        self.probe.check(slot, routed=routed, wait=wait, magic=self.magic if ready and not current.legacy else None)
        require(self.known(slot) == current, "The recorded slot changed during readiness checks.")

    def after_switch(self, state, **values):
        self.save(replace(state, boot=self.boot, reuse_after=self.now() + GRACE_SECONDS * NANO, **values))

    def switch(self, state):
        target = state.stage.target
        try:
            self.point(target.port)
            self.checked(target, routed=True, wait=10)
        except (Refusal, OSError, KeyboardInterrupt) as failure:
            try:
                self.restore(state)
            except (Refusal, OSError, KeyboardInterrupt):
                raise Refusal("The switch failed and restoration is not verified. Keep the slots running and use rollback.") from None
            detail = str(failure) if isinstance(failure, Refusal) else "The switch did not finish."
            raise Refusal(detail + " Restored and verified the previous route.") from None
        self.after_switch(state, active=target, previous=state.active, retired=state.previous, stage=None)

    def restore(self, state, allow_previous=False):
        target = state.stage.target
        require(self.selected() in (state.active.port, target.port), "The route changed outside the release.")
        try:
            self.checked(state.active)
            self.point(state.active.port)
            self.checked(state.active, routed=True, wait=10)
        except Refusal as error:
            if not allow_previous or not state.previous or isinstance(error, Interrupted):
                raise
            return False
        # The failed candidate could have served requests before restoration. Keep it on record to drain.
        self.after_switch(state, retired=target, stage=None)
        return True

    def deployable(self):
        port = self.selected()
        state = self.state(port)
        require(state.active.port == port and not state.rolling_back and not (state.stage and state.stage.target),
                "An earlier switch is not confirmed. Use rollback before deploying again.")
        return state

    def route_guard(self, state):
        fields = (self.boot, state.boot, state.reuse_after, state.active.port, state.active.container)
        return hashlib.sha256(json.dumps(fields).encode()).hexdigest()

    def already(self, state, image, tools, fingerprint):
        if self.known(state.active).image != image:
            return False
        require(state.active.tools == tools, "The active digest has a different checked inventory.")
        return state.active.config == fingerprint

    def wait(self, digest, tools):
        _, fingerprint, _ = self.desired()
        deadline = self.now() + WAIT_SECONDS * NANO
        announced = False
        guard = None
        while self.now() < deadline:
            with self.lock():
                state = self.deployable()
                current_guard = self.route_guard(state)
                require(guard is None or current_guard == guard,
                        "The origin route changed during the wait. Start a new release.")
                guard = current_guard
                if self.already(state, f"{IMAGE}@{digest}", tools, fingerprint):
                    return guard
                delay = self.drain_delay(state)
                if not delay and self.drained(state):
                    return guard
            if not announced:
                print("Wait for the idle slot to drain.", file=sys.stderr, flush=True)
                announced = True
            # Do not hold the origin lock while waiting. An operator can roll back.
            left = (deadline - self.now()) / NANO
            if left > 0:
                time.sleep(min(delay or 1, left))
        raise Refusal("The idle slot did not drain before the release deadline.")

    def deploy(self, digest, tools, guard):
        image = f"{IMAGE}@{digest}"
        env, fingerprint, families = self.desired()
        self.nginx_ready()
        state = self.deployable()
        require(guard == self.route_guard(state), "The origin route changed after the wait. Start a new release.")
        if state.stage:
            state = self.discard_stage(state)
        if self.already(state, image, tools, fingerprint):
            self.checked(state.active, routed=True)
            return
        require(not self.drain_delay(state) and self.drained(state), "The idle slot has not drained. Wait before deploying.")
        self.checked(state.active, routed=True, ready=False)
        print("Check the candidate on the idle slot.", flush=True)
        state = self.stage_candidate(state, image, tools, env, fingerprint, families)
        self.switch(state)
        print("The new route passed its checks. Keep the previous slot running to drain.")

    def rollback(self):
        port = self.selected()
        self.nginx_ready()
        state = self.state(port)
        stage = state.stage
        if stage and not stage.target:
            self.discard_stage(state)
            print("Removed the candidate that never served. The active route did not change.")
            return
        if stage and not state.rolling_back and self.restore(state, allow_previous=True):
            print("Restored the last confirmed route.")
            return
        target = state.previous
        allowed = {state.active.port}
        if stage:
            allowed.add(stage.target.port)
        if state.rolling_back:
            allowed.add(target.port)
        require(target and self.selected() in allowed, "There is no recorded route to restore.")
        self.checked(target)
        if not state.rolling_back:
            state = replace(state, rolling_back=True)
            self.save(state)
        # On resume, keep moving toward the checked rollback target, not toward the failed source.
        self.point(target.port)
        self.checked(target, routed=True, wait=10)
        retired = stage.target if stage else state.retired
        self.after_switch(state, active=target, previous=state.active, retired=retired, stage=None, rolling_back=False)
        print("Restored the previous route. Keep the other slots running to drain.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    commands.add_parser("include").add_argument("port", type=int, choices=SLOTS)
    commands.add_parser("probe-map")
    commands.add_parser("tools-digest").add_argument("snapshot", type=Path)
    for action in ("wait", "deploy", "rollback"):
        command = commands.add_parser(action)
        command.add_argument("network", choices=("testnet", "mainnet"))
        if action != "rollback":
            command.add_argument("digest")
            command.add_argument("tools")
        if action == "deploy":
            command.add_argument("route_guard")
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
        if args.action in ("wait", "deploy"):
            require(re.fullmatch("sha256:" + HEX, args.digest) and re.fullmatch(HEX, args.tools),
                    "Use a checked image digest and tool inventory hash.")
        if args.action == "deploy":
            require(re.fullmatch(HEX, args.route_guard), "Use the origin route guard from the wait.")
        require(os.geteuid() == 0, "Run the release on the origin as root.")
        host = Host(args.network)

        def interrupted(_signal, _frame):
            raise Interrupted("The release was interrupted.")

        signal.signal(signal.SIGHUP, interrupted)
        signal.signal(signal.SIGTERM, interrupted)
        if args.action == "wait":
            def wait_expired(_signal, _frame):
                raise Refusal("The idle slot did not drain before the release deadline.")

            signal.signal(signal.SIGALRM, wait_expired)
            signal.alarm(WAIT_SECONDS)
            try:
                print(host.wait(args.digest, args.tools))
            finally:
                signal.alarm(0)
        else:
            with host.lock():
                if args.action == "deploy":
                    host.deploy(args.digest, args.tools, args.route_guard)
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
