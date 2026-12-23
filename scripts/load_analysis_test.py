import json
import unittest

from load_analysis import analyze, distribution, parse_stage10, peak_clients, reconcile_intervals, utc_ns
from load_verify import verify_account, verify_runs


def timestamps(start, end, terminal):
    return {"started_ns": start, "started_at": f"2026-01-01T00:00:00.{start:09d}Z",
            terminal + "_ns": end, terminal + "_at": f"2026-01-01T00:00:00.{end:09d}Z"}


def delivery(p, request, status, start, end, process="shop-1"):
    return dict(p, v=1, kind="delivery", process_id=process, request_id=request,
                reason="", http_status=status, duplicate=status == 200,
                **timestamps(start, end, "ack"))


def processing(p, start, end, result="credited", process="shop-1"):
    return dict(p, v=1, kind="processing", process_id=process, result=result, reason="",
                **timestamps(start, end, "finished"))


def parse(*records):
    return parse_stage10("\n".join("shop-1 | stage10 " + json.dumps(row) for row in records))


def payment(number, source="webhook"):
    ids = dict(event_id=f"e{number}", topup_id=f"t{number}", payment_id=f"p{number}")
    skipped = number % 10 == 0
    p = dict(ids, number=number, skip_webhook=skipped, completed_at="confirmed",
             delivery_attempts=[] if skipped else [
                 dict(attempt=1, http_status=202, error=None),
                 dict(attempt=2, http_status=200, error=None)])
    movement = dict(ids, source=source)
    inbox = [] if skipped else [dict(ids, result="credited" if source == "webhook" else "duplicate")]
    return ids, p, movement, inbox


class LoadAnalysisTest(unittest.TestCase):
    def test_client_peak_excludes_touching_commands(self):
        self.assertEqual(peak_clients([(0, 3), (1, 2), (2, 4), (5, 6)]), 2)

    def test_processing_cannot_start_before_the_accepted_request(self):
        ids, p, movement, inbox = payment(1)
        phase = dict(payments=[p], command_seconds=1)
        rows, _ = parse(delivery(ids, "r1", 202, 5, 6), delivery(ids, "r2", 200, 7, 8),
                        processing(ids, 3, 10))
        errors = []
        analyze([phase], rows, dict(inbox=inbox, movements=[movement]), errors)
        self.assertTrue(errors)
        self.assertEqual(phase["webhook_availability"]["n"], 0)

    def test_swapped_ledger_payment_ids_even_when_api_agrees(self):
        payments = [payment(n)[1] for n in (1, 2)]
        topups = [dict(p, currency="USD", amount_cents=100, status="credited",
                       source="webhook", run_id=None, needs_review=False) for p in payments]
        movements = [dict(t, movement_id="m" + t["topup_id"], order_id=None,
                          payment_id=other["payment_id"]) for t, other in zip(topups, reversed(topups))]
        db = dict(balances=[200], movements=movements, topups=topups,
                  mock_payments=[dict(t, status="succeeded") for t in topups])
        api = dict(balance_cents="200", currency="USD", movements=movements, topups=topups)
        errors = []
        verify_account(errors, db, api, payments, 2, "final")
        self.assertEqual({e["number"] for e in errors}, {1, 2})

    def test_unrelated_timer_cannot_prove_overlap(self):
        run = dict(run_id="extra", planned=1, checked=1, status="success", interrupted=False,
                   recovered=0, recoveries=[])
        errors = []
        verify_runs(errors, [run], dict(runs=[], run_items=[], movements=[]))
        self.assertTrue(errors)

    def test_parser_uses_literal_marker_and_strict_types(self):
        ids, _, _, _ = payment(1)
        good = delivery(ids, "r1", 202, 3, 5)
        bad = dict(good, started_ns=True)
        invalid_time = dict(good, started_at="2026-01-01T00:00:00+02:00")
        records, invalid = parse(good, bad, invalid_time)
        self.assertEqual(records, [good])
        self.assertEqual(invalid, [2, 3])
        self.assertEqual(parse_stage10("legacy log containing no telemetry"), ([], []))
        self.assertEqual(parse_stage10("stage10 " + json.dumps(good) + " trailing"), ([], [1]))
        self.assertEqual(utc_ns("2026-01-01T00:00:00.123456789Z")
                         - utc_ns("2026-01-01T00:00:00.123456788+00:00"), 1)

    def test_nearest_rank_p95_and_empty_sample(self):
        self.assertEqual(distribution(n * 10**6 for n in range(20, 0, -1)),
                         dict(n=20, p95_ms=19, max_ms=20))
        self.assertEqual(distribution([]), dict(n=0, p95_ms=None, max_ms=None))

    def test_independent_latencies_with_reordered_lines_and_processing_before_ack(self):
        ids, p, movement, inbox = payment(1)
        phase = dict(payments=[p], command_seconds=0.5)
        rows, invalid = parse(delivery(ids, "r2", 200, 400_000_000, 450_000_000),
                              processing(ids, 110_000_000, 170_000_000),
                              delivery(ids, "r1", 202, 100_000_000, 300_000_000))
        self.assertFalse(invalid)
        errors = []
        analyze([phase], rows, dict(inbox=inbox, movements=[movement]), errors)
        self.assertEqual(errors, [])
        self.assertEqual(phase["payments_per_second"], 2)
        self.assertEqual(phase["webhook_response"]["n"], 2)
        self.assertEqual(phase["webhook_response"]["p95_ms"], 200)
        self.assertEqual(phase["webhook_availability"]["n"], 1)
        self.assertEqual(phase["webhook_availability"]["max_ms"], 70)
        self.assertEqual(phase["event_duplicates"]["count"], 1)

    def test_reconciled_and_intentionally_lost_have_no_fake_sample(self):
        ids, p, credited, inbox = payment(8, "reconciliation")
        _, dropped, restored, _ = payment(10, "reconciliation")
        phase = dict(payments=[p, dropped], command_seconds=1)
        rows, _ = parse(delivery(ids, "r1", 202, 3, 5),
                        delivery(ids, "r2", 200, 6, 8),
                        processing(ids, 7, 9, "duplicate"))
        errors = []
        analyze([phase], rows, dict(inbox=inbox, movements=[credited, restored]), errors)
        self.assertEqual(errors, [])
        availability = phase["webhook_availability"]
        self.assertEqual(availability["n"], 0)
        self.assertIsNone(availability["max_ms"])
        self.assertEqual(availability["reconciliation_preemptions"], [8])
        self.assertEqual(availability["intentionally_no_webhook"], [10])
        self.assertEqual(phase["webhook_movement_duplicates_prevented"], [8])

    def test_cross_process_and_mismatched_identity_fail(self):
        ids, p, credited, inbox = payment(1)
        phase = dict(payments=[p], command_seconds=1)
        rows, _ = parse(delivery(ids, "r1", 202, 30, 50),
                        delivery(ids, "r2", 200, 60, 80),
                        processing(ids, 7, 9, process="shop-2"))
        errors = []
        analyze([phase], rows, dict(inbox=inbox, movements=[credited]), errors)
        self.assertEqual([e["reason"] for e in errors], ["cross_process_availability"])
        self.assertEqual(phase["webhook_availability"]["n"], 0)
        self.assertEqual(len(phase["webhook_availability"]["across_restart"]), 1)
        rows[-1]["payment_id"] = "other"
        errors.clear()
        analyze([phase], rows, dict(inbox=inbox, movements=[credited]), errors)
        self.assertIn("payment_identity_mismatch", {e["reason"] for e in errors})
        self.assertEqual(phase["webhook_availability"]["unmeasured"], [1])

    def test_overlap_requires_real_processing_and_nonempty_timer_in_burst(self):
        ids, p, _, _ = payment(12)
        phase = dict(name="burst", payments=[p], started_at="2026-01-01T00:00:00.000000005Z",
                     finished_at="2026-01-01T00:00:00.000000009Z")
        run = dict(run_id="r", trigger="timer", planned=1, started_at=phase["started_at"],
                   finished_at=phase["finished_at"])
        touching = processing(ids, 3, 5)
        overlap = processing(ids, 3, 6)
        self.assertFalse(reconcile_intervals([phase], [run], [touching]))
        self.assertEqual(reconcile_intervals([phase], [run], [overlap])[0]["overlap_ns"], 1)
        self.assertFalse(reconcile_intervals([phase], [dict(run, planned=0)], [overlap]))
        self.assertFalse(reconcile_intervals([phase], [run], [dict(overlap, result="error")]))


if __name__ == "__main__":
    unittest.main()
