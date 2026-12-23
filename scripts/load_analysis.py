"""Разбор stage10 и метрики AC09. Все интервалы внутри процесса монотонные."""
from collections import Counter, defaultdict
from datetime import datetime, timezone
import json
import re


STAMP = re.compile(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(?:Z|\+00:00)")
EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)
IDS = ("event_id", "topup_id", "payment_id")
RESULTS = {"credited", "rejected", "pending", "duplicate", "conflict", "error"}


def utc_ns(value):
    match = STAMP.fullmatch(value)
    if not match:
        raise ValueError("invalid UTC timestamp")
    base = datetime.fromisoformat(match[1]).replace(tzinfo=timezone.utc) - EPOCH
    return (base.days * 86400 + base.seconds) * 10**9 + int((match[2] or "").ljust(9, "0"))


def utc_now():
    return datetime.now(timezone.utc).isoformat()


def parse_stage10(logs):
    records, invalid = [], []
    for line_no, line in enumerate(logs.splitlines(), 1):
        _, marker, payload = line.partition("stage10 ")
        if not marker:
            continue
        try:
            row = json.loads(payload)
            if type(row["v"]) is not int or row["v"] != 1:
                raise ValueError
            kind = row["kind"]
            strings = (*IDS, "process_id", "reason")
            if kind == "delivery":
                end = "ack"
                strings += ("request_id",)
                if (type(row["http_status"]) is not int or not 100 <= row["http_status"] <= 599
                        or type(row["duplicate"]) is not bool or not row["request_id"]):
                    raise ValueError
                specific = ("http_status", "duplicate")
            elif kind == "processing":
                end = "finished"
                strings += ("result",)
                if row["result"] not in RESULTS:
                    raise ValueError
                specific = ()
            else:
                raise ValueError
            if not row["process_id"] or any(not isinstance(row[k], str) for k in strings):
                raise ValueError
            stamps = ("started_at", end + "_at")
            clocks = ("started_ns", end + "_ns")
            for key in stamps:
                utc_ns(row[key])
            if any(type(row[k]) is not int for k in clocks) or not 0 <= row[clocks[0]] <= row[clocks[1]]:
                raise ValueError
            keys = ("v", "kind", *strings, *stamps, *clocks, *specific)
            records.append({k: row[k] for k in keys})
        except (KeyError, TypeError, ValueError):
            invalid.append(line_no)
    return records, invalid


def peak_clients(intervals):
    """Одновременно занятые клиенты. На общей границе сначала учитываем завершение."""
    events = [(t, change) for start, end in intervals for t, change in ((start, 1), (end, -1))]
    peak = active = 0
    for _, change in sorted(events):
        active += change
        peak = max(peak, active)
    return peak


def distribution(nanoseconds):
    samples = sorted(nanoseconds)
    n = len(samples)
    return {"n": n, "p95_ms": samples[(95 * n + 99) // 100 - 1] / 10**6 if n else None,
            "max_ms": samples[-1] / 10**6 if n else None}


def by_process_distribution(groups):
    return dict(distribution(value for group in groups.values() for value in group),
                by_process={pid: distribution(values) for pid, values in groups.items()})


def issue(errors, channel, reason, **context):
    errors.append(dict(channel=channel, reason=reason, **context))


def tally(errors):
    grouped = defaultdict(Counter)
    for error in errors:
        grouped[error["channel"]][error["reason"]] += 1
    return {key: dict(counts) for key, counts in grouped.items()}


def analyze(phases, records, state, errors):
    """Связать попытки мока, журнал и движение независимо от порядка строк."""
    payments = [payment for phase in phases for payment in phase["payments"]]
    known = {payment["event_id"]: payment for payment in payments if payment.get("event_id")}
    inbox = {row["event_id"]: row for row in state.get("inbox", [])}
    movements = {row["topup_id"]: row for row in state.get("movements", [])}
    mock = {row["topup_id"]: row for row in state.get("mock_payments", [])}
    deliveries, processing = defaultdict(list), defaultdict(list)
    unmatched = []
    requests = set()
    for row in records:
        event = row["event_id"]
        payment = known.get(event)
        if row["kind"] == "delivery":
            request = row["request_id"]
            if request in requests:
                issue(errors, "telemetry", "repeated_request_id", request_id=request)
            requests.add(request)
            if row["http_status"] not in (200, 202):
                issue(errors, "webhook", row["reason"] or "admission_refused",
                      request_id=request, http_status=row["http_status"],
                      number=payment["number"] if payment else None)
        if not payment:
            if row["kind"] == "delivery":
                unmatched.append(row)
            issue(errors, "telemetry", "unattributed_event", event_id=event,
                  request_id=row.get("request_id"))
            continue
        if any(row[k] != payment[k] for k in IDS):
            issue(errors, "telemetry", "payment_identity_mismatch", event_id=event,
                  number=payment["number"])
            continue
        group = deliveries if row["kind"] == "delivery" else processing
        group[event].append(row)

    for phase in phases:
        response, available = defaultdict(list), defaultdict(list)
        codes, process_results = Counter(), Counter()
        duplicates, prevented, reconciliation_preemptions = [], [], []
        unmeasured, across_restart, lost, no_response, not_admitted = [], [], [], [], []
        if phase.get("started_at") and phase.get("finished_at"):
            start, end = (utc_ns(phase[k]) for k in ("started_at", "finished_at"))
            for hook in unmatched:
                if start <= utc_ns(hook["started_at"]) <= end:
                    codes[hook["http_status"]] += 1
                    response[hook["process_id"]].append(hook["ack_ns"] - hook["started_ns"])
        ready = 0
        for p in phase["payments"]:
            n, event = p["number"], p.get("event_id")
            movement = movements.get(p.get("topup_id"))
            db_event = inbox.get(event)
            hooks, work = deliveries[event], processing[event]
            final = [row for row in work if row["result"] != "error"]
            attempts = p["delivery_attempts"]
            operator_payment = mock.get(p.get("topup_id"))
            if p.get("completed_at"):
                ready += 1
            elif operator_payment and phase.get("finished_at"):
                ready += (operator_payment["status"] == "succeeded"
                          and utc_ns(operator_payment["updated_at"]) <= utc_ns(phase["finished_at"]))
            if p["skip_webhook"]:
                lost.append(n)
                if hooks or work or db_event or movement and movement["source"] != "reconciliation":
                    issue(errors, "verification", "unexpected_delivery_for_skipped_payment", number=n)
                continue

            no_response.extend(dict(number=n, attempt=a["attempt"], reason=a["error"])
                               for a in attempts if a["http_status"] is None)
            expected = Counter(a["http_status"] for a in attempts if a["http_status"] is not None)
            actual = Counter(row["http_status"] for row in hooks)
            # При обрыве ответ мог сформироваться в магазине. Сохраняем оба факта.
            missing = expected - actual
            unexplained = sum((actual - expected).values()) > sum(
                a["http_status"] is None for a in attempts)
            if missing or unexplained or len(hooks) != 2:
                issue(errors, "telemetry", "delivery_log_count_or_status", number=n,
                      mock_codes=dict(expected), shop_codes=dict(actual))
            accepted = [row for row in hooks if row["http_status"] == 202 and not row["duplicate"]]
            exact_duplicates = [row for row in hooks if row["http_status"] == 200 and row["duplicate"]]
            duplicates.extend(row["request_id"] for row in exact_duplicates)
            if [a["http_status"] for a in attempts] != [202, 200]:
                issue(errors, "webhook", "expected_one_acceptance_and_one_duplicate", number=n)
            if "inbox" in state and not db_event:
                not_admitted.append(n)
            if len(accepted) != 1 or len(exact_duplicates) != 1:
                issue(errors, "telemetry", "expected_accepted_and_duplicate_records", number=n)
            for hook in hooks:
                codes[hook["http_status"]] += 1
                response[hook["process_id"]].append(hook["ack_ns"] - hook["started_ns"])
            for job in work:
                result = job["result"]
                process_results[result] += 1
                if result not in ("credited", "duplicate"):
                    issue(errors, "processing", job["reason"] or result, number=n, result=result)
            if not db_event or len(final) != 1 or final[0]["result"] != db_event["result"]:
                issue(errors, "telemetry", "processing_result_unverified", number=n, event_id=event)
            if not movement:
                continue
            if movement["source"] == "reconciliation":
                if db_event and db_event["result"] == "duplicate":
                    reconciliation_preemptions.append(n)
                    prevented.append(n)
                elif db_event:
                    issue(errors, "verification", "expected_processing_duplicate", number=n)
                continue
            if not db_event or db_event["result"] != "credited" or movement["event_id"] != event:
                issue(errors, "verification", "webhook_movement_origin_mismatch", number=n)
            if len(accepted) != 1 or len(final) != 1 or final[0]["result"] != "credited":
                unmeasured.append(n)
                continue
            delivery, job = accepted[0], final[0]
            if delivery["process_id"] != job["process_id"]:
                across_restart.append(dict(number=n, delivery_process_id=delivery["process_id"],
                                           processing_process_id=job["process_id"],
                                           started_at=delivery["started_at"],
                                           finished_at=job["finished_at"]))
                issue(errors, "telemetry", "cross_process_availability", number=n)
            elif job["started_ns"] < delivery["started_ns"]:
                issue(errors, "telemetry", "processing_before_delivery", number=n)
                unmeasured.append(n)
            else:
                available[job["process_id"]].append(job["finished_ns"] - delivery["started_ns"])

        phase["completed_at_mock"] = ready
        phase["payments_per_second"] = ready / phase["command_seconds"] if phase["command_seconds"] else None
        phase["webhook_response"] = dict(
            by_process_distribution(response), http_codes=dict(codes), no_response=no_response)
        phase["webhook_availability"] = dict(
            by_process_distribution(available), reconciliation_preemptions=reconciliation_preemptions,
            intentionally_no_webhook=lost, not_admitted=not_admitted,
            unmeasured=unmeasured, across_restart=across_restart)
        phase["event_duplicates"] = dict(count=len(duplicates), request_ids=duplicates)
        phase["processing_results"] = dict(process_results)
        phase["webhook_movement_duplicates_prevented"] = prevented


def intersection(*intervals):
    start = max(start for start, _ in intervals)
    end = min(end for _, end in intervals)
    return end - start if end > start else 0


def reconcile_intervals(phases, runs, records):
    windows = {}
    for run in runs:
        begin = utc_ns(run["started_at"])
        end = utc_ns(run["finished_at"]) if run["finished_at"] else None
        run["duration_ms"] = (end - begin) / 10**6 if end is not None else None
        windows[run["run_id"]] = (begin, end)
    evidence = []
    for phase in phases:
        if not phase.get("started_at") or not phase.get("finished_at"):
            continue
        window = (utc_ns(phase["started_at"]), utc_ns(phase["finished_at"]))
        phase["reconciliation_run_ids"] = [
            rid for rid, (begin, end) in windows.items()
            if begin < window[1] and (end is None or end > window[0])
        ]
        if phase["name"] != "burst":
            continue
        payments = {p["event_id"]: p for p in phase["payments"] if p.get("event_id")}
        for run in runs:
            begin, end = windows[run["run_id"]]
            if run["trigger"] != "timer" or not run["planned"] or end is None:
                continue
            for row in records:
                if row["kind"] != "processing" or row["result"] not in ("credited", "duplicate"):
                    continue
                p = payments.get(row["event_id"])
                if not p or any(p[k] != row[k] for k in IDS):
                    continue
                processing = (utc_ns(row["started_at"]), utc_ns(row["finished_at"]))
                overlap = intersection(window, (begin, end), processing)
                if overlap:
                    evidence.append(dict(run_id=run["run_id"], number=p["number"],
                                         event_id=row["event_id"], process_id=row["process_id"],
                                         processing_started_at=row["started_at"],
                                         processing_finished_at=row["finished_at"], overlap_ns=overlap))
    return evidence
