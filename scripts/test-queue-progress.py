"""Штатная очередь send и пропущенный платёж за пределами бюджета одного цикла."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import tempfile
import time

from payment_stand import Stand, wait_for


def verify_sender(s):
    def send(_):
        payment = s.topup("1")
        s.state(payment)
        return payment["payment_id"]

    ids = set()
    for volume, clients in ((10, 1), (100, 20), (10, 1)):
        with ThreadPoolExecutor(max_workers=clients) as workers:
            batch = list(workers.map(send, range(volume)))
        assert len(set(batch)) == volume and ids.isdisjoint(batch)
        ids.update(batch)
        wait_for(lambda: s.sql("SELECT count(*) FROM mock.mock_events "
                               "WHERE mode='send' AND delivery_state='delivered'") == str(len(ids)), 60)
        wait_for(lambda: len(s.request("/api/me")["movements"]) == len(ids), 60)
        s.balance(len(ids) * 100, len(ids))
        view = s.request("/api/me")
        assert {m["payment_id"] for m in view["movements"] if m["source"] == "webhook"} == ids
        print(f"OK send {volume} платежей, клиентов {clients}, всего зачислено {len(ids)} USD")
    assert s.sql("SELECT count(*) FROM shop.runs") == "0"


def verify_progress(s):
    # За 500 мс при лимите 5 запросов/с и размере партии 1 нельзя
    # дойти до 11-й позиции ни в первом, ни во втором цикле.
    queue = [s.topup("1") for _ in range(11)]
    lost = queue[-1]
    s.state(lost, delivery="drop")
    runs = "/ops/reconciliations"
    seen = []
    for cycle in range(1, 12):
        if cycle > 1:
            time.sleep(1.05)  # Начать следующий цикл с пустым окном лимита.
        rid = s.request(runs, {}, 202, s.ops)["run_id"]

        def finished():
            report = s.request(runs + "/" + rid, token=s.ops)
            return report if report["status"] != "running" else None

        run = wait_for(finished)
        assert run["status"] == "partial" and run["reason"] == "cycle_timeout", run
        assert run["planned"] == 11 and 1 <= run["checked"] <= 5 and not run["problematic"]
        checked = s.sql("SELECT topup_id FROM shop.run_items WHERE run_id='" + rid +
                        "' AND result='checked' ORDER BY position").splitlines()
        assert len(checked) == run["checked"]
        seen.extend(checked)
        assert seen[:11] == [p["topup_id"] for p in queue[:len(seen)]], "нарушена очередь todo"
        print(f"Цикл {cycle} {rid}, проверено {len(checked)}, восстановлено {run['recovered']}")
        if run["recovered"]:
            assert cycle >= 3 and run["recovered"] == 1
            assert run["recoveries"][0]["payment_id"] == lost["payment_id"]
            s.balance(12100, 121)
            print("OK восстановлен последний платёж", lost["payment_id"])
            return
        s.balance(12000, 120)
    raise AssertionError("Пропущенный платёж не восстановлен")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Отключите оптимизацию Python")
    with tempfile.TemporaryDirectory(prefix="payments-queue-") as directory:
        stand = Stand(Path(directory))
        stand.env.update(SHOP_RECONCILE_BATCH_SIZE="1", SHOP_RECONCILE_PARALLELISM="1",
                         SHOP_RECONCILE_CYCLE_TIMEOUT="500ms")
        try:
            stand.run("make", "up")
            stand.ports()
            verify_sender(stand)
            verify_progress(stand)
        finally:
            stand.compose("down", "-v", "--rmi", "local")
