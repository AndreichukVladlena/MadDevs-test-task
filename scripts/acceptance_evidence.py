"""Извлечение проверяемых результатов без публикации stdout и stderr."""
from collections import Counter
from datetime import datetime
import json
import math
import re

from acceptance_plan import LATENCY_FINAL

UUID = r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"
TIME = r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,6})?\+00:00"


def read_object(path):
    def pairs(items):
        result = dict(items)
        if len(result) != len(items):
            raise ValueError("duplicate key")
        return result

    def finite(value):
        number = float(value)
        if not math.isfinite(number):
            raise ValueError("invalid number")
        return number

    if path.is_symlink() or not path.is_file() or path.stat().st_size > 32 * 1024 * 1024:
        raise ValueError("missing or invalid file")
    with path.open(encoding="utf-8") as stream:
        result = json.load(stream, object_pairs_hook=pairs, parse_float=finite, parse_constant=finite)
    if not isinstance(result, dict):
        raise ValueError("object required")
    return result


def confirmed(step, output, artifact, revision):
    """Возвращает подтверждения, структурированные наблюдения и диагностику."""
    wanted = {proof for items in step.checks.values() for proof in items}
    lines = output.splitlines()
    if step.parser == "go":
        return go_tests(lines, wanted)
    if step.parser in ("browser", "latency", "payments"):
        return python_scenario(step.parser, lines, wanted)
    if step.parser == "node":
        return node_tests(lines, wanted)
    if step.parser == "unittest":
        match = re.search(r"^Ran ([1-9]\d*) tests? in [0-9.]+s$", output, re.MULTILINE)
        ok = match and "OK" in lines and not any(line.startswith("FAIL") for line in lines)
        return wanted if ok else set(), {"tests": int(match[1]) if match else 0}, []
    if step.parser == "sidecar":
        return scenario_file(artifact, wanted)
    if step.parser == "load":
        return load_file(artifact, revision)
    return set(), {}, []


def go_tests(lines, wanted):
    results = {}
    counts = Counter()
    for line in lines:
        match = re.fullmatch(r"\s*--- (PASS|FAIL|SKIP): (Test[^\s]+) \(\d+(?:\.\d+)?s\)", line)
        if match:
            state, name = match.groups()
            counts[state.lower()] += 1
            if name in wanted:
                results.setdefault(name, []).append(state)
    return {name for name, result in results.items() if result == ["PASS"]}, {
        "required_tests": results, "test_lines": dict(counts),
    }, []


def node_tests(lines, wanted):
    totals = {}
    for line in lines:
        match = re.fullmatch(r"# (tests|pass|fail|cancelled|skipped|todo) (\d+)", line)
        if match:
            totals[match[1]] = int(match[2])
    passed = {name for name in wanted if any(
        re.fullmatch(r"ok \d+ - " + re.escape(name), line) for line in lines
    )}
    ok = (totals.get("tests", 0) > 0 and totals.get("pass") == totals["tests"]
          and all(totals.get(k) == 0 for k in ("fail", "cancelled", "skipped", "todo")))
    return passed if ok else set(), {"totals": totals}, []


def python_scenario(kind, lines, wanted):
    proofs = {line for line in lines if line in wanted}
    ids = [m[1] for line in lines if (m := re.fullmatch(rf"payment_id=({UUID})", line))]
    facts = {"control_lines": sorted(proofs), "payment_ids": ids}
    if len(set(ids)) != len(ids) or (kind == "latency" and len(ids) != 1) or (kind == "browser" and len(ids) != 4):
        return set(), facts, ["payment_ids_invalid"]
    if kind == "browser":
        versions = [m[1] for line in lines if (m := re.fullmatch(r"Chrome (\d+(?:\.\d+){1,4})", line))]
        if len(versions) != 1:
            return set(), facts, ["chrome_version_missing"]
        facts["chrome"] = versions[0]
    elif kind == "latency":
        samples = [m.groups() for line in lines if (m := re.fullmatch(
            rf"AC01 event_id=({UUID}) HTTP 202 за (\d{{1,8}}\.\d{{6}}) мс, "
            r"средства за (\d{1,8}\.\d{6}) мс", line))]
        if len(samples) == 1:
            event, ack, funds = samples[0]
            facts["measurement"] = dict(event_id=event, http_status=202, ack_ms=float(ack),
                                        funds_ms=float(funds), funds_target_ms=2000)
            if float(funds) <= 2000 and LATENCY_FINAL in proofs:
                proofs.add("замеры AC01")
    else:
        races = payment_races(lines)
        facts["ac06"] = races
        if races["observed_pairs"] == 100 and not races["invalid_or_missing_pairs"]:
            proofs.add("100 пар запросов")
    return proofs, facts, []


def payment_races(lines):
    pairs = []
    for line in lines:
        marker = re.fullmatch(r"AC06 (\d{1,3})/100", line)
        if marker:
            pairs.append((int(marker[1]), [], []))
        elif pairs and (payment := re.fullmatch(rf"payment_id=({UUID})", line)):
            pairs[-1][2].append(payment[1])
        elif pairs and (row := re.fullmatch(rf"({UUID}) ({UUID}) ({TIME}) ({TIME}) (200|409)", line)):
            order, request, start, finish, code = row.groups()
            pairs[-1][1].append(dict(order_id=order, request_id=request, started_at=start,
                                     finished_at=finish, http_status=int(code)))
    examples = []
    orders, requests = set(), set()
    for index, (number, rows, payments) in enumerate(pairs, 1):
        try:
            if (index != number or index > 100 or len(payments) != 1
                    or sorted(r["http_status"] for r in rows) != [200, 409]
                    or max(datetime.fromisoformat(r["started_at"]) for r in rows)
                    >= min(datetime.fromisoformat(r["finished_at"]) for r in rows)):
                continue
        except ValueError:
            continue
        order_ids = {row["order_id"] for row in rows}
        request_ids = {row["request_id"] for row in rows}
        if len(order_ids) == len(request_ids) == 2 and not (order_ids & orders or request_ids & requests):
            examples.append({"iteration": number, "payment_id": payments[0], "requests": rows})
            orders.update(order_ids)
            requests.update(request_ids)
    return {"iterations_started": len(pairs), "observed_pairs": len(examples),
            "invalid_or_missing_pairs": max(100, len(pairs)) - len(examples),
            "example": examples[0] if examples else None}


def scenario_file(path, wanted):
    expected = wanted
    try:
        data = read_object(path)
    except (OSError, ValueError, RecursionError):
        return set(), {}, ["scenario_file_missing_or_invalid"]
    if (data.keys() != {"version", "cases"} or type(data["version"]) is not int or data["version"] != 1
            or not isinstance(data["cases"], list)):
        return set(), {}, ["scenario_version_or_cases_invalid"]
    records = {}
    malformed = False
    for case in data["cases"]:
        if (not isinstance(case, dict) or case.keys() != {"id", "passed", "actual", "evidence"}
                or type(case["id"]) is not str
                or case["id"] not in expected or type(case.get("passed")) is not bool
                or not isinstance(case.get("actual"), str) or not case["actual"].strip()
                or not isinstance(case.get("evidence"), dict)):
            malformed = True
            continue
        id = case["id"]
        records.setdefault(id, []).append({k: case[k] for k in ("passed", "actual", "evidence")})
    unique = {id: items[0] for id, items in records.items() if len(items) == 1}
    valid = not malformed and unique.keys() == expected
    proofs = {id for id, case in unique.items() if case["passed"] and case["evidence"]}
    if "AC04" in proofs and unique["AC04"]["evidence"].get("denied_ledger_changes") != ["UPDATE", "DELETE"]:
        proofs.remove("AC04")
    return proofs if valid else set(), {"cases": unique}, ([] if valid else ["scenario_cases_incomplete"])


def timestamp(value):
    # Замеры AC09 могут иметь наносекунды и смещение зоны PostgreSQL.
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def positive_number(value):
    return type(value) in (float, int) and value > 0


def load_phase(phase, name, volume, clients):
    start, end = timestamp(phase["started_at"]), timestamp(phase["finished_at"])
    response, funds = phase["webhook_response"], phase["webhook_availability"]
    queues = phase["queue_summary"]
    duplicates = phase["event_duplicates"]["count"]
    shape_ok = (phase["name"] == name and phase["planned_payments"] == phase["completed_at_mock"] == volume
                and phase["clients"] == phase["peak_clients"] == clients and start <= end
                and len(phase["payments"]) == volume and duplicates == volume * 9 // 10
                and positive_number(phase["command_seconds"]) and positive_number(phase["payments_per_second"])
                and response["n"] == 2 * duplicates
                and funds["n"] == phase["credits_by_source"].get("webhook", 0)
                and sum(phase["credits_by_source"].values()) == volume
                and phase["errors_by_channel_and_reason"] == {})
    summaries = {}
    for key, distribution in (("webhook_response", response), ("webhook_availability", funds)):
        n, p95, maximum = (distribution[k] for k in ("n", "p95_ms", "max_ms"))
        shape_ok &= ((n > 0 and 0 <= p95 <= maximum) or (n == 0 and p95 is maximum is None))
        summaries[key] = {"n": n, "p95_ms": p95, "max_ms": maximum}
    for key in ("events", "payments"):
        shape_ok &= {"max_count", "max_oldest_age_seconds", "end"} <= queues[key].keys()
    return shape_ok, dict(
        name=name, started_at=phase["started_at"], finished_at=phase["finished_at"], volume=volume,
        clients=clients, seconds=phase["command_seconds"], payments_per_second=phase["payments_per_second"],
        duplicates=duplicates, credits_by_source=phase["credits_by_source"], queue_summary=queues,
        **summaries,
    )


def load_profile(run, profile, revision):
    summary = {"profile": profile, "passed_by_generator": run.get("passed") is True}
    problems = []
    try:
        summary["errors"] = len(run["errors"])
        final = run["checkpoints"]["final"]
        final_ok = (final["api_balance_cents"] == final["expected_cents"] == 12000
                    and final["db_balances"] == [12000]
                    and final["api_movements"] == final["db_movements"] == 120
                    and len(final["movement_ids"]) == len(set(final["movement_ids"])) == 120
                    and sum(final["sources"].values()) == 120)
        queue = run["queue_end"]
        queue_ok = queue["events"]["count"] == queue["payments"]["count"] == 0 and queue["running_runs"] == []
        runs = run["reconciliation_runs"]
        recoveries = run["recovered_from_ledger"]
        runs_ok = (recoveries == run["recovered_from_unique_runs"] == sum(r["recovered"] for r in runs)
                   == final["sources"].get("reconciliation", 0)
                   and all(r["duration_ms"] >= 0 for r in runs))
        settings = run["configuration"]
        notes_ok = (run["profile"] == profile and run["revision"] == revision and run["passed"] is True
                    and run["errors"] == [] and isinstance(run["environment"], dict) and run["environment"]
                    and timestamp(run["started_at"]) < timestamp(run["finished_at"])
                    and settings["payment_cents"] == 100 and settings["currency"] == "USD"
                    and settings["SHOP_RECONCILE_AUTO"] is (profile == "automatic"))
        summary.update(started_at=run["started_at"], finished_at=run["finished_at"],
                       balance_cents=final["api_balance_cents"], movements=final["db_movements"],
                       recoveries=recoveries, overlap_observations=len(run["burst_overlap"]),
                       runs=[{k: row[k] for k in ("run_id", "trigger", "duration_ms", "recovered")}
                             for row in runs], pending_events=queue["events"]["count"],
                       pending_payments=queue["payments"]["count"])
        if profile == "manual":
            before = run["checkpoints"]["webhooks_only"]
            by_id = {row["run_id"]: row for row in runs if row["trigger"] == "manual"}
            manual = [by_id[trigger["run_id"]] for trigger in run["manual_triggers"]]
            mode_ok = (before["api_balance_cents"] == 10800 and before["db_movements"] == 108
                       and before["sources"] == {"webhook": 108} and final["sources"] ==
                       {"webhook": 108, "reconciliation": 12}
                       and [row["recovered"] for row in manual] == [12, 0]
                       and len(runs) == 2 and all(r["status"] == "success" for r in manual)
                       and all(run["checkpoints"][label]["db_movements"] == 120 for label in ("manual_1", "manual_2")))
        else:
            timed = {r["run_id"] for r in runs if r["trigger"] == "timer"}
            mode_ok = (all(r["trigger"] != "manual" for r in runs) and run["manual_triggers"] == []
                       and any(proof["run_id"] in timed and proof["overlap_ns"] > 0
                               for proof in run["burst_overlap"]))
        schedule = (("initial", 10, 1), ("burst", 100, 20), ("final", 10, 1))
        phases = [load_phase(row, *expect) for row, expect in zip(run["phases"], schedule)]
        summary["phases"] = [stats for ok, stats in phases if ok]
        statuses = dict(final_state=final_ok, terminal_queues=queue_ok, reconciliation=runs_ok,
                        revision_and_profile=notes_ok, mode=mode_ok,
                        phase_metrics=len(run["phases"]) == 3 and all(ok for ok, _ in phases),
                        deliveries=run["delivery_counts"] == dict(planned=216, attempts=216, handler_records=216,
                                                                  accepted_events=108, exact_duplicates=108))
        problems.extend(key for key, ok in statuses.items() if not ok)
    except (AttributeError, KeyError, ValueError, TypeError, OverflowError):
        problems.append("profile_missing_observations")
    summary["unconfirmed"] = problems
    return summary


def load_file(path, revision):
    try:
        data = read_object(path)
        runs = data["runs"]
        if (type(data["schema_version"]) is not int or data["schema_version"] != 1
                or data["criterion"] != "AC09" or not isinstance(runs, list) or not all(
                    isinstance(run, dict) for run in runs)):
            raise ValueError("invalid load file")
    except (KeyError, OSError, ValueError, RecursionError):
        return set(), {}, ["load_file_missing_or_invalid"]
    summaries = [load_profile(run, profile, revision) for run, profile in zip(runs, ("manual", "automatic"))]
    valid = (len(runs) == 2 and data.get("passed") is True and all(not row["unconfirmed"] for row in summaries))
    return {"оба профиля AC09"} if valid else set(), {"profiles": summaries}, ([] if valid else ["load_incomplete"])
