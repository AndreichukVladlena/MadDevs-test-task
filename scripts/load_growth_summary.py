"""Пересчёт агрегатов по JSON test-load-growth.py без запуска Docker."""
from collections import Counter
import json
from pathlib import Path
import sys

from load_analysis import distribution, utc_ns


def seconds(row):
    return (utc_ns(row["finished_at"]) - utc_ns(row["started_at"])) / 1e9


def read_stats(point):
    samples = sorted(r["ns"] for r in point["reads"])
    sizes = {r["size"] for r in point["reads"]}
    assert len(samples) == 30 and len(point["warm"]) == 3 and len(sizes) == 1
    assert point["latency"] == distribution(samples)
    account = point["account"]
    count = point["count"]
    assert account["api_balance_cents"] == count * 100
    assert account["db_balances"] == [count * 100]
    assert account["db_movements"] == account["api_movements"] == len(set(account["movement_ids"])) == count
    return dict(count=count, bytes=sizes.pop(), p50_ms=samples[14] / 1e6,
                **distribution(samples), seconds=seconds(point), sources=account["sources"])


def credit_stats(phases, accepted, posted):
    delays = []
    for phase in phases:
        for t in phase["payments"]:
            if t["skip_webhook"]:
                continue
            event = t["event_id"]
            start, end = accepted[event], posted[event]
            assert start["process_id"] == end["process_id"]
            assert start["started_ns"] <= end["started_ns"] <= end["finished_ns"]
            delays.append(end["finished_ns"] - start["started_ns"])
    return dict(**distribution(delays), over_2s=sum(v > 2_000_000_000 for v in delays))


def queue_stats(block):
    samples = block["samples"]
    times = sorted(utc_ns(s["at"]) for s in samples)
    final, = (s for s in samples if s["boundary"] == "end")
    queues = dict(samples=len(times), late=len(block["sampling_diagnostics"]),
                  max_gap_s=max(b - a for a, b in zip(times, times[1:])) / 1e9)
    for key in ("events", "payments"):
        queues[key] = dict(peak=max(s[key]["count"] for s in samples),
                           oldest_s=max(s[key]["oldest_age_seconds"] or 0 for s in samples),
                           remaining=final[key]["count"])
        assert queues[key] == block[key] and queues[key]["remaining"] == 0
    return queues


def summarize(report):
    assert report["passed"] and report["cleaned"] and not report["errors"]
    blocks, records = report["blocks"], report["stage10"]
    assert [b["end"] for b in blocks] == list(range(1000, 10001, 1000))
    assert [p["count"] for p in report["points"]] == [1000, 5000, 10000]
    accepted = {r["event_id"]: r for r in records if r.get("http_status") == 202 and not r["duplicate"]}
    posted = {r["event_id"]: r for r in records if r.get("result") == "credited"}
    duplicates = {r["event_id"] for r in records if r.get("http_status") == 200 and r["duplicate"]}
    assert len(records) == 27000 and len(accepted) == 9000
    assert accepted.keys() == posted.keys() == duplicates
    phases = [p for b in blocks for p in b["phases"]]
    db = report["database"]
    assert len(db["movements"]) == len(set(m["payment_id"] for m in db["movements"])) == 10000
    assert Counter(m["source"] for m in db["movements"]) == {"webhook": 9000, "reconciliation": 1000}
    assert not db["issues"] and all(r["result"] == "checked" for r in db["run_items"])
    assert all(t["status"] == "credited" for t in db["topups"])
    assert all(t["processed_at"] for t in db["inbox"])
    traffic = {}
    for kind in ("low", "burst"):
        group = [p for p in phases if p["name"] == kind]
        traffic[kind] = dict(commands=sum(len(p["payments"]) for p in group),
                             seconds=sum(p["command_seconds"] for p in group),
                             clients=max(p["peak_clients"] for p in group),
                             credit=credit_stats(group, accepted, posted))
    windows = []
    for block in blocks:
        run = block["recovery"]
        assert run["recovered"] == 100 and block["repeat"]["recovered"] == 0
        assert run["unprocessed"] == block["repeat"]["unprocessed"] == 0
        windows.append(dict(end=block["end"], seconds=seconds(block), **queue_stats(block),
                            credit=credit_stats(block["phases"], accepted, posted),
                            recovery_ms=seconds(run) * 1000, drain_ms=block["drain_ms"],
                            until_recovered_ms=block["until_recovered_ms"]))
    confirmed = {r["topup_id"]: utc_ns(r["updated_at"]) for r in db["mock_payments"]}
    missed = distribution(utc_ns(m["posted_at"]) - confirmed[m["topup_id"]]
                          for m in db["movements"] if m["source"] == "reconciliation")
    assert missed == report["missed_to_post"]
    retries = Counter(str(r["status"]) for r in report["creation_failures"])
    return dict(seconds=seconds(report), traffic=traffic, windows=windows, creation_retries=retries,
                points=list(map(read_stats, report["points"])),
                credit=credit_stats(phases, accepted, posted),
                lookup_attempts=report["lookup_attempts"], missed_to_post=missed)


if __name__ == "__main__":
    if not __debug__ or len(sys.argv) != 2:
        raise SystemExit("python3 -B scripts/load_growth_summary.py /path/to/growth.json")
    with Path(sys.argv[1]).open() as stream:
        print(json.dumps(summarize(json.load(stream)), indent=2))
