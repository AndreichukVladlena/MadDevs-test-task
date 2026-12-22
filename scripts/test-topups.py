"""Проверка двух процессов на одноразовом томе. Требуется Python 3.9+."""
import concurrent.futures
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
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
        target = "shop" if path.startswith(("/api/", "/webhooks/")) else "mock"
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
            return data
        finally:
            c.close()

    def topup(self, amount="100", key=None, code=201, currency="USD"):
        return self.request("/api/topups", dict(amount=amount, currency=currency), code,
                            headers={"Idempotency-Key": key or new_id()})

    def fault(self, create="normal", lookup="normal", after=None):
        profile = dict(create_reply=create, lookup=lookup, after_batches=0,
                       retry_after_seconds=after, delivery_retry=True)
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


def exercise(s):
    me = s.request("/api/me")
    assert len(me["orders"]) == 2 and not me["topups"]
    s.request("/api/me", code=401, token=s.controller)
    s.request("/api/me?owner_id=" + new_id(), code=400)
    s.request("/api/topups/" + new_id(), code=404)
    s.request("/test/faults", {}, 401, token=s.buyer, method="PUT")
    for value in ("", "0", "-1", "1.005", "1000000.01", "9"*100):
        assert s.topup(value, code=422)["error"]["code"] == "invalid_amount"
    s.topup(currency="EUR", code=422)
    assert s.sql("SELECT count(*) FROM mock.mock_payments") == "0"
    for value in ("0.01", "1000000", "12,34"):
        p = s.topup(value)
        s.processed(s.state(p, "failed"), "rejected")
    s.balance(0, 0)
    print("OK доступ, ввод суммы, границы и отказы")

    key = new_id()
    p = s.topup(key=key)
    assert s.topup("0100,00", key, 200)["topup_id"] == p["topup_id"]
    for amount, currency in (("101", "USD"), ("100", "EUR")):
        assert s.topup(amount, key, 409, currency)["error"]["code"] == "key_conflict"
    auth = s.state(p, "authorized")
    s.processed(auth, "pending")
    s.balance(0, 0)
    start = time.monotonic()
    event = s.state(p)
    url = "/api/topups/" + p["topup_id"]
    wait_for(lambda: s.request(url)["status"] == "credited", 2)
    elapsed = time.monotonic() - start
    s.processed(event, "credited")
    s.deliver(event, 200)
    s.processed(s.deliver(event, 202, copy=True), "duplicate")
    s.processed(s.deliver(auth, 202, copy=True), "duplicate")
    s.balance(10000, 1)
    print(f"OK подтверждение → видимое зачисление за {elapsed:.3f} с, дубли и поздний authorized")

    key = new_id()
    s.fault(create="disconnect")
    pending = s.topup(key=key, code=202)
    assert pending["payment_id"] is None
    s.fault(lookup="omit_last")
    assert s.topup(key=key, code=202)["payment_id"] is None
    s.fault()
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        repeated = list(pool.map(lambda _: s.topup(key=key, code=200), range(2)))
        assert all(r["topup_id"] == pending["topup_id"] for r in repeated)
        assert s.sql("SELECT count(*) FROM mock.mock_payments WHERE topup_id='" +
                     pending["topup_id"] + "'") == "1"
        s.processed(s.state(repeated[0]), "credited")
        s.balance(20000, 2)
        s.fault(create="wait")
        before = {t["topup_id"] for t in s.request("/api/me")["topups"]}
        pending_response = pool.submit(s.topup)
        ref = wait_for(lambda: next((t["topup_id"] for t in s.request("/api/me")["topups"]
                                    if t["topup_id"] not in before), None))
        found = wait_for(lambda: s.request("/payments/lookup", {"topup_ids": [ref]},
                                           token=s.service)["payments"])
        s.deliver(s.state(found[0], delivery="hold"), 202)
        wait_for(lambda: s.request("/api/topups/" + ref)["status"] == "credited", 1)
        assert not pending_response.done()
        s.fault()
        assert pending_response.result()["status"] == "credited"
    s.balance(30000, 3)
    print("OK потеря ответа, пропуск ID, параллельные повторы и ранний вебхук")

    p = s.topup()
    event = s.state(p, delivery="hold")
    raw = bytes.fromhex(s.sql("SELECT encode(body,'hex') FROM mock.mock_events WHERE event_id='" +
                              event + "'"))
    assert s.webhook(raw, 401, bad=True)["error"]["code"] == "invalid_signature"
    assert s.webhook(raw, 401, offset=-305)["error"]["code"] == "stale_delivery"
    s.webhook(b"{", 400)
    s.webhook(b"{}", 422)
    s.sql("REVOKE INSERT ON shop.inbox FROM shop_app")
    s.deliver(event, 503)
    assert s.sql(f"SELECT count(*) FROM shop.inbox WHERE event_id='{event}'") == "0"
    s.sql("GRANT INSERT ON shop.inbox TO shop_app")

    # Сбой на последнем UPDATE должен откатить уже выполненные изменения денег.
    s.sql("REVOKE UPDATE (processed_at) ON shop.inbox FROM shop_app")
    s.deliver(event, 202)
    wait_for(lambda: s.sql("SELECT tries>0 AND processed_at IS NULL FROM shop.inbox "
                           f"WHERE event_id='{event}'") == "t")
    s.balance(30000, 3)
    s.compose("kill", "shop")
    s.sql("GRANT UPDATE (processed_at) ON shop.inbox TO shop_app")
    s.compose("up", "-d", "--wait", "--no-deps", "shop")
    s.ports()
    s.processed(event, "credited")
    s.balance(40000, 4)
    assert s.webhook(raw, 200)["duplicate"]
    s.webhook(raw, 401, bad=True)
    s.webhook(raw, 401, offset=-305)
    print("OK отказ в приёме, откат при обработке, восстановление после SIGKILL без доставки")

    s.fault(lookup="limited", after=12)
    assert s.webhook(raw + b" ", 409)["error"]["code"] == "event_conflict"
    assert s.sql("SELECT encode(body_sha256,'hex') FROM shop.inbox WHERE event_id='" +
                 event + "'") == hashlib.sha256(raw).hexdigest()
    wait_for(lambda: s.sql("SELECT tries=1 AND retry_after_at>now() FROM shop.issues "
                           f"WHERE event_id='{event}'") == "t")
    s.fault()
    s.compose("kill", "shop")
    s.compose("up", "-d", "--wait", "--no-deps", "shop")
    s.ports()
    url = "/api/topups/" + p["topup_id"]
    assert s.request(url)["needs_review"]
    wait_for(lambda: not s.request(url)["needs_review"], 18)
    assert s.sql("SELECT resolved_at>=retry_after_at FROM shop.issues "
                 f"WHERE event_id='{event}'") == "t"
    s.balance(40000, 4)
    print("OK конфликт байтов, диагностика 429, сохранение Retry-After после рестарта")

    s.run("make", "down")
    s.run("make", "up")
    s.ports()
    s.run("make", "smoke")
    s.balance(40000, 4)
    assert s.request(url)["source"] == "webhook"
    assert s.sql("SELECT count(*) FROM shop.runs") == "0"
    assert s.sql("SELECT count(*) FROM shop.inbox WHERE processed_at IS NULL") == "0"
    print("OK перезапуск, 4 зачисления на 40000 центов, нет незавершённых событий и запусков сверки")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Для тестов отключите режим оптимизации Python")
    with tempfile.TemporaryDirectory(prefix="payments-topups-") as directory:
        stand = Stand(Path(directory))
        try:
            stand.run("make", "up")
            stand.run("make", "smoke")
            stand.compose("run", "--rm", "--no-deps", "-T", "migrate", "sh", "/db/test.sh")
            stand.ports()
            exercise(stand)
        finally:
            stand.compose("down", "--volumes", "--rmi", "local")
