"""Сверка результатов AC09 по независимым источникам."""
from collections import Counter, defaultdict

from load_analysis import issue, utc_ns


def check(errors, condition, reason, **context):
    if not condition:
        issue(errors, "verification", reason, **context)


def credit_shape(row):
    return (row["movement_id"], row["topup_id"], row["payment_id"],
            int(row["amount_cents"]), row["source"], row["run_id"])


def verify_account(errors, db, api, payments, expected_count, label):
    movements = db["movements"]
    wallet = expected_count * 100
    sources = Counter(m["source"] for m in movements)
    ids = {p["topup_id"] for p in payments if p.get("topup_id")}
    by_topup = {m["topup_id"]: m for m in movements}
    check(errors, db["balances"] == [wallet] and int(api["balance_cents"]) == wallet
          and api["currency"] == "USD", "balance_mismatch", checkpoint=label,
          db_balances=db["balances"], api_balance_cents=api["balance_cents"], expected_cents=wallet)
    check(errors, len(movements) == expected_count == len(by_topup)
          == len({m["payment_id"] for m in movements})
          == len({m["movement_id"] for m in movements})
          and set(by_topup) <= ids and all(m["amount_cents"] == 100 for m in movements)
          and sum(m["amount_cents"] for m in movements) == wallet
          and set(sources) <= {"webhook", "reconciliation"}, "ledger_mismatch", checkpoint=label,
          movements=len(movements), expected_movements=expected_count)
    check(errors, Counter(map(credit_shape, movements)) == Counter(map(credit_shape, api["movements"]))
          and all(m["currency"] == "USD" and m["order_id"] is None for m in api["movements"]),
          "api_ledger_mismatch", checkpoint=label)
    shop = {p["topup_id"]: p for p in db["topups"]}
    mock = {p["topup_id"]: p for p in db["mock_payments"]}
    view = {p["topup_id"]: p for p in api["topups"]}
    check(errors, ids == shop.keys() == mock.keys() == view.keys()
          and len(payments) == len(ids) == len(api["topups"]),
          "topup_population_mismatch", checkpoint=label)
    for p in payments:
        tid = p.get("topup_id")
        if tid not in shop or tid not in mock or tid not in view:
            check(errors, False, "topup_missing", checkpoint=label, number=p["number"])
            continue
        shop_row, mock_row, api_row = shop[tid], mock[tid], view[tid]
        status = "credited" if tid in by_topup else "pending"
        expected = (p.get("payment_id"), 100, "USD")
        movement = by_topup.get(tid, {})
        check(errors, all((row["payment_id"], int(row["amount_cents"]), row["currency"]) == expected
                          for row in (shop_row, mock_row, api_row))
              and mock_row["status"] == "succeeded"
              and shop_row["status"] == api_row["status"] == status
              and (not movement or movement["payment_id"] == expected[0])
              and api_row["source"] == movement.get("source")
              and api_row["run_id"] == movement.get("run_id")
              and not api_row["needs_review"],
              "topup_or_source_mismatch", checkpoint=label, number=p["number"])
    return dict(expected_cents=wallet, api_balance_cents=int(api["balance_cents"]),
                db_balances=db["balances"], db_movements=len(movements),
                api_movements=len(api["movements"]), sources=dict(sources),
                movement_ids=[m["movement_id"] for m in movements])


def verify_events(errors, db, payments):
    planned = {p.get("event_id"): p for p in payments}
    inbox = {e["event_id"]: e for e in db["inbox"]}
    events = {e["event_id"]: e for e in db["mock_events"]}
    check(errors, None not in planned and len(planned) == len(payments)
          and events.keys() == planned.keys(), "mock_event_population_mismatch")
    check(errors, inbox.keys() == {event for event, p in planned.items() if not p["skip_webhook"]},
          "inbox_event_population_mismatch")
    for event, p in planned.items():
        mock = events.get(event)
        mode = "drop" if p["skip_webhook"] else "hold"
        check(errors, mock and mock["payment_id"] == p.get("payment_id")
              and mock["mode"] == mock["stop_reason"] == mode and mock["delivery_state"] == "dropped"
              and not mock["is_copy"] and mock["tries"] == 0 and mock["status"] == "succeeded",
              "mock_event_mismatch", number=p["number"])
        if p["skip_webhook"]:
            continue
        row = inbox.get(event)
        check(errors, row and row["result"] in ("credited", "duplicate") and row["processed_at"]
              and row["payment_id"] == p.get("payment_id") and row["topup_id"] == p.get("topup_id"),
              "inbox_event_unfinished_or_mismatched", number=p["number"])
        if row and row["tries"]:
            issue(errors, "processing", "inbox_retry", number=p["number"], tries=row["tries"])
    for problem in db["issues"]:
        issue(errors, "shop", problem["reason"], issue_id=problem["issue_id"])


def verify_runs(errors, runs, db):
    by_run = defaultdict(list)
    items_by_run = defaultdict(list)
    for m in db["movements"]:
        if m["source"] == "reconciliation":
            by_run[m["run_id"]].append(m)
    for item in db["run_items"]:
        items_by_run[item["run_id"]].append(item)
        if item["result"] == "problem":
            issue(errors, "reconciliation", item["reason"], run_id=item["run_id"],
                  topup_id=item["topup_id"])
    db_runs = {r["run_id"]: r for r in db["runs"]}
    api_runs = {r["run_id"]: r for r in runs}
    closed = {rid for rid, r in db_runs.items() if r["finished_at"]}
    check(errors, closed == db_runs.keys() == api_runs.keys() and by_run.keys() <= closed
          and len(runs) == len(api_runs), "reconciliation_run_ids_mismatch")
    duplicate_topups = []
    webhook = {m["topup_id"]: m for m in db["movements"] if m["source"] == "webhook"}
    for rid, run in api_runs.items():
        items = items_by_run[rid]
        if rid in closed:
            row = db_runs[rid]
            counts = Counter(i["result"] for i in items)
            check(errors, all(run[k] == row[k] for k in ("trigger", "status", "reason", "interrupted"))
                  and all(utc_ns(run[k]) == utc_ns(row[k]) for k in ("started_at", "finished_at"))
                  and (run["planned"], run["checked"], run["problematic"], run["unprocessed"])
                  == (len(items), counts["checked"], counts["problem"], counts["todo"]),
                  "reconciliation_report_db_mismatch", run_id=rid)
        if run["status"] != "success" or run["interrupted"]:
            issue(errors, "reconciliation", run["reason"] or run["status"], run_id=rid)
        expected = {(m["movement_id"], m["topup_id"], m["payment_id"], m["amount_cents"],
                     utc_ns(m["posted_at"])) for m in by_run[rid]}
        received = {(r["movement_id"], r["topup_id"], r["payment_id"], int(r["amount_cents"]),
                     utc_ns(r["credited_at"])) for r in run["recoveries"]}
        check(errors, expected == received
              and run["recovered"] == len(received) == len(run["recoveries"]) <= run["checked"]
              and all(r["currency"] == "USD" for r in run["recoveries"]),
              "recovery_movement_mismatch", run_id=rid)
        for item in items:
            tid = item["topup_id"]
            if (tid in webhook and item["checked_at"]
                    and utc_ns(webhook[tid]["posted_at"]) <= utc_ns(item["checked_at"])):
                duplicate_topups.append(dict(run_id=rid, topup_id=tid,
                                             movement_id=webhook[tid]["movement_id"]))
    return duplicate_topups
