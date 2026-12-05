#!/usr/bin/env python3
"""Run from any directory with Python 3, Go and local Docker (etcd v3.5.21)."""

import base64
from contextlib import ExitStack
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.request import build_opener, ProxyHandler, Request

ROOT = Path(__file__).resolve().parents[1]
IMAGE = "quay.io/coreos/etcd:v3.5.21"
KEY = "/integration/gateway.yaml"
HTTP = build_opener(ProxyHandler({}))
BASIC = "Basic " + base64.b64encode(b"operator:test-password").decode()


def request(url, body=None, authorization=None, expected=200):
    headers = {"Content-Type": "application/json"}
    if authorization:
        headers["Authorization"] = authorization
    data = None if body is None else json.dumps(body).encode()
    try:
        response = HTTP.open(Request(url, data, headers), timeout=12)
    except HTTPError as error:
        response = error
    with response:
        raw = response.read().decode()
        assert response.status == expected, (url, response.status, raw)
        return raw


def eventually(check):
    deadline = time.monotonic() + 30
    while True:
        try:
            return check()
        except (URLError, AssertionError, ConnectionError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.2)


class Upstream(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/api/slow":
            time.sleep(6)
        self.send_response(503 if self.path == "/users/unavailable" else 200)
        self.end_headers()
        try:
            body = self.headers["Host"] if self.path == "/users/who" else self.path
            self.wfile.write(body.encode())
        except (BrokenPipeError, ConnectionResetError):
            pass  # Expected when the gateway enforces its five-second timeout.

    def log_message(self, *_):
        pass


def stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def verify(tmp, resources):
    for binary in ("gateway", "gateway-admin", "registry-preflight"):
        subprocess.run(["go", "build", "-o", tmp / binary, "./cmd/" + binary],
                       cwd=ROOT, env={**os.environ, "GOWORK": "off"}, check=True)

    # Legacy gateways watch the entire configured directory.
    bindings = [{"cluster": "integration", "process": "gateway", "protocol": "http", "prefix": "/integration/services"},
                {"cluster": "integration", "process": "grpc-service", "protocol": "grpc", "prefix": "/integration/grpc"}]
    subprocess.run([tmp / "registry-preflight"], input=json.dumps(bindings), text=True, check=True)
    for conflict in ("/integration/services", "/integration/services/nested"):
        bindings[1]["prefix"] = conflict
        check = subprocess.run([tmp / "registry-preflight"], input=json.dumps(bindings), text=True, capture_output=True)
        assert check.returncode != 0 and "overlap" in check.stderr, check

    cid = subprocess.check_output([
        "docker", "run", "-d", "--rm", "-p", "127.0.0.1::2379", IMAGE,
        "/usr/local/bin/etcd", "--listen-client-urls", "http://0.0.0.0:2379",
        "--advertise-client-urls", "http://127.0.0.1:2379",
    ], text=True).strip()
    resources.callback(subprocess.run, ["docker", "rm", "-f", cid], stdout=subprocess.DEVNULL)
    endpoint = "http://" + subprocess.check_output(["docker", "port", cid, "2379/tcp"], text=True).strip()
    eventually(lambda: request(endpoint + "/health"))

    def etcd(*args):
        return subprocess.check_output(["docker", "exec", cid, "etcdctl", *args], text=True)

    upstream = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
    resources.callback(upstream.server_close)
    threading.Thread(target=upstream.serve_forever, daemon=True).start()
    resources.callback(upstream.shutdown)
    with ExitStack() as reservations:
        ports = []
        for _ in range(5):
            sock = reservations.enter_context(socket.socket())
            sock.bind(("127.0.0.1", 0))
            ports.append("127.0.0.1:" + str(sock.getsockname()[1]))
    data_addrs, status_addrs, admin_addr = ports[:2], ports[2:4], ports[4]
    route = {"name": "users", "service": "users", "prefix": "/api", "timeout": "5s",
             "middleware": {"auth": {"scheme": "session", "mode": "required",
                                     "rules": [{"path": "/public", "mode": "none"}]}}}
    config = {
        "discovery": {"type": "static", "static": {"services": {
            "users": [{"host": "127.0.0.1", "port": upstream.server_port, "weight": 1},
                      {"host": "localhost", "port": upstream.server_port, "weight": 1, "id": "secondary"}]}}},
        "auth_schemes": {"session": {"type": "jwt", "jwt": {
            "secret": "fixture-secret", "algorithms": ["HS256"], "header": "Authorization"}}},
        "routes": [route],
    }
    static = tmp / "static.yaml"
    static.write_text(json.dumps(config))
    etcd("put", KEY, "integration_marker: before\nroutes: " + json.dumps([route]))
    config["config_center"] = {"type": "etcd", "etcd": {"endpoints": [endpoint], "key": KEY}}
    registered = {"host": "127.0.0.1", "port": upstream.server_port, "weight": 2, "status": "up",
                  "version": "v3", "metadata": {"token": "inventory-test-private"}}
    registry_key = "/integration/services/users/primary"
    etcd("put", registry_key, json.dumps(registered))
    node_configs = []
    for i, addr in enumerate(data_addrs):
        path = tmp / f"node{i}.yaml"
        local = {**config, "server": {"listen": addr}, "metrics": {"admin_traffic_enabled": True}}
        if i == 1:
            local["discovery"] = {"type": "etcd", "etcd": {
                "endpoints": [endpoint], "prefix": "/integration/services"}}
        path.write_text(json.dumps(local))
        node_configs.append(path)

    env = {k: v for k, v in os.environ.items() if not k.startswith(("GATEWAY_", "CONFIG_CENTER_"))}
    (tmp / "gateway-admin-account.json").write_text(json.dumps({"username": "operator", "password": "test-password"}))
    env.update(GATEWAY_STATUS_TOKEN="test-status-token",
               NO_PROXY="*", no_proxy="*")

    def launch(binary, *args):
        log = resources.enter_context((tmp / (binary + ".log")).open("a"))
        p = subprocess.Popen([tmp / binary, *args], cwd=tmp, stdout=log, stderr=log, env=env)
        resources.callback(stop, p)
        return p

    def admin(cfg):
        nodes = ",".join(f"node{i}=http://{addr}" for i, addr in enumerate(status_addrs))
        return launch("gateway-admin", "-config", cfg, "-listen", admin_addr,
                      "-environment", "integration", "-nodes", nodes)

    def gateway(i):
        return launch("gateway", "-config", node_configs[i], "-status-listen", status_addrs[i])

    def api(path, body=None, expected=200):
        raw = request(f"http://{admin_addr}/api/{path}", body, BASIC, expected)
        return json.loads(raw) if expected == 200 else raw

    console = admin(static)
    state = eventually(lambda: api("state"))
    assert state["mode"] == "static" and not state["writable"], state
    orig = static.read_bytes()
    draft = {"route": "users", "timeout": "8s", "reason": "exercise timeout"}
    fields = {"name": "catalog", "prefix": "/catalog", "service": "users", "type": "http",
              "timeout": "4s", "load_balancer": "round_robin", "strip_prefix": False,
              "auth_scheme": "session", "auth_mode": "optional"}
    create = {"operation": "create", "fields": fields, "reason": "add catalog"}
    update = {"operation": "update", "route": "catalog", "reason": "rename and protect catalog",
              "fields": {**fields, "name": "inventory", "prefix": "/inventory",
                         "auth_mode": "required", "strip_prefix": True}}
    delete = {"operation": "delete", "route": "inventory", "reason": "remove inventory"}
    for action in ("preview", "publish"):
        for mutation in (create, update, delete):
            api(action, {**mutation, "version": state["version"]}, 403)
    for action in ("preview", "publish", "rollback"):
        api(action, {**draft, "version": state["version"]}, 403)
    assert static.read_bytes() == orig
    print("PASS static writes rejected and local configuration unchanged", flush=True)
    stop(console)

    gateway(0)
    second = gateway(1)
    admin(node_configs[0])

    def check_routes(expected_routes, expected=("applied", "applied")):
        state = api("state")
        routes = [(r["name"], r["prefix"], r["timeout"]) for r in state["routes"]]
        assert routes == expected_routes, state
        nodes = {n["name"]: n for n in state["nodes"]}
        assert set(nodes) == {"node0", "node1"}, nodes
        for i, value in enumerate(expected):
            node = nodes[f"node{i}"]
            assert node["state"] == value, node
            if value == "applied":
                assert node["digest"] == state["digest"] and node["applied_at"], node
                assert node["routes"] == state["routes"], node
        return state

    def check_nodes(timeout, expected=("applied", "applied")):
        return check_routes([("users", "/api", timeout)], expected)

    def b64(data):
        return base64.urlsafe_b64encode(data).decode().rstrip("=")

    signed = b64(b'{"alg":"HS256"}') + "." + b64(b'{"sub":"tester"}')
    bearer = "Bearer " + signed + "." + b64(hmac.digest(b"fixture-secret", signed.encode(), hashlib.sha256))

    def traffic(addr, slow_status):
        base = "http://" + addr + "/api"
        assert request(base + "/public") == "/api/public"
        request(base + "/private", expected=401)
        assert request(base + "/private", authorization=bearer) == "/api/private"
        slow = request(base + "/slow", authorization=bearer, expected=slow_status)
        if slow_status == 200:
            assert slow == "/api/slow"

    before = eventually(lambda: check_nodes("5s"))
    assert before["mode"] == "etcd", before
    traffic(data_addrs[0], 504)
    change = {**draft, "version": before["version"]}
    assert api("preview", change)["changes"]
    assert api("state")["version"] == before["version"]
    assert api("publish", change)["ok"]
    after = eventually(lambda: check_nodes("8s"))
    assert after["history"][0]["actor"] == "operator"
    api("publish", change, 409)
    assert api("state")["version"] == after["version"]
    traffic(data_addrs[1], 200)
    print("PASS 5s to 8s applied on two nodes; stale publish rejected; real JWT/timeout probes passed", flush=True)

    stop(second)
    down = eventually(lambda: check_nodes("8s", ("applied", "unreachable")))
    assert down["nodes"][1]["diagnostic"]
    isolated = tmp / "isolated-node.yaml"
    isolated.write_text(json.dumps({**json.loads(static.read_bytes()), "server": {"listen": data_addrs[1]}}))
    stale = launch("gateway", "-config", isolated, "-status-listen", status_addrs[1])
    drift = eventually(lambda: check_nodes("8s", ("applied", "pending")))
    assert any("8s" in line and "5s" in line for line in drift["nodes"][1]["differences"])
    stop(stale)
    document = etcd("get", KEY, "--print-value-only")
    assert document.count("before") == 1, document
    etcd("put", KEY, document.replace("before", "after"))
    def external_edit_visible(previous_version):
        updated = api("state")
        assert updated["version"] != previous_version
        return updated

    updated = eventually(lambda: external_edit_visible(after["version"]))
    rollback = {"rollback_id": after["history"][0]["id"], "reason": "restore timeout"}
    api("rollback", {**rollback, "version": after["version"]}, 409)
    assert api("rollback", {**rollback, "version": updated["version"]})["ok"]
    restored = eventually(lambda: check_nodes("5s", ("applied", "unreachable")))
    assert "after" in etcd("get", KEY, "--print-value-only")
    assert restored["digest"] == before["digest"]
    second = gateway(1)
    final = eventually(lambda: check_nodes("5s"))
    assert len(final["history"]) == 2
    assert {e["reason"] for e in final["history"]} == {"exercise timeout", "restore timeout"}
    traffic(data_addrs[1], 504)
    print("PASS rollback preserved independent etcd edit; restarted node converged; 5s timeout restored", flush=True)

    def apply(change, expected_routes, action="publish"):
        previous = api("state")
        body = {**change, "version": previous["version"]}
        assert api("preview", body)["changes"]
        assert api("state")["version"] == previous["version"]
        assert api(action, body)["ok"]
        api(action, body, 409)
        current = eventually(lambda: check_routes(expected_routes))
        assert len(current["history"]) == len(previous["history"]) + 1
        assert current["history"][0]["reason"] == change["reason"]
        return current

    users = ("users", "/api", "5s")
    inventory = ("inventory", "/inventory", "4s")
    apply(create, [users, ("catalog", "/catalog", "4s")])
    for addr in data_addrs:
        assert request(f"http://{addr}/catalog/book") == "/catalog/book"

    apply(update, [users, inventory])
    for addr in data_addrs:
        request(f"http://{addr}/catalog/book", expected=404)
        request(f"http://{addr}/inventory/book", expected=401)
        assert request(f"http://{addr}/inventory/book", authorization=bearer) == "/book"

    inventory_only = apply({**delete, "route": "users", "reason": "remove bootstrap route"}, [inventory])
    empty = apply(delete, [])
    stop(second)
    second = gateway(1)
    eventually(lambda: check_routes([]))
    for addr in data_addrs:
        request(f"http://{addr}/api/public", expected=404)
        request(f"http://{addr}/inventory/book", authorization=bearer, expected=404)

    recovered = apply({"rollback_id": empty["history"][0]["id"], "reason": "restore inventory"},
                      [inventory], action="rollback")
    assert recovered["digest"] == inventory_only["digest"]
    assert "after" in etcd("get", KEY, "--print-value-only")
    for addr in data_addrs:
        request(f"http://{addr}/api/public", expected=404)
        request(f"http://{addr}/inventory/book", expected=401)
        assert request(f"http://{addr}/inventory/book", authorization=bearer) == "/book"
    print("PASS both nodes applied create, rename, auth, prefix stripping, last-route deletion and rollback", flush=True)

    mounted = [("users", "/users", "5s")]
    doc = {"server": {"route_prefix": "/v1"}, "routes": [
        {"name": "users", "prefix": "/users", "service": "users", "timeout": "5s"}]}
    etcd("put", KEY, json.dumps(doc))

    def check_mount(prefix, node_prefixes, expected=("applied", "applied")):
        state = check_routes(mounted, expected)
        assert state["route_prefix"] == prefix, state
        for node in state["nodes"]:
            assert node["route_prefix"] == node_prefixes[node["name"]], node
            assert node["digest"] == state["digest"], node
        return state

    def probe_mount(addr, prefix):
        path = "/users/info?x=1"
        assert request(f"http://{addr}{prefix}{path}") == path
        request(f"http://{addr}{path}", expected=404)
        request(f"http://{addr}{prefix}extra{path}", expected=404)

    v1 = eventually(lambda: check_mount("/v1", {"node0": "/v1", "node1": "/v1"}))
    trial_path = "/v1/users/info?x=1&x=2"
    preview = api("routes/simulate", {"version": v1["version"], "path": trial_path,
                  "draft": {"operation": "update", "route": "users", "fields": {"strip_prefix": True}}})
    assert preview["draft"]["upstream"] == "/info?x=1&x=2", preview
    for addr in data_addrs:
        assert request(f"http://{addr}{trial_path}") == preview["current"]["upstream"] == "/users/info?x=1&x=2"
    assert api("state")["version"] == v1["version"]
    print("PASS route trial matches both live upstream paths and isolates the unpublished draft", flush=True)
    for addr in data_addrs:
        probe_mount(addr, "/v1")

    # Hold the second real gateway at v1 while the first receives a prefix-only update.
    lagging_key = KEY + ".lagging"
    etcd("put", lagging_key, json.dumps(doc))
    stop(second)
    lagging_config = json.loads(node_configs[1].read_bytes())
    lagging_config["config_center"]["etcd"]["key"] = lagging_key
    lagging_path = tmp / "lagging-node.yaml"
    lagging_path.write_text(json.dumps(lagging_config))
    second = launch("gateway", "-config", lagging_path, "-status-listen", status_addrs[1])
    eventually(lambda: check_mount("/v1", {"node0": "/v1", "node1": "/v1"}))

    doc["server"]["route_prefix"] = "/v2"
    etcd("put", KEY, json.dumps(doc))
    partial = eventually(lambda: check_mount("/v2", {"node0": "/v2", "node1": "/v1"},
                                             ("applied", "pending")))
    assert partial["version"] != v1["version"] and partial["digest"] == v1["digest"]
    assert any("/v1" in line and "/v2" in line for line in partial["nodes"][1]["differences"])
    probe_mount(data_addrs[0], "/v2")
    probe_mount(data_addrs[1], "/v1")
    etcd("put", lagging_key, json.dumps(doc))
    eventually(lambda: check_mount("/v2", {"node0": "/v2", "node1": "/v2"}))
    for addr in data_addrs:
        probe_mount(addr, "/v2")
        request(f"http://{addr}/v1/users/info?x=1", expected=404)
    print("PASS prefix-only reload, stale-node detection with identical digest, path and query forwarding", flush=True)

    def inventory_state(primary_status, has_unused=False):
        state = check_routes(mounted)
        assert "inventory-test-private" not in json.dumps(state)
        for node in state["nodes"]:
            inv = node["discovery"]
            assert inv["available"], inv
            services = {service["name"]: service["instances"] for service in inv["services"]}
            if node["name"] == "node0":
                assert inv["source"] == "static" and set(services) == {"users"}, inv
                assert services["users"][0]["status"] == "up"
            else:
                assert inv["source"] == "etcd"
                assert set(services) == ({"users", "unused"} if has_unused else {"users"}), inv
                assert services["users"] == [{"id": "primary", "control_id": "primary", "host": "127.0.0.1", "port": upstream.server_port,
                                               "weight": 2, "version": "v3", "status": primary_status}], inv
        return {node["name"]: node["traffic"] for node in state["nodes"]}

    def check_collection(second_enabled):
        nodes = {n["name"]: n for n in check_routes(mounted)["nodes"]}
        for name, enabled in (("node0", True), ("node1", second_enabled)):
            node = nodes[name]
            assert node.get("traffic_enabled") is enabled and ("traffic" in node) == enabled, node
            assert node["discovery"]["available"] and node["runtime"]["goroutines"] > 0

    etcd("put", lagging_key, json.dumps({**doc, "metrics": {"admin_traffic_enabled": False}}))
    eventually(lambda: check_collection(False))
    assert request(f"http://{data_addrs[1]}/v2/users/info") == "/users/info"
    etcd("put", lagging_key, json.dumps(doc))
    eventually(lambda: check_collection(True))
    print("PASS traffic collection disabled and re-enabled live; forwarding and discovery remained available", flush=True)
    baseline = eventually(lambda: inventory_state("up"))
    unused_key = "/integration/services/unused/standby"
    etcd("put", unused_key, json.dumps(registered))
    eventually(lambda: inventory_state("up", has_unused=True))
    etcd("put", registry_key, json.dumps({**registered, "status": "down"}))
    eventually(lambda: inventory_state("down", has_unused=True))
    for addr in data_addrs:
        request(f"http://{addr}/v2/missing", expected=404)
    request(f"http://{data_addrs[0]}/v2/users/unavailable", expected=503)
    request(f"http://{data_addrs[1]}/v2/users/info", expected=503)
    etcd("put", registry_key, json.dumps(registered))
    etcd("del", unused_key)
    eventually(lambda: inventory_state("up"))
    for addr in data_addrs:
        assert request(f"http://{addr}/v2/users/info") == "/users/info"

    def check_delta():
        traffic = inventory_state("up")
        for name, now in traffic.items():
            old = baseline[name]
            assert now["started_at"] == old["started_at"] and now["active"] == 0, now
            assert now["total"] - old["total"] == 3 and now["errors"] - old["errors"] == 1, now
            assert sum(b["requests"] for b in now["buckets"]) == now["total"], now
            assert sum(b["errors"] for b in now["buckets"]) == now["errors"], now
    eventually(check_delta)
    print("PASS real request counters on both nodes; static/etcd inventory, registration, down/up and removal", flush=True)

    stop(second)
    etcd("put", registry_key, json.dumps({**registered, "weight": 1}))
    etcd("put", "/integration/services/users/secondary", json.dumps({**registered, "weight": 1, "host": "localhost"}))
    previous_version = api("state")["version"]
    doc["routes"][0]["load_balancer"] = "weighted"
    etcd("put", KEY, json.dumps(doc))
    gateway(1)
    eventually(lambda: external_edit_visible(previous_version))
    eventually(lambda: check_routes(mounted))

    def weights(secondary):
        for addr in data_addrs:
            hosts = [request(f"http://{addr}/v2/users/who") for _ in range(4)]
            assert hosts.count(f"localhost:{upstream.server_port}") == secondary, hosts
            assert hosts.count(f"127.0.0.1:{upstream.server_port}") == 4 - secondary, hosts

    def manage(operation, **fields):
        change = {"operation": operation, "service": "users", "reason": "verify " + operation, **fields}
        current = apply(change, mounted)
        for node in current["nodes"]:
            assert (node.get("service_controls") or []) == (current.get("service_controls") or []), current
        return current

    weights(2)
    paused = manage("service_pause")
    assert paused["service_controls"][0]["paused"]
    for addr in data_addrs:
        request(f"http://{addr}/v2/users/who", expected=503)
    manage("service_resume")
    weights(2)
    target = {"instance_id": "secondary"}
    manage("instance_offline", **target)
    weights(0)
    manage("instance_online", **target)
    weights(2)
    manage("instance_weight", **target, weight=3)
    weights(3)
    manage("instance_weight", **target, weight=0)
    weights(0)
    reset = manage("instance_weight", **target, weight=None)
    weights(2)
    apply({"rollback_id": reset["history"][0]["id"], "reason": "restore drained instance"},
          mounted, action="rollback")
    weights(0)
    print("PASS service pause/resume, instance offline/online, 3:1 weighting, zero drain, reset and rollback")

    # The test case collection has its own revision and never publishes a gateway configuration.
    base = api("state")
    suite = api("cases")
    case = {"name": "users upstream", "path": "/v2/users/info?x=1",
            "version": base["version"], "revision": suite["revision"]}
    api("cases/save", case)
    assert api("state")["version"] == base["version"]
    assert api("cases/run", {"version": base["version"]})["differences"] == []
    strip = {"operation": "update", "route": "users", "fields": {"strip_prefix": True}}
    result = api("cases/run", {"version": base["version"], "draft": strip})
    assert result["total"] == 1 and result["differences"][0]["status"] == "introduced", result
    assert result["differences"][0]["draft"]["upstream"] == "/info?x=1", result
    cfg8 = [("users", "/users", "8s")]
    timeout = apply({"operation": "update", "route": "users", "fields": {"timeout": "8s"},
                     "reason": "increase timeout"}, cfg8)["history"][0]
    assert timeout["changes"] and timeout["target"] and timeout["scope"]
    stripped = apply({**strip, "reason": "strip after timeout"}, cfg8)
    assert api("cases/run", {"version": stripped["version"]})["differences"][0]["status"] == "drift"
    undone = apply({"rollback_id": timeout["id"], "reason": "undo timeout only"}, mounted, action="rollback")
    assert undone["routes"][0]["strip_prefix"] and undone["routes"][0]["timeout"] == "5s"
    # A later change to the very same field prevents both dry-run and commit.
    changed = apply({"operation": "update", "route": "users", "fields": {"timeout": "7s"},
                     "reason": "new timeout"}, [("users", "/users", "7s")])
    conflict = {"rollback_id": undone["history"][0]["id"], "reason": "test conflict", "version": changed["version"]}
    for action in ("preview", "rollback"):
        assert "timeout" in api(action, conflict, 409)
    assert api("state")["version"] == changed["version"]
    # Verify the suite is persisted under the management key before removing it.
    suite = api("cases")
    assert json.loads(etcd("get", KEY + "/admin/cases", "--print-value-only"))
    api("cases/delete", {"name": case["name"], "revision": suite["revision"]})
    assert not api("cases")["cases"] and api("state")["version"] == changed["version"]
    print("PASS shared regression cases, draft vs baseline, targeted undo and same-field conflict")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="gateway-release-") as directory:
        tmp = Path(directory)
        try:
            with ExitStack() as resources:
                verify(tmp, resources)
        except Exception:
            for log in tmp.glob("*.log"):
                print(log.name, log.read_text()[-4000:])
            raise
