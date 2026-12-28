"""Интеграция магазина и мока на отдельном томе. Python 3.9+."""
from datetime import datetime
import re

from case_support import CaseStand, run_cases
from payment_stand import new_id, wait_for

OPS = "/ops/reconciliations"


class Reconciliation(CaseStand):
    def prepare(self):
        self.run("make", "config")
        self.compose("build", "shop", "mock")

    def nth(self, number, timeout=15):
        history = wait_for(lambda: runs if len(runs := self.history()) >= number else None, timeout)
        return self.result(history[-number]["run_id"])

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
        self.evidence.setdefault("run_ids", []).append(rid)

        def read():
            run = self.request(OPS + "/" + rid, token=self.ops)
            assert run["planned"] == run["checked"] + run["problematic"] + run["unprocessed"]
            assert run["recovered"] == len(run["recoveries"]) <= run["checked"]
            if run["status"] != "running":
                assert run["finished_at"]
                for r in run["recoveries"]:
                    p = self.read(r)
                    assert p["status"] == "credited" and p["run_id"] == rid
                    assert p["source"] == "reconciliation"
                    assert all(p[k] == r[k] for k in ("payment_id", "amount_cents", "credited_at"))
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
    assert not lookup["absent"] and len(lookup["payments"]) == 2
    assert {(p["topup_id"], p["payment_id"], p["status"]) for p in lookup["payments"]} == {
        (p["topup_id"], p["payment_id"], "succeeded") for p in (first, second)}
    run = s.cycle()
    check(run, (1, 1, 0, 0, 1))
    recovered = run["recoveries"][0]
    assert recovered["topup_id"] == ids[1] and recovered["amount_cents"] == "5000"
    assert recovered["payment_id"] == second["payment_id"]
    assert run["trigger"] == "manual"
    view = s.balance(10000, 2)
    assert s.read(first)["source"] == "webhook"
    s.deliver(lost, 202)
    s.processed(lost, "duplicate")
    s.deliver(lost, 200)
    s.processed(s.deliver(lost, 202, copy=True), "duplicate")
    check(s.cycle(), (0, 0, 0, 0, 0))
    assert view == s.request("/api/me") and s.history()[-1] == run
    s.balance(10000, 2)
    s.evidence.update(recovered_payment_id=second["payment_id"], run_id=run["run_id"])
    return "Из двух платежей по $50 восстановлен только второй, после дублей и повтора $100"


def lost_response(s):
    absent(s)
    s.fresh()
    s.fault(create="disconnect")
    pending = s.topup(code=202)
    assert pending["payment_id"] is None
    s.fault()
    found = s.request("/payments/lookup", {"topup_ids": [pending["topup_id"]]}, token=s.service)
    payment, = found["payments"]
    assert payment["topup_id"] == pending["topup_id"]
    s.state(payment, delivery="drop")
    assert s.read(pending)["payment_id"] is None
    s.evidence["lost_payment_id"] = payment["payment_id"]
    s.balance(0, 0)
    s.compose("restart", "shop")
    s.start_shop()
    assert not s.history() and s.read(pending)["payment_id"] is None
    run = s.cycle()
    check(run, (1, 1, 0, 0, 1))
    assert run["trigger"] == "manual" and s.read(pending)["payment_id"] == payment["payment_id"]
    assert s.sql("SELECT count(*) FROM mock.mock_payments") == "1"
    assert s.sql("SELECT count(*) FROM shop.inbox") == "0"
    assert len(s.balance(10000, 1)["topups"]) == 1
    return "При потере ответа и вебхука после рестарта без внешнего ID ручная сверка восстановила $100"


def absent(s):
    s.fresh()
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
    s.balance(0, 0)
    s.state(p, delivery="drop")
    check(s.cycle(), (1, 1, 0, 0, 1))
    check(s.cycle(), (0, 0, 0, 0, 0))
    s.balance(10000, 1)
    print("OK явный absent и подтверждение после двух циклов")


def race(s):
    results = s.evidence["races"] = []
    for _ in range(4):
        s.fresh()
        p = s.topup()
        event = s.state(p, delivery="hold")
        # Оба обработчика дошли до блокировки одного кошелька до первой фиксации.
        with s.locked_wallet():
            rid = s.start()["run_id"]
            s.deliver(event, 202)
            s.waiting(2)
        run = s.result(rid)
        topup = s.read(p)
        recovered = topup["source"] == "reconciliation"
        check(run, (1, 1, 0, 0, int(recovered)))
        assert topup["run_id"] == (rid if recovered else None)
        s.processed(event, "duplicate" if recovered else "credited")
        before = s.balance(10000, 1)
        s.deliver(event, 200)
        s.processed(s.deliver(event, 202, copy=True), "duplicate")
        check(s.cycle(), (0, 0, 0, 0, 0))
        assert before == s.balance(10000, 1) and s.history()[-1] == run
        results.append(dict(payment_id=p["payment_id"], run_id=rid, source=topup["source"],
                            waiting_transactions=2))
    return "4 гонки с двумя ожидающими транзакциями, после обоих повторов по одному зачислению $100"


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
    n = 5 if last else 2
    assert s.sql("SELECT balance, (SELECT count(*) FROM shop.ledger) FROM shop.wallets") == f"{1000*n}|{n}"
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
        s.balance(2000, 2)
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
    plan = s.sql("SELECT topup_id,result FROM shop.run_items WHERE run_id='" +
                 first["run_id"] + "' ORDER BY position").splitlines()
    problems = 2 if case == "exhausted" else 0
    states = ["checked"]*n + ["problem"]*problems + ["todo"]*(5-n-problems)
    assert plan == [p["topup_id"] + "|" + result for p, result in zip(items, states)]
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
    s.evidence[case] = dict(run_id=first["run_id"], recovered=n, interrupted=first["interrupted"],
                            following_recovered=following["recovered"])
    print(f"OK AC18 {case}, recovered={n}, interrupted={first['interrupted']}, итог 5000 центов")


def partial_runs(s):
    for scenario in ("exhausted", "first", "last"):
        ac18(s, scenario)
    s.fresh(2, 1)
    for _ in range(5):
        s.state(s.topup("10"), delivery="drop")
    # Пауза оставляет открытым стартовый цикл во время ручного запроса.
    s.fault(lookup="limited", after=10)
    s.start_shop(auto=True)
    wait_for(lambda: s.sql("SELECT retry_after_at>now() FROM shop.runs") == "t")
    active, = s.history()
    assert active["status"] == "running"
    joined = s.start()
    assert joined["joined"] and joined["run_id"] == active["run_id"]
    s.fault()
    run = s.result(joined["run_id"])
    check(run, (5, 5, 0, 0, 5))
    assert run["trigger"] == "startup" and s.history() == [run]
    s.balance(5000, 5)
    s.evidence["joined_run_id"] = joined["run_id"]
    return "Три сбоя дали 2+3, 2+3 и 5+0 восстановлений, совмещённый запуск один. Везде $50"


def restart(s):

    s.fresh()
    p = s.topup()
    s.fault(retry=False)
    s.compose("stop", "shop")
    event = s.state(p)
    wait_for(lambda: s.sql("SELECT delivery_state='dropped' AND tries=1 FROM mock.mock_events "
                           f"WHERE event_id='{event}'") == "t")
    s.start_shop(auto=True)
    first = s.nth(1)
    check(first, (1, 1, 0, 0, 1))
    assert first["trigger"] == "startup"
    before = s.balance(10000, 1)
    s.compose("stop", "shop")
    s.start_shop(auto=True)
    second = s.nth(2)
    check(second, (0, 0, 0, 0, 0))
    assert second["trigger"] == "startup" and s.history() == [second, first]
    assert before == s.balance(10000, 1)
    assert s.sql("SELECT count(*) FROM shop.inbox") == "0"
    assert s.sql("SELECT sum(tries) FROM mock.mock_events") == "1"
    s.evidence.update(event_id=event, delivery_attempts=1)
    return "Одна неудачная доставка, первый старт восстановил $100, второй не добавил движений"


def late(s):
    s.fresh()
    s.start_shop(auto=True, interval="8s")
    check(s.nth(1), (0, 0, 0, 0, 0))
    p = s.topup()
    event = s.state(p, delivery="hold")
    s.balance(0, 0)
    timer = s.nth(2)
    check(timer, (1, 1, 0, 0, 1))
    assert timer["trigger"] == "timer"
    before = s.balance(10000, 1)
    s.deliver(event, 202)
    s.processed(event, "duplicate")
    assert s.sql("""SELECT signed_at>occurred_at AND body_sha256=sha256(body)
                    FROM shop.inbox JOIN mock.mock_events USING(event_id)""") == "t"
    s.deliver(event, 200)
    copy = s.deliver(event, 202, copy=True)
    assert copy != event
    s.processed(copy, "duplicate")
    s.sql("""SET ROLE shop_app;
        DO $$ BEGIN
          BEGIN UPDATE shop.ledger SET delta=1; RAISE EXCEPTION 'UPDATE allowed';
          EXCEPTION WHEN insufficient_privilege THEN NULL; END;
          BEGIN DELETE FROM shop.ledger; RAISE EXCEPTION 'DELETE allowed';
          EXCEPTION WHEN insufficient_privilege THEN NULL; END;
        END $$""")
    assert before == s.balance(10000, 1) and timer in s.history()
    movement = before["movements"][0]
    fields = ("movement_id", "amount_cents", "source", "occurred_at", "payment_id", "run_id")
    s.evidence.update(event_id=event, copy_event_id=copy, denied_ledger_changes=["UPDATE", "DELETE"], movement={k: movement[k] for k in fields})
    return "Таймер восстановил $100. Поздняя доставка и два дубля сохранили движение, UPDATE и DELETE запрещены"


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

    for i in (1, 2):
        check(s.nth(i), (1, 1, 0, 0, 0))
        assert s.request("/api/topups/" + p["topup_id"])["status"] == "pending"
        s.balance(0, 0)
    s.state(p, delivery="drop")
    check(s.nth(3), (1, 1, 0, 0, 1))
    check(s.nth(4), (0, 0, 0, 0, 0))
    s.balance(10000, 1)
    return "Платёж двухдневной давности остался pending два цикла, зачислен на третьем, на четвёртом $100"


def limits(s):
    retry_after(s)
    s.fresh()
    p = s.topup("25")
    s.state(p, delivery="hold")
    age_payment(s, p)
    for _ in range(50):
        s.topup("1")
    s.fault(lookup="timeout")
    s.start_shop(auto=True, interval="15s")
    run = s.nth(1)
    problems = run["problematic"]
    assert problems in (25, 50)
    check(run, (51, 0, problems, 51-problems, 0), "error")
    assert run["reason"] == "lookup_attempts_exhausted" and run["trigger"] == "startup"
    view = s.read(p)
    assert view["status"] == "pending" and view["long_pending"] and view["age_seconds"] >= 2*86400
    s.evidence.update(long_pending=True, age_seconds=view["age_seconds"], reason=run["reason"])
    logs = s.compose("logs", "--no-color", "shop")
    lines = [line for line in logs.splitlines() if "reconcile attempt" in line
             and run["run_id"] in line]
    assert 5 <= len(lines) <= 6 and all("reason=request_timeout" in line for line in lines), lines
    attempts_log = [dict(re.findall(r"(\w+)=([^ ]+)", line)) for line in lines]
    assert max(int(a["max_in_flight"]) for a in attempts_log) == 2
    for a in attempts_log:
        end = datetime.fromisoformat(a["finished_at"].replace("Z", "+00:00"))
        start = datetime.fromisoformat(a["started_at"].replace("Z", "+00:00"))
        assert 0.99 <= (end-start).total_seconds() <= 1.2
    fields = ("position", "attempt", "started_at", "finished_at", "http_status", "reason",
              "retry_in", "retry_after_at", "max_in_flight")
    s.evidence["attempts"] = [{k: a[k] for k in fields} for a in attempts_log]
    for position in (1, 26):
        attempts = [a for a in attempts_log if int(a["position"]) == position]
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
    timer = s.nth(2, 25)
    check(timer, (51, 51, 0, 0, 1))
    assert timer["trigger"] == "timer" and s.read(p)["run_id"] == timer["run_id"]
    assert not s.read(p)["long_pending"]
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
    return f"Из 51 платежа один долго ожидающий. {len(lines)} таймаутов, до двух запросов, затем +$25. Retry-After соблюдён"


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
    run_cases(Reconciliation, {
        "AC03": basic, "AC04": late, "AC05": restart, "AC07": race,
        "AC10": limits, "AC14": lost_response, "AC17": delayed, "AC18": partial_runs,
    })
