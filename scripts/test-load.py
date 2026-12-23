#!/usr/bin/env python3
"""AC09, Python 3.9+. Прогоны создают и удаляют собственные проекты Compose."""
import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import re
import subprocess
import sys
import time

from load_analysis import analyze, issue, parse_stage10, peak_clients, reconcile_intervals, tally, utc_now, utc_ns
from load_stand import OPS, SETTINGS, WAIT_SECONDS, QueueSamples, isolated_stand, runtime_diagnostics
from load_verify import check, verify_account, verify_events, verify_runs
from payment_stand import new_id


ROOT = Path(__file__).resolve().parents[1]
PHASES = (("initial", 1, 10, 1), ("burst", 11, 110, 20), ("final", 111, 120, 1))


def schedule():
    phases = []
    for name, first, last, clients in PHASES:
        payments = [dict(number=n, idempotency_key=new_id(), skip_webhook=n % 10 == 0,
                         delivery_attempts=[], errors=[])
                    for n in range(first, last + 1)]
        phases.append(dict(name=name, clients=clients, planned_payments=len(payments),
                           payments=payments, command_seconds=None, queue_wait_seconds=None))
    return phases


def exception_reason(exc):
    if isinstance(exc, (TimeoutError, subprocess.TimeoutExpired)):
        return "timeout"
    if isinstance(exc, AssertionError) and len(exc.args) == 1:
        details = exc.args[0]
        if isinstance(details, tuple) and len(details) == 4 and type(details[2]) is int:
            error = details[3]
            code = error.get("code") if isinstance(error, dict) else error
            if isinstance(code, str) and re.fullmatch(r"[a-z_]{1,60}", code):
                return code
            return f"http_{details[2]}"
    if isinstance(exc, OSError):
        return "io_error"
    return type(exc).__name__


def client(stand, payment):
    start = time.monotonic()
    payment["started_at"] = utc_now()
    n = payment["number"]
    errors = payment["errors"]
    channel = "shop_topup"
    try:
        topup = stand.topup("1", key=payment["idempotency_key"])
        payment.update(topup_id=topup["topup_id"], payment_id=topup["payment_id"])
        channel = "mock_confirmation"
        mode = "drop" if payment["skip_webhook"] else "hold"
        status = stand.request("/test/payments/" + payment["payment_id"] + "/status",
                               dict(status="succeeded", delivery=mode))
        payment["event_id"] = status["event_id"]
        observed = status["payment"]
        if (observed["status"] != "succeeded" or observed["payment_id"] != payment["payment_id"]
                or observed["topup_id"] != payment["topup_id"] or observed["amount_cents"] != "100"
                or observed["currency"] != "USD"):
            raise ValueError("unexpected mock confirmation")
        payment["completed_at"] = utc_now()
        if not payment["skip_webhook"]:
            event = payment["event_id"]
            for attempt in (1, 2):
                outcome = dict(attempt=attempt, http_status=None, error=None)
                payment["delivery_attempts"].append(outcome)
                try:
                    result = stand.request("/test/events/" + event + "/deliver",
                                           dict(new_event_id=False, retry=False))
                    outcome.update(http_status=result["http_status"], error=result["error"])
                    if result["event_id"] != event:
                        issue(errors, "mock_delivery", "different_event_id", number=n, attempt=attempt)
                except Exception as exc:
                    outcome["error"] = exception_reason(exc)
                if outcome["http_status"] is None and not outcome["error"]:
                    outcome["error"] = "missing_webhook_response"
                if outcome["error"] or outcome["http_status"] not in (202, 200):
                    issue(errors, "mock_delivery", outcome["error"] or "unexpected_http_status",
                          number=n, attempt=attempt, http_status=outcome["http_status"])
    except Exception as exc:
        issue(errors, channel, exception_reason(exc), number=n)
    finish = time.monotonic()
    payment["finished_at"] = utc_now()
    return start, finish, payment["started_at"], payment["finished_at"]


def wait_until(read, done, deadline, errors, label):
    last = None
    while time.monotonic() < deadline:
        last = read()
        if time.monotonic() <= deadline and last is not None and done(last):
            return last
        time.sleep(max(0, min(0.1, deadline - time.monotonic())))
    issue(errors, "wait", "deadline_exceeded", checkpoint=label, last_observation=last)
    return None


def drained(sample, allowed):
    pending_ids = {row["topup_id"] for row in sample["payments"]["pending"]}
    return sample["events"]["count"] == 0 and not sample["running_runs"] and pending_ids <= allowed


def run_phase(stand, phase, sampler, previous, automatic, errors):
    name = phase["name"]
    if automatic and name == "burst":
        phase["tick_alignment"] = stand.align_burst()
    sampler.read("phase_start", name)
    with ThreadPoolExecutor(max_workers=phase["clients"]) as pool:
        timings = list(pool.map(lambda p: client(stand, p), phase["payments"]))
    start = min(timings, key=lambda span: span[0])
    finish = max(timings, key=lambda span: span[1])
    phase.update(started_at=start[2], finished_at=finish[3], command_seconds=finish[1]-start[0])
    phase["peak_clients"] = peak_clients(span[:2] for span in timings)
    check(errors, phase["peak_clients"] == phase["clients"], "unexpected_client_concurrency",
          phase=name, expected=phase["clients"], observed=phase["peak_clients"])
    deadline = finish[1] + WAIT_SECONDS
    first = sampler.read("phase_end", name)
    allowed = {p["topup_id"] for p in previous + phase["payments"]
               if not automatic and p["skip_webhook"] and p.get("topup_id")}
    if first is None or not drained(first, allowed) or time.monotonic() > deadline:
        # Частые проверки завершения не входят в секундные наблюдения отставания.
        wait_until(stand.queues, lambda s: drained(s, allowed), deadline, errors, name)
    phase["queue_wait_seconds"] = time.monotonic() - finish[1]
    sampler.read("after_wait", name)
    return deadline


def checkpoint(stand, report, payments, count, label):
    data = verify_account(report["errors"], stand.state_snapshot(), stand.request("/api/me"),
                          payments, count, label)
    report["checkpoints"][label] = data
    return data


def manual_reconciliations(stand, report, payments, deadline):
    errors = report["errors"]
    before = checkpoint(stand, report, payments, 108, "webhooks_only")
    check(errors, before["sources"] == {"webhook": 108} and not stand.runs(), "expected_webhooks_only")
    prior = set(before["movement_ids"])
    for cycle, count in enumerate((12, 0), 1):
        label = f"manual_{cycle}"
        if time.monotonic() >= deadline:
            issue(errors, "wait", "deadline_exceeded", checkpoint=label)
            break
        trigger = stand.request(OPS, {}, code=202, token=stand.ops)
        report["manual_triggers"].append(trigger)
        rid = trigger["run_id"]
        check(errors, not trigger["joined"], "manual_run_joined", run_id=rid)
        run = wait_until(lambda: stand.request(f"{OPS}/{rid}", token=stand.ops),
                         lambda r: r["status"] != "running", deadline, errors, label)
        if run is None:
            break
        check(errors, (run["trigger"], run["status"], run["planned"], run["checked"],
                       run["recovered"], run["problematic"], run["unprocessed"], run["interrupted"])
              == ("manual", "success", count, count, count, 0, 0, False),
              "manual_recovery_count", run_id=rid, expected=count, actual=run)
        after = checkpoint(stand, report, payments, 120, label)
        ids = set(after["movement_ids"])
        check(errors, ids - prior == {r["movement_id"] for r in run["recoveries"]}
              and prior <= ids and after["sources"] == {"webhook": 108, "reconciliation": 12},
              "manual_movement_delta", run_id=rid)
        prior = ids


def summarize_queues(report):
    samples = report["queue_samples"]
    for phase in report["phases"]:
        own = {sample["boundary"]: sample for sample in samples if sample["phase"] == phase["name"]}
        if not all(boundary in own for boundary in ("phase_start", "phase_end", "after_wait")):
            continue
        begin, end = utc_ns(own["phase_start"]["at"]), utc_ns(own["after_wait"]["at"])
        observed = [s for s in samples if begin <= utc_ns(s["at"]) <= end]
        phase["queue_summary"] = {}
        for queue in ("events", "payments"):
            ages = [s[queue]["oldest_age_seconds"] for s in observed if s[queue]["count"]]
            phase["queue_summary"][queue] = dict(
                max_count=max(s[queue]["count"] for s in observed),
                max_oldest_age_seconds=max(ages, default=None), end=own["after_wait"][queue])
    report["queue_end"] = next((s for s in reversed(samples) if s["boundary"] == "profile_end"), None)


def collect(stand, report, automatic):
    errors = report["errors"]
    roles = (("database", stand.state_snapshot), ("buyer_api", lambda: stand.request("/api/me")),
             ("reconciliation_runs", stand.runs),
             ("logs", lambda: stand.compose("logs", "--no-color", "shop")))
    sources = {}
    for key, read in roles:
        try:
            sources[key] = read()
        except Exception as exc:
            issue(errors, "stand", "diagnostic_read_failed", source=key, detail=exception_reason(exc))
    # Между чтением БД и API может начаться очередная пустая сверка.
    # Повторяем только чтение двух снимков, без повторного запуска нагрузки.
    if automatic and "database" in sources and "reconciliation_runs" in sources:
        for _ in range(3):
            db_runs = sources["database"]["runs"]
            if (all(r["finished_at"] for r in db_runs)
                    and {r["run_id"] for r in db_runs} == {r["run_id"] for r in sources["reconciliation_runs"]}):
                break
            time.sleep(0.1)
            sources["database"] = stand.state_snapshot()
            sources["reconciliation_runs"] = stand.runs()
    db = report["database"] = sources.get("database", {})
    api = sources.get("buyer_api")
    runs = report["reconciliation_runs"] = sources.get("reconciliation_runs", [])
    records, invalid = parse_stage10(sources.get("logs", ""))
    report["stage10_records"] = records
    report["delivery_counts"] = {
        "planned": 216,
        "attempts": sum(len(p["delivery_attempts"]) for phase in report["phases"] for p in phase["payments"]),
        "handler_records": sum(row["kind"] == "delivery" for row in records),
        "accepted_events": len({row["event_id"] for row in records if row["kind"] == "delivery"
                                and row["http_status"] == 202 and not row["duplicate"] and row["event_id"]}),
        "exact_duplicates": sum(row["kind"] == "delivery" and row["http_status"] == 200
                                and row["duplicate"] for row in records),
    }
    report["stage10_process_ids"] = sorted({row["process_id"] for row in records})
    report["last_runtime_errors"] = runtime_diagnostics(sources.get("logs", ""))
    if invalid or not records:
        issue(errors, "telemetry", "invalid_stage10_lines" if invalid else "missing_stage10_records",
              line_numbers=invalid)
    for problem in report["last_runtime_errors"]:
        issue(errors, "runtime", problem.get("reason", "processing_or_lookup_failed"), log_fields=problem)
    phases = report["phases"]
    payments = [p for phase in phases for p in phase["payments"]]
    errors.extend(error for p in payments for error in p["errors"])
    analyze(phases, records, db, errors)
    if db and api:
        report["checkpoints"]["final"] = verify_account(errors, db, api, payments, 120, "final")
        verify_events(errors, db, payments)
    if db:
        duplicate_checks = verify_runs(errors, runs, db)
        movements = {m["topup_id"]: m for m in db["movements"]}
        report["reconciliation_duplicate_checks"] = duplicate_checks
        for phase in phases:
            ids = {p.get("topup_id") for p in phase["payments"]}
            phase["reconciliation_duplicate_checks"] = [c for c in duplicate_checks if c["topup_id"] in ids]
            phase["credits_by_source"] = dict(Counter(movements[tid]["source"] for tid in ids if tid in movements))
        report["recovered_from_ledger"] = sum(m["source"] == "reconciliation" for m in db["movements"])
        report["recovered_from_unique_runs"] = sum(r["recovered"] for r in runs)
        check(errors, report["recovered_from_ledger"] == report["recovered_from_unique_runs"],
              "recovery_total_mismatch")
    evidence = report["burst_overlap"] = reconcile_intervals(phases, runs, records)
    if automatic:
        check(errors, bool(evidence), "no_observed_burst_overlap")
        check(errors, all(r["trigger"] != "manual" for r in runs), "unexpected_manual_reconciliation")
    else:
        check(errors, len(runs) == 2 and len(report["manual_triggers"]) == 2
              and all(r["trigger"] == "manual" for r in runs), "unexpected_run_population")
    summarize_queues(report)
    terminal = report["queue_end"]
    check(errors, terminal and drained(terminal, set()), "unfinished_queues_or_run")
    for phase in phases:
        numbers = {p["number"] for p in phase["payments"]}
        run_ids = set(phase.get("reconciliation_run_ids", []))
        phase["errors_by_channel_and_reason"] = tally(
            e for e in errors if e.get("number") in numbers or e.get("phase") == phase["name"]
            or e.get("checkpoint") == phase["name"] or e.get("run_id") in run_ids
            or e.get("log_fields", {}).get("run_id") in run_ids)


def run_profile(name, revision):
    automatic = name == "automatic"
    report = dict(profile=name, revision=revision, started_at=utc_now(), errors=[],
                  queue_samples=[], checkpoints={}, manual_triggers=[], phases=schedule(),
                  configuration=dict(SETTINGS, SHOP_RECONCILE_AUTO=automatic, MOCK_TEST_MODE=True,
                                     client_timeout_seconds=6, phase_wait_limit_seconds=WAIT_SECONDS,
                                     sampler_seconds=1, retry_delivery=False, postgres_pool_connections=10,
                                     payment_cents=100, currency="USD", host_ports="127.0.0.1:0"))
    try:
        with isolated_stand(automatic, report) as stand:
            stand.run("make", "config")
            stand.compose("up", "--build", "-d", "--wait", "--wait-timeout", "120")
            stand.ports()
            try:
                report["environment"] = stand.versions_and_resources()
                stand.fault(retry=False)
                checkpoint(stand, report, [], 0, "initial")
                with QueueSamples(stand, report["errors"]) as sampler:
                    report["queue_samples"] = sampler.samples
                    completed = []
                    try:
                        for phase in report["phases"]:
                            deadline = run_phase(stand, phase, sampler, completed, automatic, report["errors"])
                            completed.extend(phase["payments"])
                        if not automatic:
                            manual_reconciliations(stand, report, completed, deadline)
                    finally:
                        sampler.read("profile_end")
            except Exception as exc:
                issue(report["errors"], "stand", "profile_execution_failed", detail=exception_reason(exc))
            finally:
                collect(stand, report, automatic)
    except Exception as exc:
        issue(report["errors"], "stand", "profile_failed", detail=exception_reason(exc))
    report.update(finished_at=utc_now(), passed=not report["errors"],
                  errors_by_channel_and_reason=tally(report["errors"]))
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--profile", choices=("manual", "automatic", "both"), default="both",
                        help="manual, automatic или оба последовательно на чистых данных")
    parser.add_argument("--output", type=Path, help="новый файл JSON, по умолчанию stdout")
    args = parser.parse_args()
    if not __debug__:
        parser.error("Отключите режим оптимизации Python, чтобы работали проверки payment_stand")
    if args.output:
        try:
            stream = args.output.open("x", encoding="utf-8")
        except OSError as exc:
            parser.error(str(exc))
    else:
        stream = sys.stdout
    try:
        revision = dict(
            commit=subprocess.check_output(("git", "rev-parse", "HEAD"), cwd=ROOT, text=True).strip(),
            dirty=bool(subprocess.check_output(("git", "status", "--porcelain"), cwd=ROOT)))
        profiles = ("manual", "automatic") if args.profile == "both" else (args.profile,)
        runs = [run_profile(name, revision) for name in profiles]
        passed = all(run["passed"] for run in runs)
        json.dump(dict(schema_version=1, criterion="AC09", passed=passed, runs=runs),
                  stream, ensure_ascii=False, indent=2, allow_nan=False)
        stream.write("\n")
        return int(not passed)
    finally:
        if args.output:
            stream.close()


if __name__ == "__main__":
    sys.exit(main())
