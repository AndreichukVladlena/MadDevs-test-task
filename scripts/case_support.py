"""Общие проверки двух сквозных сценариев и безопасная запись результатов."""
from contextlib import contextmanager, nullcontext
import json
import os
from pathlib import Path
import subprocess
import tempfile
import traceback

from payment_stand import Stand, wait_for


class CaseStand(Stand):
    def topup(self, *args, **kwargs):
        p = super().topup(*args, **kwargs)
        if "topup_id" in p:
            self.evidence.setdefault("payments", {})[p["topup_id"]] = p["payment_id"]
        return p

    def state(self, p, *args, **kwargs):
        self.evidence["payments"][p["topup_id"]] = p["payment_id"]
        return super().state(p, *args, **kwargs)

    def read(self, p):
        return self.request("/api/topups/" + p["topup_id"])

    def balance(self, cents, count):
        super().balance(cents, count)
        view = self.request("/api/me")
        assert len(view["orders"]) == 2 and all(o["status"] == "unpaid" for o in view["orders"])
        credits = {p["topup_id"]: p for p in view["topups"] if p["status"] == "credited"}
        assert len(credits) == len(view["movements"]) == count
        for m in view["movements"]:
            p = credits.pop(m["topup_id"])
            assert p["payment_id"] and p["credited_at"] == m["occurred_at"]
            assert all(p[k] == m[k] for k in ("amount_cents", "payment_id", "source", "run_id"))
            assert m["source"] == ("reconciliation" if m["run_id"] else "webhook")
        self.evidence.update(balance_cents=cents, movements=count)
        return view

    @contextmanager
    def locked_wallet(self):
        # Барьер в отдельной сессии только на одноразовом томе.
        cmd = ["docker", "compose", "exec", "-T", "db", "psql", "-XqAt",
               "-U", "postgres", "-d", "payments", "-v", "ON_ERROR_STOP=1"]
        with subprocess.Popen(cmd, cwd=self.path, env=self.env, text=True,
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
            proc.stdin.write("SET statement_timeout='5s'; SET idle_in_transaction_session_timeout='10s';"
                             "BEGIN; SELECT balance FROM shop.wallets FOR UPDATE;\n")
            proc.stdin.flush()
            try:
                assert proc.stdout.readline().strip() == "0"
                yield
            finally:
                proc.communicate("ROLLBACK;\n", timeout=12)
                assert proc.returncode == 0

    def waiting(self, count):
        wait_for(lambda: self.sql("""SELECT count(*) FROM pg_stat_activity
            WHERE usename='shop_app' AND state='active' AND wait_event_type='Lock'
            AND query ILIKE '%shop.wallets%FOR UPDATE%'""") == str(count), 3)


def run_cases(stand_type, cases):
    if not __debug__:
        raise SystemExit("Для тестов отключите режим оптимизации Python")
    target = os.environ.get("AC_EVIDENCE_FILE")
    if target is not None and not Path(target).is_absolute():
        raise SystemExit("AC_EVIDENCE_FILE должен быть абсолютным путём к новому файлу")
    records = [dict(id=key, passed=False, actual="Не выполнялось", evidence={}) for key in cases]
    with open(target, "x", encoding="utf-8") if target else nullcontext() as output:
        current = records[0]
        try:
            with tempfile.TemporaryDirectory(prefix="payments-cases-") as directory:
                stand = stand_type(Path(directory))
                try:
                    stand.prepare()
                    for current in records:
                        stand.evidence = current["evidence"]
                        actual = cases[current["id"]](stand)
                        assert isinstance(actual, str) and actual
                        current.update(passed=True, actual=actual)
                        print("OK", current["id"], actual, flush=True)
                finally:
                    stand.compose("down", "-v", "--rmi", "local")
        except Exception as error:
            # Тексты исключений могут включать тела ответов, заголовки или команды.
            frames = [f for f in traceback.extract_tb(error.__traceback__)
                      if Path(f.filename).parent == Path(__file__).parent]
            where = " → ".join(f"{f.name}:{f.lineno}" for f in frames)
            message = f"{type(error).__name__} ({where})"
            current.update(passed=False, actual=message)
            raise SystemExit(f"{current['id']} {message}") from None
        finally:
            if output:
                json.dump(dict(version=1, cases=records), output, ensure_ascii=False, indent=2)
                output.write("\n")
