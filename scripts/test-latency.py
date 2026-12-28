"""AC01 через HTTP. Обе задержки берём только из часов процесса shop."""
import json
from pathlib import Path
import re
import tempfile
import uuid

from payment_stand import Stand, new_id, wait_for


def measurements(s, event, topup):
    def records():
        log = s.compose("logs", "--no-color", "--no-log-prefix", "shop")
        rows = [json.loads(line.partition("stage10 ")[2]) for line in log.splitlines()
                if "stage10 " in line]
        return rows if len(rows) >= 2 else None

    # На чистом стенде ожидается ровно одна доставка и одна обработка.
    # COMMIT потребителя может опередить отправку ответа.
    rows = wait_for(records)
    assert len(rows) == 2
    by_kind = {r["kind"]: r for r in rows}
    delivery, processing = by_kind["delivery"], by_kind["processing"]
    for row in rows:
        assert type(row["v"]) is int and row["v"] == 1
        assert isinstance(row["process_id"], str) and row["process_id"]
        assert row["event_id"] == event and row["reason"] == ""
        assert all(row[k] == topup[k] for k in ("topup_id", "payment_id"))
        for key in ("started", "ack" if row is delivery else "finished"):
            assert type(row[key + "_ns"]) is int and row[key + "_ns"] >= 0
            assert re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z", row[key + "_at"])
    assert delivery["http_status"] == 202 and delivery["duplicate"] is False
    assert uuid.UUID(delivery["request_id"]).version == 4
    assert processing["result"] == "credited"
    assert delivery["process_id"] == processing["process_id"], "Рестарт, сквозной замер невозможен"
    start = delivery["started_ns"]
    assert start <= processing["started_ns"] <= processing["finished_ns"]
    assert start <= delivery["ack_ns"]
    return delivery["ack_ns"] - start, processing["finished_ns"] - start


def exercise(s):
    # После smoke прогреваем чтение магазина и проверяем исходное состояние.
    s.balance(0, 0)
    initial = s.request("/api/me")
    assert not initial["topups"] and initial["currency"] == "USD"
    first, second = initial["orders"]
    for order in initial["orders"]:
        assert order["status"] == "unpaid" and order["price_cents"] == "8000" and order["currency"] == "USD"

    topup = s.topup("100")
    assert topup["status"] == "pending" and topup["payment_id"]
    assert topup["amount_cents"] == "10000" and topup["currency"] == "USD"
    pending = s.request("/api/me")
    assert pending["balance_cents"] == "0" and not pending["movements"]
    assert [(t["topup_id"], t["status"]) for t in pending["topups"]] == [(topup["topup_id"], "pending")]

    print("payment_id=" + topup["payment_id"])
    event = s.state(topup)
    wait_for(lambda: s.sql("""SELECT i.event_id FROM shop.inbox i
        JOIN mock.mock_events e USING (event_id)
        WHERE i.result='credited' AND i.tries=0 AND e.delivery_state='delivered' AND e.tries=1""") == event)
    ack, funds = measurements(s, event, topup)
    print(f"AC01 event_id={event} HTTP 202 за {ack / 1e6:.6f} мс, средства за {funds / 1e6:.6f} мс")

    credited = s.request("/api/me")
    assert credited["balance_cents"] == "10000"
    item, = credited["topups"]
    credit, = credited["movements"]
    assert item["status"] == "credited" and credit["amount_cents"] == "10000"
    for row in (item, credit):
        assert row["source"] == "webhook" and row["run_id"] is None
        assert all(row[k] == topup[k] for k in ("topup_id", "payment_id", "currency"))

    order_id = first["order_id"]
    paid = s.request(f"/api/orders/{order_id}/pay", {}, headers={"Idempotency-Key": new_id()})
    assert paid["order_id"] == order_id and paid["status"] == "paid"
    final = s.request("/api/me")
    assert final["balance_cents"] == "2000"
    assert {o["order_id"]: o["status"] for o in final["orders"]} == {order_id: "paid", second["order_id"]: "unpaid"}
    assert len(final["movements"]) == 2 and credit in final["movements"]
    debit, = [m for m in final["movements"] if m["source"] == "order"]
    assert debit["amount_cents"] == "-8000" and debit["currency"] == "USD"
    assert debit["movement_id"] == paid["movement_id"] and debit["order_id"] == order_id

    s.balance(2000, 2)
    assert s.sql("SELECT count(*) FROM shop.runs") == "0"
    assert s.sql("""SELECT l.id, source, delta, i.event_id, topup_id, payment_id, order_id, run_id
        FROM shop.ledger l LEFT JOIN shop.inbox i ON i.id=l.inbox_id ORDER BY delta DESC""") == (
        f"{credit['movement_id']}|webhook|10000|{event}|{topup['topup_id']}|{topup['payment_id']}||\n"
        f"{debit['movement_id']}|order|-8000||||{order_id}|")
    assert funds <= 2_000_000_000, "Средства стали доступны позже локальной цели 2 с"
    print("OK без сверки, +100 USD, оплачен один заказ за 80 USD, остаток 20 USD")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Для тестов отключите режим оптимизации Python")
    with tempfile.TemporaryDirectory(prefix="payments-latency-") as directory:
        stand = Stand(Path(directory))
        try:
            stand.run("make", "up")
            stand.run("make", "smoke")
            stand.ports()
            exercise(stand)
        finally:
            stand.compose("down", "--volumes", "--rmi", "local")
