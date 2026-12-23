"""Проверка пополнений через HTTP и PostgreSQL на изолированном стенде."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
from threading import Barrier
import time

from case_support import CaseStand, run_cases
from payment_stand import new_id, wait_for


class Topups(CaseStand):
    def prepare(self):
        self.run("make", "up")
        self.run("make", "smoke")
        self.compose("run", "--rm", "--no-deps", "-T", "migrate", "sh", "/db/test.sh")
        self.ports()

    def clean(self):
        # Только в созданном скриптом проекте. Сохраняем исходные неоплаченные заказы.
        self.fault()
        assert self.sql("SELECT count(*) FROM shop.runs") == "0"
        assert self.sql("SELECT count(*) FROM shop.inbox WHERE processed_at IS NULL") == "0"
        self.sql("""BEGIN;
            TRUNCATE shop.ledger, shop.attempts, shop.run_items, shop.issues, shop.inbox,
                     shop.topups, mock.mock_events, mock.mock_payments;
            UPDATE shop.wallets SET balance=0;
            COMMIT""")
        assert not self.balance(0, 0)["topups"]

    def restart(self):
        self.compose("up", "-d", "--wait", "--no-deps", "shop")
        self.ports()
        assert self.sql("SELECT count(*) FROM shop.runs") == "0"

    def body(self, event):
        return bytes.fromhex(self.sql("SELECT encode(body,'hex') FROM mock.mock_events "
                                      f"WHERE event_id='{event}'"))

    def counts(self, n):
        assert self.sql("SELECT (SELECT count(*) FROM shop.topups), "
                        "(SELECT count(*) FROM mock.mock_payments)") == f"{n}|{n}"


def amounts(s):
    for series in (("", "0", "-1", "1.005", "1,005"), ("1000000.01",), ("9"*100,)):
        s.clean()
        for value in series:
            assert s.topup(value, code=422)["error"]["code"] == "invalid_amount"
            s.counts(0)
            s.balance(0, 0)
    s.topup(currency="EUR", code=422)
    s.counts(0)
    for value, cents in (("0.01", "1"), ("1000000", "100000000")):
        s.clean()
        p = s.topup(value)
        assert p["amount_cents"] == cents and p["status"] == "pending"
        s.processed(s.state(p, "failed"), "rejected")
        s.balance(0, 0)

    s.clean()
    p = s.topup("12,34")
    auth = s.state(p, "authorized", "hold")
    event = s.state(p, "failed")
    s.processed(event, "rejected")
    before = s.balance(0, 0)
    rejected, = before["topups"]
    assert rejected["status"] == "rejected" and rejected["amount_cents"] == "1234"
    order = before["orders"][0]["order_id"]
    result = s.request(f"/api/orders/{order}/pay", {}, 409, headers={"Idempotency-Key": new_id()})
    assert result["error"]["code"] == "insufficient_funds"
    s.deliver(event, 200)
    s.processed(s.deliver(event, 202, copy=True), "duplicate")
    s.processed(s.deliver(auth, 202), "duplicate")
    assert before == s.balance(0, 0)
    s.evidence.update(rejected_payment_id=p["payment_id"], rejected_cents=1234)
    return "Ошибки суммы дали 422 без платежа, обе границы приняты. Отказ $12.34 сохранился, оплата отклонена"


def retries(s):
    s.clean()
    key = new_id()
    s.fault(create="disconnect")
    pending = s.topup(key=key, code=202)
    assert pending["payment_id"] is None
    s.counts(1)
    s.fault()
    gate = Barrier(2)

    def repeat(_):
        gate.wait(timeout=4)
        return s.topup(key=key, code=200)

    with ThreadPoolExecutor(2) as pool:
        a, b = pool.map(repeat, range(2))
    assert a["topup_id"] == b["topup_id"] == pending["topup_id"]
    assert a["payment_id"] and a["payment_id"] == b["payment_id"]
    assert s.sql("SELECT payment_id FROM mock.mock_payments WHERE topup_id='" +
                 pending["topup_id"] + "'") == a["payment_id"]
    s.counts(1)
    s.balance(0, 0)
    s.processed(s.state(a), "credited")
    before = s.balance(10000, 1)
    assert s.topup("0100,00", key, 200)["topup_id"] == a["topup_id"]
    for amount, currency in (("101", "USD"), ("100", "EUR")):
        assert s.topup(amount, key, 409, currency)["error"]["code"] == "key_conflict"
        s.counts(1)
        assert s.balance(10000, 1) == before
    second = s.topup()
    assert second["payment_id"] != a["payment_id"]
    s.processed(s.state(second), "credited")
    s.counts(2)
    s.balance(20000, 2)
    s.evidence.update(retried_payment_id=a["payment_id"], new_key_balance_cents=20000)

    # Отдельный неполный ответ поиска не должен возобновлять создание.
    s.clean()
    key = new_id()
    s.fault(create="disconnect")
    pending = s.topup(key=key, code=202)
    s.fault(lookup="omit_last")
    repeated = s.topup(key=key, code=202)
    assert repeated["topup_id"] == pending["topup_id"] and repeated["payment_id"] is None
    s.fault()
    found, = s.request("/payments/lookup", {"topup_ids": [pending["topup_id"]]},
                       token=s.service)["payments"]
    s.evidence["payments"][pending["topup_id"]] = found["payment_id"]
    s.counts(1)
    s.balance(0, 0)

    s.clean()
    s.fault(create="wait")
    with ThreadPoolExecutor(1) as pool:
        pending_response = pool.submit(s.topup)
        ref = wait_for(lambda: next((t["topup_id"] for t in s.request("/api/me")["topups"]), None))
        found, = wait_for(lambda: s.request("/payments/lookup", {"topup_ids": [ref]},
                                            token=s.service)["payments"])
        event = s.state(found, delivery="hold")
        s.deliver(event, 202)
        wait_for(lambda: s.read(found)["status"] == "credited", 1)
        assert not pending_response.done()
        s.fault()
        assert pending_response.result() == s.read(found)
    s.counts(1)
    s.balance(10000, 1)
    s.evidence["early_payment_id"] = found["payment_id"]
    return "Два повтора нашли один платёж, новый ключ довёл баланс до $200. Отдельно ранний вебхук дал $100"


def authenticity(s):
    for reason, options in (("invalid_signature", dict(bad=True)), ("stale_delivery", dict(offset=-305))):
        s.clean()
        p = s.topup()
        event = s.state(p, delivery="hold")
        raw = s.body(event)
        assert s.webhook(raw, 401, **options)["error"]["code"] == reason
        logs = s.compose("logs", "--no-color", "shop")
        rejected, = [json.loads(line.split("stage10 ", 1)[1]) for line in logs.splitlines()
                     if "stage10 " in line and f'"reason":"{reason}"' in line]
        assert rejected["http_status"] == 401 and rejected["request_id"]
        assert not any(rejected[k] for k in ("topup_id", "payment_id", "event_id"))
        s.evidence.setdefault("rejections", {})[reason] = rejected["request_id"]
        view = s.read(p)
        assert view["status"] == "pending" and not view["needs_review"]
        assert s.sql("SELECT count(*) FROM shop.inbox") == "0"
        s.balance(0, 0)
        assert s.deliver(event, 202) == event
        s.processed(event, "credited")
        before = s.balance(10000, 1)
        assert s.webhook(raw, 401, **options)["error"]["code"] == reason
        assert before == s.balance(10000, 1)


def discrepancies(s):
    for reason, change in (("unknown_topup", dict(topup_id=new_id())),
                           ("owner_mismatch", dict(owner_id=new_id())),
                           ("currency_mismatch", dict(currency="EUR")),
                           ("amount_mismatch", dict(amount_cents="10100"))):
        s.clean()
        p = s.topup()
        event = s.state(p, delivery="hold")
        bad = json.loads(s.body(event))
        bad["payment"].update(change)
        # 429 оставляет время проверить открытую проблему после реального запроса к моку.
        s.fault(lookup="limited", after=30)
        s.webhook(json.dumps(bad).encode(), 202)
        s.processed(event, "conflict")
        wait_for(lambda: s.sql("SELECT tries=1 AND retry_after_at>now() AND resolved_at IS NULL "
                               f"AND reason='{reason}' FROM shop.issues WHERE event_id='{event}'") == "t")
        view = s.read(p)
        assert view["status"] == "pending"
        if reason == "unknown_topup":
            assert s.sql("SELECT topup_id IS NULL FROM shop.issues") == "t"
        else:
            assert view["needs_review"] and view["review_reason"] == reason
            s.processed(s.deliver(event, 202, copy=True), "conflict")
        s.balance(0, 0)
        s.evidence.setdefault("issues", {})[event] = reason


def final_conflict(s):
    s.clean()
    p = s.topup()
    auth = s.state(p, "authorized")
    s.processed(auth, "pending")
    s.balance(0, 0)
    start = time.monotonic()
    event = s.state(p)
    wait_for(lambda: s.read(p)["status"] == "credited", 2)
    elapsed = time.monotonic() - start
    s.processed(event, "credited")
    before = s.balance(10000, 1)
    s.deliver(event, 200)
    s.processed(s.deliver(event, 202, copy=True), "duplicate")
    s.processed(s.deliver(auth, 202, copy=True), "duplicate")
    assert before == s.balance(10000, 1)
    # Мок не меняет финал. Подписываем противоречивое событие тестовым ключом.
    failed = json.loads(s.body(event))
    failed["event_id"] = new_id()
    failed["payment"]["status"] = "failed"
    s.fault(lookup="limited", after=30)
    s.webhook(json.dumps(failed).encode(), 202)
    s.processed(failed["event_id"], "conflict")
    view = s.read(p)
    assert view["status"] == "credited" and view["needs_review"]
    assert view["review_reason"] == "final_state_conflict"
    assert s.balance(10000, 1)["movements"] == before["movements"]
    s.evidence["issues"][failed["event_id"]] = view["review_reason"]
    print(f"OK подтверждение за {elapsed:.3f} с, дубли, поздний authorized и конфликт финалов")


def access(s):
    s.clean()
    s.request("/api/me", code=401, token=s.controller)
    s.request("/api/me?owner_id=" + new_id(), code=400)
    s.request("/api/topups/" + new_id(), code=404)
    s.request("/test/faults", {}, 401, token=s.buyer, method="PUT")
    s.webhook(b"{", 400)
    s.webhook(b"{}", 422)
    authenticity(s)
    discrepancies(s)
    final_conflict(s)

    s.clean()
    p = s.topup()
    event = s.state(p, delivery="hold")
    raw = s.body(event)
    s.deliver(event, 202)
    s.processed(event, "credited")
    before = s.balance(10000, 1)
    # Сравниваем всю исходную строку без вывода сохранённых фактов.
    fingerprint = "SELECT sha256(convert_to(i::text, 'UTF8')) FROM shop.inbox i"
    original = s.sql(fingerprint)
    s.fault(lookup="limited", after=12)
    assert s.webhook(raw + b" ", 409)["error"]["code"] == "event_conflict"
    assert s.sql(fingerprint) == original
    assert s.sql("SELECT encode(body_sha256,'hex') FROM shop.inbox WHERE event_id='" +
                 event + "'") == hashlib.sha256(raw).hexdigest()
    wait_for(lambda: s.sql("SELECT tries=1 AND retry_after_at>now() FROM shop.issues "
                           f"WHERE event_id='{event}'") == "t")
    s.fault()
    s.compose("kill", "shop")
    s.restart()
    assert s.read(p)["review_reason"] == "event_conflict" and s.read(p)["needs_review"]
    wait_for(lambda: not s.read(p)["needs_review"], 18)
    assert s.sql("SELECT resolved_at>=retry_after_at FROM shop.issues "
                 f"WHERE event_id='{event}'") == "t"
    assert before == s.balance(10000, 1)
    s.evidence["issues"][event] = "event_conflict"
    return "Две ошибки 401, свежие доставки приняты. Четыре расхождения без денег, конфликты финала и байтов сохранили $100"


def interrupted_delivery(s):
    s.clean()
    p = s.topup()
    s.state(p, "authorized", "drop")
    # Не даём отправителю записать ответ 503. В БД останется уже списанная попытка.
    s.sql("""
        REVOKE INSERT ON shop.inbox FROM shop_app;
        CREATE FUNCTION public.pause_delivery() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN PERFORM pg_sleep(60); RETURN NEW; END $$;
        CREATE TRIGGER pause_delivery BEFORE UPDATE OF delivery_state ON mock.mock_events
        FOR EACH ROW EXECUTE FUNCTION public.pause_delivery()
    """)
    event = s.state(p)
    pid = wait_for(lambda: s.sql("SELECT pid FROM pg_stat_activity WHERE usename='mock_app' "
                                 "AND wait_event='PgSleep'"), 4)
    assert pid.isdecimal()
    s.compose("kill", "mock")
    s.sql(f"SELECT pg_terminate_backend({pid}) FROM pg_stat_activity WHERE pid={pid} "
          "AND usename='mock_app' AND wait_event='PgSleep'")
    s.sql("""DROP TRIGGER pause_delivery ON mock.mock_events; DROP FUNCTION public.pause_delivery();
             GRANT INSERT ON shop.inbox TO shop_app""")
    assert any(event in line and '"http_status":503' in line
               for line in s.compose("logs", "--no-color", "shop").splitlines())
    s.balance(0, 0)
    deadline = s.sql("SELECT next_try_at FROM mock.mock_events WHERE mode='send' "
                     "AND tries=1 AND max_tries=3 AND delivery_state='waiting'")
    assert deadline
    s.compose("up", "-d", "--wait", "--no-deps", "mock")
    s.ports()
    s.processed(event, "credited")
    wait_for(lambda: s.sql(f"""
        SELECT m.tries=2 AND delivery_state='delivered' AND received_at>='{deadline}'
               AND signed_at>occurred_at AND body_sha256=sha256(body)
        FROM mock.mock_events m JOIN shop.inbox i USING(event_id) WHERE event_id='{event}'
    """) == "t")
    assert s.sql("SELECT mode, tries FROM mock.mock_events WHERE mode!='send' "
                 "ORDER BY mode") == "drop|0\nhold|0"
    assert s.sql("SELECT count(*) FROM shop.inbox") == "1"
    s.balance(10000, 1)
    s.evidence.update(restarted_mock_event_id=event, delivery_attempts=2)


def failures(s):
    s.clean()
    p = s.topup()
    event = s.state(p, delivery="hold")
    s.sql("REVOKE INSERT ON shop.inbox FROM shop_app")
    s.deliver(event, 503)
    assert s.sql("SELECT count(*) FROM shop.inbox") == "0"
    assert s.read(p)["status"] == "pending"
    s.balance(0, 0)
    s.sql("GRANT INSERT ON shop.inbox TO shop_app")
    s.deliver(event, 202)
    s.processed(event, "credited")
    s.balance(10000, 1)

    s.clean()
    p = s.topup()
    event = s.state(p, delivery="hold")
    with s.locked_wallet():
        s.deliver(event, 202)
        s.waiting(1)
        s.compose("kill", "shop")
    assert s.sql("SELECT processed_at IS NULL AND tries=0 FROM shop.inbox") == "t"
    assert s.sql("SELECT balance, (SELECT count(*) FROM shop.ledger) FROM shop.wallets") == "0|0"
    s.restart()
    s.processed(event, "credited")
    before = s.balance(10000, 1)
    assert s.webhook(s.body(event), 200)["duplicate"]
    assert before == s.balance(10000, 1)

    s.clean()
    p = s.topup()
    event = s.state(p, delivery="hold")
    # Сбой на последнем UPDATE должен откатить уже выполненные изменения денег.
    s.sql("REVOKE UPDATE (processed_at) ON shop.inbox FROM shop_app")
    s.deliver(event, 202)
    wait_for(lambda: s.sql("SELECT tries>0 AND processed_at IS NULL FROM shop.inbox "
                           f"WHERE event_id='{event}'") == "t")
    assert s.read(p)["status"] == "pending"
    s.balance(0, 0)
    s.compose("kill", "shop")
    s.sql("GRANT UPDATE (processed_at) ON shop.inbox TO shop_app")
    s.restart()
    s.processed(event, "credited")
    before = s.balance(10000, 1)
    s.run("make", "down")
    s.run("make", "up")
    s.ports()
    s.run("make", "smoke")
    assert before == s.balance(10000, 1)
    assert s.read(p)["source"] == "webhook"
    assert s.sql("SELECT count(*) FROM shop.runs") == "0"
    assert s.sql("SELECT count(*) FROM shop.inbox WHERE processed_at IS NULL") == "0"
    interrupted_delivery(s)
    return "После 503, остановки после 202, отката и перезапуска мока в каждом прогоне одно зачисление $100 без сверки"


if __name__ == "__main__":
    run_cases(Topups, {"AC02": amounts, "AC11": access, "AC14": retries, "AC16": failures})
