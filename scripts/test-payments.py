"""Оплата через HTTP на одноразовом стенде Compose. Python 3.9+."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import datetime, timezone
import http.client
import json
from pathlib import Path
import subprocess
import tempfile
from threading import Barrier
import uuid

from payment_stand import Stand, new_id, wait_for


@contextmanager
def database(stand):
    # Отдельная сессия администратора нужна для барьера и подготовки данных.
    cmd = ["docker", "compose", "exec", "-T", "db", "psql", "-XqAt",
           "-U", "postgres", "-d", "payments", "-v", "ON_ERROR_STOP=1"]
    with subprocess.Popen(cmd, cwd=stand.path, env=stand.env, stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, text=True) as proc:
        def sql(query):
            proc.stdin.write(query + ";\n\\echo done\n")
            proc.stdin.flush()
            rows = []
            for line in proc.stdout:
                if line.strip() == "done":
                    return "\n".join(rows).strip()
                rows.append(line.rstrip())
            raise RuntimeError("Сессия psql завершилась до ответа")

        sql("SET statement_timeout='5s'; SET idle_in_transaction_session_timeout='6s'")
        try:
            yield sql
        finally:
            proc.stdin.close()
            assert proc.wait(timeout=10) == 0


def fresh(s, sql, amount="100"):
    # Только в созданном ниже проекте. У каждой пары заказов свои UUID.
    owner = s.request("/api/me")["owner_id"]
    a, b = new_id(), new_id()
    sql(f"""BEGIN;
        TRUNCATE shop.ledger, shop.attempts, shop.orders, shop.run_items, shop.runs,
                 shop.issues, shop.inbox, shop.topups, shop.wallets,
                 mock.mock_events, mock.mock_payments;
        INSERT INTO shop.wallets(owner_id) VALUES ('{owner}');
        INSERT INTO shop.orders(id,owner_id,price,status) VALUES ('{a}','{owner}',8000,'unpaid'),
                                       ('{b}','{owner}',8000,'unpaid');
        COMMIT""")
    if amount:
        credit(s, sql, amount)
    return a, b


def credit(s, sql, amount, key=None):
    payment = s.topup(amount, key)
    print("payment_id=" + payment["payment_id"])
    event = s.state(payment)
    wait_for(lambda: sql(f"""SELECT result FROM shop.inbox WHERE event_id='{event}'
        AND EXISTS (SELECT 1 FROM mock.mock_events WHERE event_id='{event}'
                    AND delivery_state='delivered')""") == "credited")


def path(order):
    return f"/api/orders/{order}/pay"


def headers(s, key):
    return {"Content-Type": "application/json", "X-Demo-Token": s.buyer, "Idempotency-Key": key}


def pay(s, order, key, gate=None):
    conn = http.client.HTTPConnection(s.addr["shop"], timeout=6)
    try:
        conn.connect()
        if gate:
            gate.wait(timeout=4)
        start = datetime.now(timezone.utc)
        conn.request("POST", path(order), b"{}", headers(s, key))
        r = conn.getresponse()
        body = json.loads(r.read())
        finish = datetime.now(timezone.utc)
        rid = r.getheader("X-Request-Id")
        assert uuid.UUID(rid).version == 4 and r.getheader("Cache-Control") == "no-store"
        assert r.getheader("Content-Type").startswith("application/json")
        assert r.status in (200, 409), (order, rid, r.status, body)
        return r.status, body, start, finish, rid
    finally:
        conn.close()


def race(s, sql, orders, keys):
    # Держим строку кошелька, пока обе транзакции магазина не дойдут
    # до блокировки. После снятия барьера соревнование разрешает сам магазин.
    gate = Barrier(2)
    with ThreadPoolExecutor(2) as pool:
        sql("BEGIN; SELECT balance FROM shop.wallets FOR UPDATE")
        try:
            jobs = [pool.submit(pay, s, o, k, gate) for o, k in zip(orders, keys)]

            def overlap():
                for job in jobs:
                    if job.done():
                        raise AssertionError(("Запрос завершился до барьера", job.result()))
                sql("SELECT pg_stat_clear_snapshot()")
                return sql("""SELECT count(*) FROM pg_stat_activity
                    WHERE usename='shop_app' AND state='active' AND wait_event_type='Lock'
                    AND query ILIKE '%shop.wallets%FOR UPDATE%'""") == "2"

            wait_for(overlap, 2)
        finally:
            sql("ROLLBACK")
        x, y = [job.result() for job in jobs]
    # Вывод из двух потоков может смешать поля двух запросов в одной строке.
    for order, (code, _, start, finish, rid) in zip(orders, (x, y)):
        print(order, rid, start.isoformat(), finish.isoformat(), code)
    assert x[4] != y[4] and max(x[2], y[2]) < min(x[3], y[3])
    return x[:2], y[:2]


def paid(body, order):
    assert body == dict(attempt_id=body["attempt_id"], order_id=order, status="paid",
                        amount_cents="8000", currency="USD", movement_id=body["movement_id"])
    assert all(uuid.UUID(body[k]).version == 4 for k in ("attempt_id", "movement_id"))


def refusal(body, reason):
    attempt = body["error"]["attempt_id"]
    assert uuid.UUID(attempt).version == 4
    assert body == {"error": dict(code=reason, retryable=False, attempt_id=attempt)}
    return attempt


def check_state(s, sql, balance, orders, deltas):
    view = s.request("/api/me")
    assert view["balance_cents"] == str(balance) and sum(deltas) == balance
    assert {o["order_id"]: o["status"] for o in view["orders"]} == orders
    assert sorted(int(m["amount_cents"]) for m in view["movements"]) == sorted(deltas)
    for m in view["movements"]:
        if m["source"] == "order":
            assert orders[m["order_id"]] == "paid" and m["amount_cents"] == "-8000"
            assert all(m[k] is None for k in ("topup_id", "payment_id", "run_id"))
    assert sql("""SELECT balance, (SELECT count(*) FROM shop.ledger),
        (SELECT coalesce(sum(delta),0) FROM shop.ledger) FROM shop.wallets""") == (
            f"{balance}|{len(deltas)}|{balance}")
    return view


def created_orders(s, sql):
    def create(key, code=201, **overrides):
        body = {"name": "Наушники", "price": "500,00", **overrides}
        return s.request("/api/orders", body, code, headers={"Idempotency-Key": key})

    before = s.request("/api/me")
    for token in ("", s.ops, s.controller, s.service):
        s.request("/api/orders", {}, 401, token=token)
    s.request("/api/orders", {}, 400)
    for extra in (dict(owner_id=new_id()), dict(status="paid"), dict(price=12), dict(name=None)):
        create(new_id(), 400, **extra)
    for price in ["0", "-1", "1.005", "1e2", "1000000.01", "9"*600]:
        assert create(new_id(), 422, price=price)["error"]["code"] == "invalid_amount"
    for name in [" ", "a\0b", "a\nb", "\u200b\u200d", "\u2800\u3164", "\u0301", "я"*121]:
        assert create(new_id(), 422, name=name)["error"]["code"] == "invalid_name"
    assert before == s.request("/api/me")

    # Две одновременные отправки с одним ключом создают одну строку.
    key = new_id()
    gate = Barrier(2)

    def send():
        conn = http.client.HTTPConnection(s.addr["shop"], timeout=6)
        try:
            conn.connect()
            gate.wait(timeout=4)
            conn.request("POST", "/api/orders", json.dumps(dict(name=" Наушники ", price="0500.0")), headers(s, key))
            response = conn.getresponse()
            return response.status, json.loads(response.read())
        finally:
            conn.close()

    with ThreadPoolExecutor(2) as pool:
        replies = sorted([job.result() for job in [pool.submit(send), pool.submit(send)]], key=lambda r: r[0])
    a = replies[0][1]
    assert replies == [(200, a), (201, a)]
    assert a["name"] == "Наушники" and a["price_cents"] == "50000" and a["status"] == "unpaid"
    assert create(key, 200) == a
    for changes in (dict(name="Другие"), dict(price="500.01")):
        assert create(key, 409, **changes)["error"]["code"] == "key_conflict"
    tiny = create(new_id(), name="\ufeff 👩‍💻 ", price="0.01")
    assert tiny["price_cents"] == "1" and tiny["name"] == "👩‍💻"
    assert create(new_id(), price="1000000")["price_cents"] == "100000000"
    s.balance(0, 0)
    credit(s, sql, "840")
    for price, balance, count in [("500", 34000, 2), ("200", 14000, 3)]:
        keys = (key if count == 2 else new_id(), new_id())
        pair = [a if count == 2 else create(keys[0], price=price), create(keys[1], price=price)]
        ids = [o["order_id"] for o in pair]
        assert len(set(ids)) == 2 and pair[0]["number"] != pair[1]["number"]
        s.request(path(ids[0]), {"price": "1"}, 400, headers={"Idempotency-Key": new_id()})
        results = race(s, sql, ids, (new_id(), new_id()))
        assert sorted(code for code, _ in results) == [200, 409]
        for k, order, (code, body) in zip(keys, pair, results):
            if code == 200:
                assert body["amount_cents"] == order["price_cents"]
                order["status"] = "paid"
            else:
                refusal(body, "insufficient_funds")
            assert create(k, 200, price=price) == order
        s.balance(balance, count)
    assert len(s.request("/api/me")["orders"]) == 8
    print("OK создание, повторы, два пересечения без сброса, баланс $140")


def ac06(s, sql):
    for i in range(100):
        print(f"AC06 {i+1}/100")
        orders = fresh(s, sql)
        keys = new_id(), new_id()
        responses = race(s, sql, orders, keys)
        assert sorted(code for code, _ in responses) == [200, 409], responses
        winner = 0 if responses[0][0] == 200 else 1
        a, b = orders[winner], orders[1-winner]
        success = responses[winner][1]
        paid(success, a)
        refused = refusal(responses[1-winner][1], "insufficient_funds")
        view = check_state(s, sql, 2000, {a: "paid", b: "unpaid"}, [10000, -8000])
        assert [m["movement_id"] for m in view["movements"] if m["source"] == "order"] == [
            success["movement_id"]]
        rows = sql("""SELECT a.id, a.order_id, a.key, a.outcome, l.id
                      FROM shop.attempts a LEFT JOIN shop.ledger l ON l.attempt_id=a.id""")
        assert sorted(rows.splitlines()) == sorted([
            f"{success['attempt_id']}|{a}|{keys[winner]}|paid|{success['movement_id']}",
            f"{refused}|{b}|{keys[1-winner]}|insufficient|"])
    print("OK AC06 100/100, 0 нарушений, две транзакции в каждом прогоне, остаток 2000 центов")


def lose_response(s, sql, order, key, outcome):
    # Не читаем HTTP-ответ. Независимое соединение должно увидеть COMMIT до закрытия.
    conn = http.client.HTTPConnection(s.addr["shop"], timeout=6)
    try:
        conn.request("POST", path(order), b"{}", headers(s, key))
        return wait_for(lambda: sql(f"""SELECT id FROM shop.attempts WHERE key='{key}'
                              AND order_id='{order}' AND outcome='{outcome}'"""))
    finally:
        conn.close()


def ac08(s, sql):
    a, b = fresh(s, sql, "160")
    keys = new_id(), new_id()
    results = race(s, sql, (a, a), keys)
    assert sorted(code for code, _ in results) == [200, 409]
    for key, (code, body) in zip(keys, results):
        if code == 200:
            paid(body, a)
        else:
            refusal(body, "already_paid")
        assert pay(s, a, key)[:2] == (code, body)
    check_state(s, sql, 8000, {a: "paid", b: "unpaid"}, [16000, -8000])
    key = new_id()
    x, y = race(s, sql, (b, b), (key, key))
    assert x == y and x[0] == 200
    paid(x[1], b)
    check_state(s, sql, 0, {a: "paid", b: "paid"}, [16000, -8000, -8000])
    assert sql("SELECT count(*) FROM shop.attempts") == "3"
    print("OK AC08 один заказ, разные и совпадающие ключи, точный остаток")

    a, b = fresh(s, sql)
    key = new_id()
    # Запрещаем финальную смену статуса после списания только в тестовой БД.
    sql("""CREATE FUNCTION public.reject_paid() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN RAISE EXCEPTION 'test rollback'; END $$;
           CREATE TRIGGER reject_paid BEFORE UPDATE ON shop.orders
            FOR EACH ROW WHEN (NEW.status='paid') EXECUTE FUNCTION public.reject_paid()""")
    try:
        err = s.request(path(a), {}, 503, headers={"Idempotency-Key": key})
        assert err["error"] == dict(code="temporarily_unavailable", retryable=True)
    finally:
        sql("DROP TRIGGER reject_paid ON shop.orders; DROP FUNCTION public.reject_paid()")
    assert sql("SELECT count(*) FROM shop.attempts") == "0"
    check_state(s, sql, 10000, {a: "unpaid", b: "unpaid"}, [10000])
    attempt = lose_response(s, sql, a, key, "paid")
    after = check_state(s, sql, 2000, {a: "paid", b: "unpaid"}, [10000, -8000])
    code, body = pay(s, a, key)[:2]
    assert code == 200 and body["attempt_id"] == attempt
    paid(body, a)
    assert sql("SELECT id FROM shop.ledger WHERE source='order'") == body["movement_id"]
    assert pay(s, b, key)[:2] == (409, {"error": dict(code="key_conflict", retryable=False)})
    assert after == s.request("/api/me") and sql("SELECT count(*) FROM shop.attempts") == "1"
    print("OK AC08 полный откат, потеря ответа после COMMIT, повтор и конфликт ключа")


def ac11(s, sql):
    a, b = fresh(s, sql)
    owner, foreign, topup = new_id(), new_id(), new_id()
    sql(f"""INSERT INTO shop.wallets(owner_id) VALUES ('{owner}');
          INSERT INTO shop.orders(id,owner_id,price,status) VALUES ('{foreign}', '{owner}', 8000, 'unpaid');
          INSERT INTO shop.topups(id,owner_id,key,amount,currency,provider,created_at,status)
          VALUES ('{topup}','{owner}','{new_id()}',10000,'USD','mock',now(),'pending')""")
    s.request("/api/me?owner_id=" + owner, code=400)
    s.request("/api/topups/" + topup, code=404)
    key = new_id()
    h = {"Idempotency-Key": new_id()}
    forged = {"price_cents": "100", "owner_id": owner}
    s.request(path(a), {}, 401, token=s.ops, headers=h)
    for data in ({"price_cents": "100"}, {"owner_id": owner}, forged):
        s.request(path(a), data, 400, headers=h)
    assert sql("SELECT count(*) FROM shop.attempts") == "0"
    assert pay(s, a, key)[0] == 200
    h = {"Idempotency-Key": key}
    before = s.request("/api/me")
    missing = s.request(path(new_id()), forged, 404, headers=h)
    for fields in (h, {}, {"Idempotency-Key": "invalid"}):
        assert s.request(path(foreign), forged, 404, headers=fields) == missing
    assert s.request(path(foreign), {}, 404, headers={"Idempotency-Key": new_id()}) == missing
    assert sql(f"SELECT status FROM shop.orders WHERE id='{foreign}'") == "unpaid"
    assert sql(f"SELECT balance FROM shop.wallets WHERE owner_id='{owner}'") == "0"
    assert sql("SELECT count(*) FROM shop.attempts") == "1"
    view = s.request("/api/me")
    assert view == before and all(t["topup_id"] != topup for t in view["topups"])
    assert {o["order_id"] for o in view["orders"]} == {a, b}
    assert view["balance_cents"] == "2000"
    print("OK AC11 второй владелец, приоритет доступа и серверная цена")


def ac15(s, sql):
    a, b = fresh(s, sql, None)
    key = new_id()
    attempt = lose_response(s, sql, a, key, "insufficient")
    credit(s, sql, "100", key)  # Области ключей пополнения и оплаты независимы.
    s.compose("restart", "shop")
    s.compose("up", "-d", "--wait", "--no-deps", "shop")
    s.ports()
    saved = pay(s, a, key)[:2]
    assert saved[0] == 409 and refusal(saved[1], "insufficient_funds") == attempt
    check_state(s, sql, 10000, {a: "unpaid", b: "unpaid"}, [10000])
    assert pay(s, a, new_id())[0] == 200
    assert pay(s, a, key)[:2] == saved
    check_state(s, sql, 2000, {a: "paid", b: "unpaid"}, [10000, -8000])
    assert sql("SELECT count(*) FROM shop.attempts") == "2"
    print("OK AC15 отказ сохранён после пополнения, рестарта и последующей оплаты")


def recovered_payment(s, sql):
    a, b = fresh(s, sql, None)
    payment = s.topup()
    print("payment_id=" + payment["payment_id"])
    event = s.state(payment, delivery="hold")
    url = "/ops/reconciliations"
    run = s.request(url, {}, 202, s.ops)["run_id"]
    wait_for(lambda: s.request(url + "/" + run, token=s.ops)["status"] == "success")
    key = new_id()
    sql("BEGIN; SELECT balance FROM shop.wallets FOR UPDATE")
    try:
        err = s.request(path(a), {}, 503, headers={"Idempotency-Key": key})
        assert err["error"] == dict(code="temporarily_unavailable", retryable=True)
    finally:
        sql("ROLLBACK")
    assert sql("SELECT count(*) FROM shop.attempts") == "0"
    results = race(s, sql, (a, b), (key, key))
    assert sorted(code for code, _ in results) == [200, 409]
    assert (409, {"error": dict(code="key_conflict", retryable=False)}) in results
    winner = next(data["order_id"] for code, data in results if code == 200)
    states = {o: "paid" if o == winner else "unpaid" for o in (a, b)}
    before = check_state(s, sql, 2000, states, [10000, -8000])
    assert [m["run_id"] for m in before["movements"] if m["source"] == "reconciliation"] == [run]
    s.deliver(event, 202)
    s.processed(event, "duplicate")
    assert s.request("/api/me") == before
    assert sql("SELECT count(*) FROM shop.attempts") == "1"
    print("OK оплата после сверки, таймаут блокировки, конфликт ключа и поздний вебхук")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Для тестов отключите режим оптимизации Python")
    with tempfile.TemporaryDirectory(prefix="payments-orders-") as directory:
        stand = Stand(Path(directory))
        try:
            stand.run("make", "up")
            stand.ports()
            with database(stand) as query:
                created_orders(stand, query)
                ac08(stand, query)
                ac11(stand, query)
                ac15(stand, query)
                recovered_payment(stand, query)
                ac06(stand, query)
        finally:
            stand.compose("down", "-v", "--rmi", "local")
