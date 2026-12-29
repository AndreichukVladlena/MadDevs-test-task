"""Локальные проверки единиц измерения и защитных условий без Docker."""
import json
from pathlib import Path
import runpy
import unittest
from unittest.mock import Mock, patch

from load_growth_summary import credit_stats, queue_stats, read_stats


growth = runpy.run_path(str(Path(__file__).with_name("test-load-growth.py")))


class GrowthTest(unittest.TestCase):
    def test_isolation(self):
        project = "s15c_example"
        stand = Mock(env=dict(COMPOSE_PROJECT_NAME=project, SHOP_PORT="0", MOCK_PORT="0"))
        stand.run.return_value = ""
        port = dict(host_ip="127.0.0.1", target=8080, published="0")
        db = dict(volumes=[dict(type="volume", source="pgdata")])
        network = dict(name=project + "_default", ipam={})
        volume = dict(name=project + "_pgdata")
        config = dict(name=project, volumes=dict(pgdata=volume), networks=dict(default=network),
                      services=dict(mock=dict(ports=[port]), shop=dict(ports=[port]), db=db, migrate={}))
        stand.compose.side_effect = lambda *args: json.dumps(config)
        check = growth["check_isolation"]
        check(stand)
        for obj, change in [(port, dict(host_ip="0.0.0.0")), (port, dict(published="8081")),
                            (network, dict(external=True)), (volume, dict(name="foreign_pgdata"))]:
            with patch.dict(obj, change), self.assertRaises(AssertionError):
                check(stand)
        stand.run.return_value = "exists"
        with self.assertRaises(AssertionError):
            check(stand)

    @patch("time.sleep")
    @patch("http.client.HTTPConnection")
    def test_creation_retries_same_key_and_stops(self, connection, sleep):
        stand = Mock(addr={"shop": "localhost"}, buyer="demo", creation_failures=[])
        topup = growth["GrowthStand"].topup
        conn = connection.return_value

        def response(status, data):
            result = Mock(status=status)
            result.read.return_value = json.dumps(data)
            result.getheader.side_effect = {"Cache-Control": "no-store", "Location": "/api/topups/t"}.get
            return result

        failed = response(503, {"error": {"code": "temporarily_unavailable"}})
        success = response(200, {"topup_id": "t", "payment_id": "p"})
        conn.getresponse.side_effect = [failed, response(202, {}), success]
        self.assertEqual(topup(stand, "1", "key")["payment_id"], "p")
        self.assertEqual([r["status"] for r in stand.creation_failures], [503, 202])
        self.assertEqual([c.args[3]["Idempotency-Key"] for c in conn.request.call_args_list], ["key"] * 3)
        self.assertEqual([c.args[0] for c in sleep.call_args_list], [0.5, 1])
        conn.getresponse.side_effect = TimeoutError
        with self.assertRaises(RuntimeError):
            topup(stand, "1", "second")
        self.assertEqual(conn.request.call_count, 6)

    def test_reads_exclude_warmup_and_check_ids(self):
        point = dict(count=2, started_at="2026-01-01T00:00:00Z", finished_at="2026-01-01T00:00:01Z",
                     warm=[dict(ns=90000000)] * 3,
                     reads=[dict(size=1200, ns=n*1000000) for n in range(30, 0, -1)],
                     latency=dict(n=30, p95_ms=29, max_ms=30),
                     account=dict(api_balance_cents=200, db_balances=[200], db_movements=2,
                                  api_movements=2, movement_ids=["a", "b"], sources={"webhook": 2}))
        self.assertEqual(read_stats(point)["p50_ms"], 15)
        point["account"]["movement_ids"][1] = "a"
        with self.assertRaises(AssertionError):
            read_stats(point)

    def test_skipped_payment_and_process_boundary(self):
        phases = [dict(payments=[dict(skip_webhook=True), dict(skip_webhook=False, event_id="e")])]
        accepted = {"e": dict(process_id="a", started_ns=100)}
        posted = {"e": dict(process_id="a", started_ns=200, finished_ns=3000100)}
        self.assertEqual(credit_stats(phases, accepted, posted),
                         dict(n=1, p95_ms=3, max_ms=3, over_2s=0))
        posted["e"]["process_id"] = "b"
        with self.assertRaises(AssertionError):
            credit_stats(phases, accepted, posted)

    def test_queue_gap_and_final_boundary(self):
        empty = dict(count=0, oldest_age_seconds=None)
        busy = dict(count=2, oldest_age_seconds=0.1)
        block = dict(events=dict(peak=2, oldest_s=0.1, remaining=0),
                     payments=dict(peak=0, oldest_s=0, remaining=0),
                     sampling_diagnostics=[dict(reason="missed_queue_sampling_interval")],
                     samples=[dict(at="2026-01-01T00:00:03Z", events=empty, payments=empty, boundary="end"),
                              dict(at="2026-01-01T00:00:01Z", events=busy, payments=empty, boundary="periodic")])
        self.assertEqual(queue_stats(block)["max_gap_s"], 2)
        block["samples"][0]["events"] = busy
        with self.assertRaises(AssertionError):
            queue_stats(block)


if __name__ == "__main__":
    unittest.main()
