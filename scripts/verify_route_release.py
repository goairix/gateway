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
        self.send_response(200)
        self.end_headers()
        try:
            self.wfile.write(self.path.encode())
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
    for binary in ("gateway", "gateway-admin"):
        subprocess.run(["go", "build", "-o", tmp / binary, "./cmd/" + binary],
                       cwd=ROOT, env={**os.environ, "GOWORK": "off"}, check=True)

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
            "users": [{"host": "127.0.0.1", "port": upstream.server_port, "weight": 1}]}}},
        "auth_schemes": {"session": {"type": "jwt", "jwt": {
            "secret": "fixture-secret", "algorithms": ["HS256"], "header": "Authorization"}}},
        "routes": [route],
    }
    static = tmp / "static.yaml"
    static.write_text(json.dumps(config))
    etcd("put", KEY, "integration_marker: before\nroutes: " + json.dumps([route]))
    config["config_center"] = {"type": "etcd", "etcd": {"endpoints": [endpoint], "key": KEY}}
    node_configs = []
    for i, addr in enumerate(data_addrs):
        path = tmp / f"node{i}.yaml"
        path.write_text(json.dumps({**config, "server": {"listen": addr}}))
        node_configs.append(path)

    env = {k: v for k, v in os.environ.items() if not k.startswith(("GATEWAY_", "CONFIG_CENTER_"))}
    env.update(GATEWAY_ADMIN_PASSWORD="test-password", GATEWAY_STATUS_TOKEN="test-status-token",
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
    assert state["mode"] == "static", state
    orig = static.read_bytes()
    draft = {"route": "users", "timeout": "8s", "reason": "exercise timeout"}
    for action in ("preview", "publish", "rollback"):
        api(action, {**draft, "version": state["version"]}, 403)
    assert static.read_bytes() == orig
    print("PASS static writes rejected and local configuration unchanged", flush=True)
    stop(console)

    gateway(0)
    second = gateway(1)
    admin(node_configs[0])

    def check_nodes(timeout, expected=("applied", "applied")):
        state = api("state")
        assert [r["timeout"] for r in state["routes"]] == [timeout], state
        nodes = {n["name"]: n for n in state["nodes"]}
        assert set(nodes) == {"node0", "node1"}, nodes
        for i, value in enumerate(expected):
            node = nodes[f"node{i}"]
            assert node["state"] == value, node
            if value == "applied":
                assert node["digest"] == state["digest"] and node["applied_at"], node
                assert [r["timeout"] for r in node["routes"]] == [timeout], node
        return state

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
    api("publish", change, 409)
    assert api("state")["version"] == after["version"]
    traffic(data_addrs[1], 200)
    print("PASS 5s to 8s applied on two nodes; stale publish rejected; real JWT/timeout probes passed", flush=True)

    stop(second)
    eventually(lambda: check_nodes("8s", ("applied", "unreachable")))
    isolated = tmp / "isolated-node.yaml"
    isolated.write_text(json.dumps({**json.loads(static.read_bytes()), "server": {"listen": data_addrs[1]}}))
    stale = launch("gateway", "-config", isolated, "-status-listen", status_addrs[1])
    eventually(lambda: check_nodes("8s", ("applied", "pending")))
    stop(stale)
    document = etcd("get", KEY, "--print-value-only")
    assert document.count("before") == 1, document
    etcd("put", KEY, document.replace("before", "after"))
    updated = api("state")
    assert updated["version"] != after["version"]
    rollback = {"rollback_id": after["history"][0]["id"], "reason": "restore timeout"}
    api("rollback", {**rollback, "version": after["version"]}, 409)
    assert api("rollback", {**rollback, "version": updated["version"]})["ok"]
    restored = eventually(lambda: check_nodes("5s", ("applied", "unreachable")))
    assert "after" in etcd("get", KEY, "--print-value-only")
    assert restored["digest"] == before["digest"]
    gateway(1)
    final = eventually(lambda: check_nodes("5s"))
    assert len(final["history"]) == 2
    assert {e["reason"] for e in final["history"]} == {"exercise timeout", "restore timeout"}
    traffic(data_addrs[1], 504)
    print("PASS rollback preserved independent etcd edit; restarted node converged; 5s timeout restored")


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
