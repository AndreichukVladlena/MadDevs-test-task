"""Проверка двух процессов на одноразовом томе. Требуется Python 3.9+."""
import hmac
import http.client
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import time
import uuid


def wait_for(check, timeout=8):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = check()
        if value:
            return value
        time.sleep(0.04)
    raise AssertionError(f"Нет результата через {timeout} с")


def new_id():
    return str(uuid.uuid4())


class Stand:
    def __init__(self, path):
        self.path = path
        root = Path(__file__).resolve().parents[1]
        for name in ("Makefile", "Dockerfile", ".dockerignore", "go.mod", "go.sum", "compose.yaml"):
            shutil.copy(root / name, path)
        for name in ("internal", "cmd", "db", "scripts"):
            shutil.copytree(root / name, path / name)
        self.env = {k: v for k, v in os.environ.items()
                    if not k.startswith(("COMPOSE_", "MOCK_", "SHOP_", "POSTGRES_", "MAKE"))}
        self.env.update(COMPOSE_PROJECT_NAME="topups_" + secrets.token_hex(8),
                        SHOP_PORT="0", MOCK_PORT="0", MOCK_TEST_MODE="true",
                        SHOP_RECONCILE_AUTO="false")
        self.run("make", "env")
        settings = dict(line.split("=", 1) for line in (path / ".env").read_text().splitlines())
        self.ops = settings["SHOP_OPS_TOKEN"]
        self.buyer = settings["SHOP_BUYER_TOKEN"]
        self.controller = settings["MOCK_TEST_TOKEN"]
        self.service = settings["MOCK_SERVICE_TOKEN"]
        self.secret = bytes.fromhex(settings["MOCK_WEBHOOK_SECRET"])

    def run(self, *args):
        return subprocess.check_output(args, cwd=self.path, env=self.env, text=True).strip()

    def compose(self, *args):
        return self.run("docker", "compose", *args)

    def ports(self):
        self.addr = {s: self.compose("port", s, "8080") for s in ("shop", "mock")}
        assert all(a.startswith("127.0.0.1:") for a in self.addr.values())

    def sql(self, query):
        return self.compose("exec", "-T", "db", "psql", "-XAt", "-U", "postgres",
                            "-d", "payments", "-v", "ON_ERROR_STOP=1", "-c", query)

    def request(self, path, body=None, code=200, token=None, headers=None, method=None):
        target = "shop" if path.startswith(("/api/", "/webhooks/", "/ops/")) else "mock"
        if token is None:
            token = self.buyer if target == "shop" else self.controller
        h = {"Content-Type": "application/json", **(headers or {})}
        if token:
            h["X-Demo-Token"] = token
        if isinstance(body, dict):
            body = json.dumps(body).encode()
        c = http.client.HTTPConnection(self.addr[target], timeout=6)
        try:
            c.request(method or ("GET" if body is None else "POST"), path, body, h)
            r = c.getresponse()
            data = json.loads(r.read())
            assert r.status == code, (path, code, r.status, data.get("error"))
            assert r.getheader("Cache-Control") == "no-store"
            assert uuid.UUID(r.getheader("X-Request-Id")).version == 4
            if path == "/api/topups" and code < 300:
                assert r.getheader("Location") == "/api/topups/" + data["topup_id"]
            if path == "/ops/reconciliations" and code == 202:
                assert r.getheader("Location") == path + "/" + data["run_id"]
            return data
        finally:
            c.close()

    def topup(self, amount="100", key=None, code=201, currency="USD"):
        return self.request("/api/topups", dict(amount=amount, currency=currency), code,
                            headers={"Idempotency-Key": key or new_id()})

    def fault(self, create="normal", lookup="normal", after=None, batches=0, retry=True):
        profile = dict(create_reply=create, lookup=lookup, after_batches=batches,
                       retry_after_seconds=after, delivery_retry=retry)
        assert self.request("/test/faults", profile, method="PUT") == profile

    def webhook(self, body, code, offset=0, bad=False):
        stamp = str(int(time.time()) + offset)
        sig = hmac.digest(self.secret, stamp.encode() + b"." + body, "sha256").hex()
        return self.request("/webhooks/mock", body, code, token="", headers={
            "X-Mock-Timestamp": stamp, "X-Mock-Signature": "v1=" + ("0"*64 if bad else sig)})

    def balance(self, cents, count):
        view = self.request("/api/me")
        assert int(view["balance_cents"]) == cents and len(view["movements"]) == count
        assert sum(int(m["amount_cents"]) for m in view["movements"]) == cents
        assert self.sql("SELECT balance, (SELECT count(*) FROM shop.ledger), "
                        "(SELECT coalesce(sum(delta),0) FROM shop.ledger) FROM shop.wallets") == (
                            f"{cents}|{count}|{cents}")

    def state(self, p, status="succeeded", delivery="send"):
        return self.request("/test/payments/" + p["payment_id"] + "/status",
                            dict(status=status, delivery=delivery))["event_id"]

    def deliver(self, event, expected, copy=False):
        r = self.request("/test/events/" + event + "/deliver",
                         dict(new_event_id=copy, retry=False))
        assert r["http_status"] == expected, r
        return r["event_id"]

    def processed(self, event, result):
        wait_for(lambda: self.sql("SELECT result FROM shop.inbox WHERE event_id='" +
                                  event + "'") == result)
