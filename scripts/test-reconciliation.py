"""Интеграция магазина и мока на отдельном томе. Python 3.9+."""
import concurrent.futures
from datetime import datetime
from pathlib import Path
import re
import tempfile
import time

from payment_stand import Stand, new_id, wait_for

OPS = "/ops/reconciliations"


class Reconciliation(Stand):
    def fresh(self, batch=25, parallelism=2, budget="20s"):
        # Имя проекта и секреты созданы Stand в отдельном временном каталоге.
        self.compose("down", "-v")
        self.env.update(SHOP_RECONCILE_AUTO="false", SHOP_RECONCILE_BATCH_SIZE=str(batch),
                        SHOP_RECONCILE_PARALLELISM=str(parallelism),
                        SHOP_RECONCILE_INTERVAL="30s", SHOP_RECONCILE_CYCLE_TIMEOUT=budget)
        self.compose("up", "-d", "--wait", "--wait-timeout", "90")
        self.ports()
        assert self.history() == []
        self.balance(0, 0)

    def start_shop(self, auto=False, interval="30s"):
        self.env.update(SHOP_RECONCILE_AUTO=str(auto).lower(), SHOP_RECONCILE_INTERVAL=interval)
        self.compose("up", "-d", "--no-deps", "--wait", "shop")
        self.ports()

    def history(self):
        return self.request(OPS, token=self.ops)["runs"]

    def start(self):
        return self.request(OPS, {}, 202, self.ops)

    def result(self, rid):
        def read():
            run = self.request(OPS + "/" + rid, token=self.ops)
            assert run["planned"] == run["checked"] + run["problematic"] + run["unprocessed"]
            assert run["recovered"] == len(run["recoveries"]) <= run["checked"]
            if run["status"] != "running":
                assert run["finished_at"]
                return run
        return wait_for(read, 25)

    def cycle(self):
        trigger = self.start()
        assert not trigger["joined"], trigger
        return self.result(trigger["run_id"])


def check(run, counts, status="success", interrupted=False):
    fields = ("planned", "checked", "problematic", "unprocessed", "recovered")
    assert tuple(run[k] for k in fields) == counts, run
    assert (run["status"], run["interrupted"]) == (status, interrupted), run
    assert bool(run["reason"]) == (interrupted or status != "success"), run


def basic(s):
    s.fresh()
    for token in ("", s.buyer, s.controller, s.service):
        s.request(OPS, code=401, token=token)
        s.request(OPS, {}, 401, token)
    s.request("/api/me", code=401, token=s.ops)
    s.request(OPS + "/" + new_id(), code=404, token=s.ops)
    assert not s.history()
    first, second = s.topup("50"), s.topup("50")
    s.processed(s.state(first), "credited")
    lost = s.state(second, delivery="hold")
    s.balance(5000, 1)
    ids = [p["topup_id"] for p in (first, second)]
    lookup = s.request("/payments/lookup", {"topup_ids": ids}, token=s.service)
    assert {p["topup_id"] for p in lookup["payments"]} == set(ids)
    run = s.cycle()
    check(run, (1, 1, 0, 0, 1))
    recovered = run["recoveries"][0]
    assert recovered["topup_id"] == ids[1] and recovered["amount_cents"] == "5000"
    assert recovered["payment_id"] == second["payment_id"]
    assert run["trigger"] == "manual"
    view = s.request("/api/me")
    s.deliver(lost, 202)
    s.processed(lost, "duplicate")
    s.deliver(lost, 200)
    s.processed(s.deliver(lost, 202, copy=True), "duplicate")
    check(s.cycle(), (0, 0, 0, 0, 0))
    assert view == s.request("/api/me") and s.history()[-1] == run
    s.balance(10000, 2)
    print("OK доступ, потерянный вебхук, поздние дубли и неизменность истории")

    s.fault(create="disconnect")
    pending = s.topup(code=202)
    assert pending["payment_id"] is None
    s.fault()
    found = s.request("/payments/lookup", {"topup_ids": [pending["topup_id"]]}, token=s.service)
    s.state(found["payments"][0], delivery="drop")
    s.compose("restart", "shop")
    s.start_shop()
    check(s.cycle(), (1, 1, 0, 0, 1))
    s.balance(20000, 3)

    s.compose("stop", "mock")
    p = s.topup(code=202)
    s.compose("up", "-d", "--no-deps", "--wait", "mock")
    s.ports()
    check(s.cycle(), (1, 1, 0, 0, 0))
    p = s.request("/api/topups/" + p["topup_id"])
    assert p["payment_id"]
    s.state(p, "authorized", "drop")
    for _ in range(2):
        check(s.cycle(), (1, 1, 0, 0, 0))
    s.balance(20000, 3)
    s.state(p, delivery="drop")
    check(s.cycle(), (1, 1, 0, 0, 1))
    check(s.cycle(), (0, 0, 0, 0, 0))
    s.balance(30000, 4)
    print("OK потеря ответа и вебхука, явный absent и подтверждение после двух циклов")

    for _ in range(4):
        p = s.topup()
        event = s.state(p, delivery="hold")
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            hook = pool.submit(s.deliver, event, 202)
            run = s.cycle()
            hook.result()
        wait_for(lambda: s.sql(f"SELECT processed_at IS NOT NULL FROM shop.inbox WHERE event_id='{event}'") == "t")
        topup = s.request("/api/topups/" + p["topup_id"])
        assert topup["status"] == "credited" and run["status"] == "success"
        assert run["recovered"] == int(topup["source"] == "reconciliation")
        assert topup["run_id"] == (run["run_id"] if run["recovered"] else None)
    s.balance(70000, 8)
    print("OK четыре гонки с вебхуком, каждому платежу соответствует одно движение")


def crash(s, last):
    # Остановка в точном месте только на временной БД. Блокируем запись
    # следующего результата либо закрытие запуска после последней фиксации.
    table, condition = ("runs", "NEW.status='success'") if last else ("run_items", "NEW.position=3")
    s.sql(f"""
        CREATE FUNCTION public.test_pause() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN PERFORM pg_sleep(60); RETURN NEW; END $$;
        CREATE TRIGGER test_pause BEFORE UPDATE ON shop.{table}
        FOR EACH ROW WHEN ({condition}) EXECUTE FUNCTION public.test_pause();
    """)
    rid = s.start()["run_id"]
    pid = wait_for(lambda: s.sql("SELECT pid FROM pg_stat_activity WHERE usename='shop_app' "
                                 "AND wait_event='PgSleep'"), 3)
    assert pid.isdecimal()
    s.compose("kill", "shop")
    s.sql(f"SELECT pg_terminate_backend({pid}) FROM pg_stat_activity WHERE pid={pid} "
          "AND usename='shop_app' AND wait_event='PgSleep'")
    s.sql(f"DROP TRIGGER test_pause ON shop.{table}; DROP FUNCTION public.test_pause()")
    s.start_shop()
    return s.result(rid)


def ac18(s, case):
    s.fresh(2, 1)
    items = [s.topup("10") for _ in range(5)]
    for p in items:
        s.state(p, delivery="drop")
    if case == "exhausted":
        s.fault(lookup="unavailable", batches=1)
        first = s.cycle()
        s.fault()
        check(first, (5, 2, 2, 1, 2), "partial")
        s.compose("stop", "shop")
        s.start_shop()
    elif case == "last":
        first = crash(s, True)
        check(first, (5, 5, 0, 0, 5), interrupted=True)
    else:
        first = crash(s, False)
        check(first, (5, 2, 0, 3, 2), "partial", True)
    n = first["recovered"]
    s.balance(n*1000, n)
    assert [r["topup_id"] for r in first["recoveries"]] == [p["topup_id"] for p in items[:n]]
    following = s.cycle()
    check(following, (5-n, 5-n, 0, 0, 5-n))
    if n == 2:
        order = s.sql("SELECT topup_id FROM shop.run_items WHERE run_id='" +
                      following["run_id"] + "' ORDER BY position").splitlines()
        expected = [4, 2, 3] if case == "exhausted" else [2, 3, 4]
        assert order == [items[i]["topup_id"] for i in expected], order
    check(s.cycle(), (0, 0, 0, 0, 0))
    s.balance(5000, 5)
    assert s.history()[-1] == first
    print(f"OK AC18 {case}, recovered={n}, interrupted={first['interrupted']}, итог 5000 центов")


def automatic(s):
    s.fresh(2, 1)
    for _ in range(5):
        s.state(s.topup("10"), delivery="drop")
    # Пауза оставляет открытым стартовый цикл во время ручного запроса.
    s.fault(lookup="limited", after=10)
    s.start_shop(auto=True)
    wait_for(lambda: s.sql("SELECT retry_after_at>now() FROM shop.runs") == "t")
    joined = s.start()
    assert joined["joined"]
    s.fault()
    run = s.result(joined["run_id"])
    check(run, (5, 5, 0, 0, 5))
    assert run["trigger"] == "startup" and s.history() == [run]
    s.balance(5000, 5)
    print("OK общая регистрация автоматического и ручного запуска")

    s.fresh()
    p = s.topup()
    s.fault(retry=False)
    s.compose("stop", "shop")
    event = s.state(p)
    wait_for(lambda: s.sql("SELECT delivery_state='dropped' AND tries=1 FROM mock.mock_events "
                           f"WHERE event_id='{event}'") == "t")
    s.start_shop(auto=True, interval="8s")
    first = s.result(s.history()[-1]["run_id"])
    check(first, (1, 1, 0, 0, 1))
    s.balance(10000, 1)
    p = s.topup()
    delayed = s.state(p, delivery="hold")
    timer = wait_for(lambda: next((r for r in s.history() if r["trigger"] == "timer"
                                   and r["recovered"] == 1), None), 18)
    check(s.result(timer["run_id"]), (1, 1, 0, 0, 1))
    s.deliver(delayed, 202)
    s.processed(delayed, "duplicate")
    s.compose("stop", "shop")
    s.start_shop(auto=True)
    s.balance(20000, 2)
    assert s.request("/api/topups/" + p["topup_id"])["run_id"] == timer["run_id"]
    print("OK восстановление при старте и по таймеру, повторный рестарт")


def age_payment(s, payment):
    # Меняем только дату тестовой записи в одноразовой БД.
    s.sql("UPDATE shop.topups SET created_at=now()-interval '2 days' "
          f"WHERE id='{payment['topup_id']}'")
    view = s.request("/api/topups/" + payment["topup_id"])
    assert view["long_pending"] and view["age_seconds"] >= 2*86400


def delayed(s):
    s.fresh()
    p = s.topup()
    s.state(p, "authorized", "drop")
    age_payment(s, p)
    s.start_shop(auto=True, interval="5s")

    def nth(number):
        history = wait_for(lambda: runs if len(runs := s.history()) >= number else None, 15)
        return s.result(history[-number]["run_id"])

    for i in (1, 2):
        check(nth(i), (1, 1, 0, 0, 0))
        assert s.request("/api/topups/" + p["topup_id"])["status"] == "pending"
        s.balance(0, 0)
    s.state(p, delivery="drop")
    check(nth(3), (1, 1, 0, 0, 1))
    check(nth(4), (0, 0, 0, 0, 0))
    s.balance(10000, 1)
    print("OK AC17 платёж двухдневной давности, два цикла authorized, одно зачисление")


def limits(s):
    s.fresh()
    p = s.topup("25")
    s.state(p, delivery="hold")
    age_payment(s, p)
    for _ in range(50):
        s.topup("1")
    s.fault(lookup="timeout")
    s.start_shop(auto=True, interval="15s")
    run = s.result(s.history()[-1]["run_id"])
    assert run["status"] == "error" and run["checked"] == run["recovered"] == 0
    assert run["planned"] == 51 and run["problematic"] in (25, 50)
    logs = s.compose("logs", "--no-color", "shop")
    lines = [line for line in logs.splitlines() if "reconcile attempt" in line
             and run["run_id"] in line]
    assert 5 <= len(lines) <= 6 and all("reason=request_timeout" in line for line in lines), lines
    assert any("max_in_flight=2" in line for line in lines)
    for position in (1, 26):
        attempts = [dict(re.findall(r"(\w+)=([^ ]+)", line)) for line in lines
                    if f"position={position} " in line]
        assert [int(a["attempt"]) for a in attempts] in ([1, 2], [1, 2, 3]), attempts
        for previous, current, base in zip(attempts, attempts[1:], (200, 400)):
            pause = float(previous["retry_in"].removesuffix("ms"))
            assert base <= pause <= base * 1.1, previous
            start = datetime.fromisoformat(current["started_at"].replace("Z", "+00:00"))
            end = datetime.fromisoformat(previous["finished_at"].replace("Z", "+00:00"))
            assert (start - end).total_seconds() * 1000 >= pause - 1
    assert all("position=51 " not in line for line in lines)
    s.balance(0, 0)
    s.fault()
    timer = wait_for(lambda: next((r for r in s.history() if r["trigger"] == "timer"), None), 25)
    check(s.result(timer["run_id"]), (51, 51, 0, 0, 1))
    s.balance(2500, 1)
    print(f"OK AC10 {len(lines)} попыток, максимум 2 запроса, затем восстановлено 2500 центов")

    # Быстрые ответы тоже входят в лимит. Время slog округлено до мс.
    s.env["SHOP_RECONCILE_BATCH_SIZE"] = "2"
    s.start_shop()
    run = s.cycle()
    check(run, (50, 50, 0, 0, 0))
    times = sorted(datetime.fromisoformat(t.replace("Z", "+00:00"))
                   for line in s.compose("logs", "--no-color", "shop").splitlines()
                   if "reconcile attempt" in line and run["run_id"] in line
                   for t in re.findall(r"started_at=([^ ]+)", line))
    assert len(times) == 25
    assert all((b-a).total_seconds() >= 0.999 for a, b in zip(times, times[5:]))
    print("OK 25 партий, не более 5 запросов за скользящую секунду")


def retry_after(s):
    s.fresh(budget="1500ms")
    s.state(s.topup(), delivery="drop")
    s.fault(lookup="limited", after=12)
    first = s.cycle()
    check(first, (1, 0, 0, 1, 0), "error")
    assert first["reason"] == "retry_after"
    s.fault()
    s.compose("stop", "shop")
    s.start_shop()
    check(s.cycle(), (1, 0, 0, 1, 0), "error")
    s.balance(0, 0)
    wait_for(lambda: s.sql("SELECT max(retry_after_at)<=now() FROM shop.runs") == "t", 15)
    check(s.cycle(), (1, 1, 0, 0, 1))
    s.balance(10000, 1)
    print("OK Retry-After сохранён после перезапуска, ручной запуск соблюдает срок")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Для тестов отключите режим оптимизации Python")
    with tempfile.TemporaryDirectory(prefix="payments-reconciliation-") as directory:
        stand = Reconciliation(Path(directory))
        try:
            stand.run("make", "config")
            stand.compose("build", "shop", "mock")
            basic(stand)
            for scenario in ("exhausted", "first", "last"):
                ac18(stand, scenario)
            automatic(stand)
            delayed(stand)
            limits(stand)
            retry_after(stand)
        finally:
            stand.compose("down", "-v", "--rmi", "local")
