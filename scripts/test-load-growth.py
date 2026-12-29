#!/usr/bin/env python3
"""Рост истории одного кошелька. Python 3.9+, Docker Compose, отдельный JSON вне Git."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import http.client
import json
import os
from pathlib import Path
import runpy
import secrets
import subprocess
import sys
import tempfile
import time

from load_analysis import analyze, distribution, parse_stage10, peak_clients, utc_now, utc_ns
from load_stand import LoadStand, OPS, QueueSamples, SETTINGS, WAIT_SECONDS, runtime_diagnostics
from load_verify import verify_account, verify_events, verify_runs
from payment_stand import new_id, wait_for


ROOT = Path(__file__).resolve().parents[1]
# Сохраняем тот же протокол подтверждения, drop/hold и дублей, что и в AC09.
client = runpy.run_path(str(ROOT / "scripts/test-load.py"))["client"]
POINTS = (1000, 5000, 10000)
BLOCK = 1000
WARM, READS = 3, 30
PERIOD = 0.2


class GrowthStand(LoadStand):
    """Повтор создания с тем же ключом после временной ошибки или незавершённого ответа."""

    def topup(self, amount, key):
        body = json.dumps(dict(amount=amount, currency="USD")).encode()
        headers = {"Content-Type": "application/json", "X-Demo-Token": self.buyer,
                   "Idempotency-Key": key}
        for attempt in range(3):
            if attempt:
                time.sleep(0.5 * attempt)
            conn = http.client.HTTPConnection(self.addr["shop"], timeout=6)
            try:
                conn.request("POST", "/api/topups", body, headers)
                response = conn.getresponse()
                data = json.loads(response.read())
                status = response.status
                assert response.getheader("Cache-Control") == "no-store"
                if status == 201 or (attempt and status == 200):
                    assert response.getheader("Location") == "/api/topups/" + data["topup_id"]
                    assert data["payment_id"]
                    return data
                assert status == 202 or (status == 503 and data["error"]["code"] == "temporarily_unavailable")
            except TimeoutError:
                status = "timeout"
            finally:
                conn.close()
            self.creation_failures.append(dict(key=key, at=utc_now(), attempt=attempt+1, status=status))
        raise RuntimeError("topup_attempts_exhausted")


def check_isolation(stand):
    project = stand.env["COMPOSE_PROJECT_NAME"]
    cfg = json.loads(stand.compose("config", "--format", "json"))
    assert cfg["name"] == project and project.startswith("s15c_")
    assert set(cfg["services"]) == {"shop", "mock", "db", "migrate"}
    assert cfg["volumes"] == {"pgdata": {"name": project + "_pgdata"}}
    db = cfg["services"]["db"]["volumes"]
    assert len(db) == 1 and db[0]["type"] == "volume" and db[0]["source"] == "pgdata"
    network = cfg["networks"]["default"]
    assert set(cfg["networks"]) == {"default"} and not network.get("external")
    assert network["name"] == project + "_default"
    for name, service in cfg["services"].items():
        ports = service.get("ports", [])
        if name in ("shop", "mock"):
            assert len(ports) == 1 and ports[0]["host_ip"] == "127.0.0.1"
            assert str(ports[0].get("published", "0")) == "0" and ports[0]["target"] == 8080
            assert stand.env[name.upper() + "_PORT"] == "0"
        else:
            assert not ports
    check_absent(stand)


def check_absent(stand):
    name = stand.env["COMPOSE_PROJECT_NAME"]
    assert not stand.run("docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=" + name)
    for kind in ("network", "volume"):
        assert not stand.run("docker", kind, "ls", "-q", "--filter", "name=" + name)


def phase(stand, pool, first, kind, count, width):
    payments = [dict(number=n, idempotency_key=new_id(), skip_webhook=n % 10 == 0,
                     delivery_attempts=[], errors=[]) for n in range(first, first + count)]
    timings = []
    for pos in range(0, count, width):
        # Ограничиваем частоту групп, без попыток наверстать задержку.
        start = time.monotonic()
        timings.extend(pool.map(lambda p: client(stand, p), payments[pos:pos+width]))
        if pos + width < count:
            time.sleep(max(0, start + PERIOD - time.monotonic()))
    return dict(name=kind, started_at=min(t[2] for t in timings),
                finished_at=max(t[3] for t in timings), payments=payments,
                peak_clients=peak_clients(t[:2] for t in timings),
                command_seconds=max(t[1] for t in timings) - min(t[0] for t in timings))


def reconcile(stand, expected):
    start = time.monotonic()
    trigger = stand.request(OPS, {}, 202, stand.ops)
    assert not trigger["joined"]

    def finished():
        run = stand.request(OPS + "/" + trigger["run_id"], token=stand.ops)
        return run if run["status"] != "running" else None

    run = wait_for(finished, WAIT_SECONDS)
    run["observed_ms"] = (time.monotonic() - start) * 1000
    run["duration_ms"] = (utc_ns(run["finished_at"]) - utc_ns(run["started_at"])) / 1e6
    assert (run["trigger"], run["status"], run["planned"], run["checked"], run["recovered"],
            run["unprocessed"], run["problematic"], run["interrupted"]) == (
                "manual", "success", len(expected), len(expected), len(expected), 0, 0, False)
    assert {r["topup_id"] for r in run["recoveries"]} == expected
    return run


def window(stand, block, errors):
    first = block["end"] - BLOCK + 1
    phases = block["phases"] = []
    # Опоздание снимка фиксируем отдельно от ошибки чтения или платежа.
    diagnostics = block["sampling_diagnostics"] = []
    with QueueSamples(stand, diagnostics) as sampler:
        block["samples"] = sampler.samples
        sampler.read("start")
        with ThreadPoolExecutor(max_workers=5) as pool:
            for n in range(first, first + BLOCK, 200):
                phases.append(phase(stand, pool, n, "low", 10, 1))
                phases.append(phase(stand, pool, n + 10, "burst", 190, 10))
                errors.extend(e for p in phases[-2:] for t in p["payments"] for e in t["errors"])
                assert not errors, "traffic"
        start = time.monotonic()
        skipped = {t["topup_id"] for p in phases for t in p["payments"] if t["skip_webhook"]}

        def drained():
            sample = sampler.read("drain")
            return sample if sample and not sample["events"]["count"] else None

        before = wait_for(drained, WAIT_SECONDS)
        block["drain_ms"] = (time.monotonic() - start) * 1000
        assert {t["topup_id"] for t in before["payments"]["pending"]} == skipped
        assert len(skipped) == BLOCK // 10
        block["recovery"] = reconcile(stand, skipped)
        block["until_recovered_ms"] = (time.monotonic() - start) * 1000
        block["repeat"] = reconcile(stand, set())
        final = sampler.read("end")
        assert final and not final["running_runs"]
        assert final["events"]["count"] == final["payments"]["count"] == 0
    errors.extend(d for d in diagnostics if d["reason"] != "missed_queue_sampling_interval")
    assert not errors, "sampling"
    for key in ("events", "payments"):
        block[key] = dict(peak=max(s[key]["count"] for s in sampler.samples),
                          oldest_s=max(s[key]["oldest_age_seconds"] or 0 for s in sampler.samples),
                          remaining=final[key]["count"])


def read_me(stand, count):
    conn = http.client.HTTPConnection(stand.addr["shop"], timeout=6)
    try:
        start = time.monotonic_ns()
        conn.request("GET", "/api/me", headers={"X-Demo-Token": stand.buyer, "Accept-Encoding": "identity"})
        response = conn.getresponse()
        body = response.read()
        elapsed = time.monotonic_ns() - start
        assert response.status == 200 and not response.getheader("Content-Encoding")
        view = json.loads(body)
        assert len(view["topups"]) == len(view["movements"]) == count
        assert int(view["balance_cents"]) == count * 100
        return dict(ns=elapsed, size=len(body)), view
    finally:
        conn.close()


def checkpoint(stand, report, count):
    point = dict(count=count, started_at=utc_now(), warm=[], reads=[])
    report["points"].append(point)
    for i in range(WARM + READS):
        sample, view = read_me(stand, count)
        point["warm" if i < WARM else "reads"].append(sample)
    point["latency"] = distribution(s["ns"] for s in point["reads"])
    point["finished_at"] = utc_now()
    payments = [t for block in report["blocks"] for p in block["phases"] for t in p["payments"]]
    db = stand.state_snapshot()
    errors = report["errors"]
    point["account"] = verify_account(errors, db, view, payments, count, str(count))
    verify_events(errors, db, payments)
    runs = stand.runs()
    verify_runs(errors, runs, db)
    assert len(runs) == 2 * (count // BLOCK)
    recovered = {t["topup_id"] for t in payments if t["skip_webhook"]}
    assert {m["topup_id"] for m in db["movements"] if m["source"] == "reconciliation"} == recovered
    assert not errors, "checkpoint"
    return db


def telemetry(stand, report, db):
    logs = stand.compose("logs", "--no-color", "shop")
    records, invalid = parse_stage10(logs)
    report["runtime_errors"] = runtime_diagnostics(logs)
    report["lookup_attempts"] = sum("reconcile attempt" in line and "operation=lookup" in line
                                    for line in logs.splitlines())
    assert not invalid and records and not report["runtime_errors"]
    report["stage10"] = records
    phases = [p for b in report["blocks"] for p in b["phases"]]
    analyze(phases, records, db, report["errors"])
    confirmed = {r["topup_id"]: utc_ns(r["updated_at"]) for r in db["mock_payments"]}
    waits = [utc_ns(m["posted_at"]) - confirmed[m["topup_id"]] for m in db["movements"]
             if m["source"] == "reconciliation"]
    assert min(waits) >= 0
    report["missed_to_post"] = distribution(waits)
    assert all(p["webhook_availability"]["n"] == len(p["payments"]) * 9 // 10 for p in phases)
    assert not report["errors"], "telemetry"


def experiment(stand, report):
    stand.compose("up", "--build", "-d", "--wait", "--wait-timeout", "120")
    stand.ports()
    assert all(int(a.split(":")[1]) not in (0, 8080, 8081) for a in stand.addr.values())
    report.update(ports=stand.addr, environment=stand.versions_and_resources())
    stand.fault(retry=False)
    stand.balance(0, 0)
    ids = [stand.compose("ps", "-q", name) for name in ("db", "shop", "mock")]
    assert all(ids)
    for end in range(BLOCK, POINTS[-1] + 1, BLOCK):
        block = dict(end=end, started_at=utc_now())
        report["blocks"].append(block)
        window(stand, block, report["errors"])
        block["finished_at"] = utc_now()
        block["stats"] = stand.run("docker", "stats", "--no-stream", "--format",
                                   "{{.Name}} {{.CPUPerc}} {{.MemUsage}}", *ids).splitlines()
        if end in POINTS:
            db = checkpoint(stand, report, end)
            if end == POINTS[-1]:
                report["database"] = db
                telemetry(stand, report, db)
            del db
        print(utc_now(), end, block["events"], block["payments"],
              round(block["recovery"]["duration_ms"], 2), block["stats"], flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if not __debug__ or args.output.resolve().is_relative_to(ROOT):
        parser.error("Нужен Python без оптимизации и новый файл вне рабочей копии")
    report = dict(started_at=utc_now(), blocks=[], points=[], errors=[], passed=False,
                  base=subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip(),
                  project="s15c_" + secrets.token_hex(8))
    with open(args.output, "x", opener=lambda path, flags: os.open(path, flags, 0o600)) as stream:
        try:
            with tempfile.TemporaryDirectory(prefix="s15c_") as folder:
                stand = GrowthStand(Path(folder))
                stand.creation_failures = report["creation_failures"] = []
                stand.env.update(SETTINGS, COMPOSE_PROJECT_NAME=report["project"])
                check_isolation(stand)
                print(report["project"], "isolated", flush=True)
                try:
                    experiment(stand, report)
                finally:
                    stand.compose("down", "-v", "--rmi", "local")
                    check_absent(stand)
                    report["cleaned"] = True
            report["passed"] = not report["errors"]
        except BaseException as exc:
            report["errors"].append(dict(channel="experiment", reason=type(exc).__name__))
            raise
        finally:
            report["finished_at"] = utc_now()
            json.dump(report, stream, allow_nan=False, ensure_ascii=False)
            stream.write("\n")
    return int(not report["passed"])


if __name__ == "__main__":
    sys.exit(main())
