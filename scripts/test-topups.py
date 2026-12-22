"""Проверка пополнений через HTTP и PostgreSQL на изолированном стенде."""
import concurrent.futures
import hashlib
from pathlib import Path
import tempfile
import time

from payment_stand import Stand, new_id, wait_for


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
