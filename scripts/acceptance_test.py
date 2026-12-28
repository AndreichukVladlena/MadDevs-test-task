"""Изолированные проверки плана и протокола, без Docker."""
import copy
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import uuid

from acceptance_evidence import confirmed, load_file, payment_races
from acceptance_plan import CASES, LATENCY_FINAL, PAY_RACE, PLAN
from acceptance_report import initial_step, markdown, save, save_json
from acceptance_runtime import Process, apply_result, isolated_environment


ENTRYPOINT = Path(__file__).with_name("test-acceptance.py")
SPEC = importlib.util.spec_from_file_location("acceptance_entrypoint", ENTRYPOINT)
ENTRY = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(ENTRY)
STEPS = {step.id: step for step in PLAN}
SOURCE = {"commit": "a" * 40, "dirty": False}
START = "2026-12-23T12:00:00+00:00"
END = "2026-12-23T12:00:01+00:00"


def scenario(*ids):
    return {"version": 1, "cases": [
        {"id": id, "passed": True, "actual": "Проверено одно зачисление", "evidence": {"credits": 1, "denied_ledger_changes": ["UPDATE", "DELETE"]} if id == "AC04" else {"credits": 1}}
        for id in ids
    ]}


def load_fixture():
    runs = []
    for profile in ("manual", "automatic"):
        ids = [str(n) for n in range(120)]
        queue = {"count": 0}
        sources = {"webhook": 108, "reconciliation": 12}
        snapshot = dict(expected_cents=12000, api_balance_cents=12000, db_balances=[12000],
                        api_movements=120, db_movements=120, movement_ids=ids, sources=sources)
        auto = profile == "automatic"
        runs.append(dict(
            profile=profile, revision=SOURCE, passed=True, errors=[], environment={"postgres": "17.12"},
            started_at=START, finished_at=END, configuration={"payment_cents": 100, "currency": "USD",
                                                             "SHOP_RECONCILE_AUTO": auto},
            recovered_from_ledger=12, recovered_from_unique_runs=12,
            delivery_counts=dict(planned=216, attempts=216, handler_records=216,
                                 accepted_events=108, exact_duplicates=108),
            checkpoints=dict(final=snapshot, manual_1=snapshot, manual_2=snapshot, webhooks_only=dict(
                api_balance_cents=10800, db_movements=108, sources={"webhook": 108})),
            queue_end=dict(events=queue, payments=queue, running_runs=[]),
            reconciliation_runs=[dict(run_id="r1", trigger="timer" if auto else "manual",
                                      duration_ms=2, recovered=12, status="success"),
                                 dict(run_id="r2", trigger="timer" if auto else "manual",
                                      duration_ms=1, recovered=0, status="success")],
            manual_triggers=[] if auto else [{"run_id": "r1"}, {"run_id": "r2"}],
            burst_overlap=[{"run_id": "r1", "overlap_ns": 10}] if auto else [],
            phases=[],
        ))
        for name, count, clients in (("initial", 10, 1), ("burst", 100, 20), ("final", 10, 1)):
            duplicates = count * 9 // 10
            queues = {k: dict(max_count=1, max_oldest_age_seconds=1, end=queue)
                      for k in ("events", "payments")}
            runs[-1]["phases"].append(dict(
                name=name, planned_payments=count, completed_at_mock=count, clients=clients, peak_clients=clients,
                started_at=START, finished_at=END, payments=[{}] * count, command_seconds=1,
                payments_per_second=count, event_duplicates={"count": duplicates},
                credits_by_source={"webhook": duplicates, "reconciliation": count - duplicates},
                errors_by_channel_and_reason={}, webhook_response=dict(n=2 * duplicates, p95_ms=1, max_ms=2),
                webhook_availability=dict(n=duplicates, p95_ms=3, max_ms=4), queue_summary=queues,
            ))
    return dict(schema_version=1, criterion="AC09", passed=True, runs=runs)


def race_output():
    for i in range(1, 101):
        yield f"AC06 {i}/100"
        yield f"payment_id={uuid.uuid4()}"
        for code in (200, 409):
            yield f"{uuid.uuid4()} {uuid.uuid4()} {START} {END} {code}"


class AcceptanceTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.directory = Path(work.name)
        (self.directory / "checks").mkdir()
        (self.directory / "evidence").mkdir()

    def artifact(self, data):
        file = self.directory / "data.json"
        save_json(file, data)
        return file

    def test_plan_covers_all_cases_once_per_command(self):
        expected = {f"AC{i:02}" for i in range(1, 19)} - {"AC12", "AC13"}
        self.assertEqual(len(STEPS), len(PLAN))
        self.assertEqual(len({step.command for step in PLAN}), len(PLAN))
        self.assertEqual(CASES.keys(), expected)
        self.assertEqual({key for step in PLAN for key in step.checks}, expected)
        self.assertEqual([step.id for step in PLAN if step.parser == "sidecar" and "AC14" in step.checks],
                         ["topups", "reconciliation"])
        self.assertEqual(PLAN[-1].command[-4:], ("--profile", "both", "--output", "{artifact}"))

    def test_sanitized_child_environment(self):
        env = isolated_environment({
            "COMPOSE_PROJECT_NAME": "existing", "SHOP_PORT": "8888", "MOCK_TEST_TOKEN": "private",
            "AC_EVIDENCE_FILE": "/existing.json", "PGPASSWORD": "private", "MAKEFLAGS": "-j10",
            "PYTHONOPTIMIZE": "2", "UI_SCREENSHOTS": "/existing-dir",
            "PATH": "/bin", "NODE_PATH": "/playwright",
        })
        self.assertEqual(env["SHOP_PORT"], "0")
        self.assertEqual(env["MOCK_PORT"], "0")
        self.assertEqual(env["NODE_PATH"], "/playwright")
        self.assertEqual(set(env), {"PATH", "NODE_PATH", "SHOP_PORT", "MOCK_PORT",
                                    "SHOP_RECONCILE_AUTO", "NO_COLOR", "PYTHONUTF8", "PYTHONUNBUFFERED"})

    def test_sidecar_is_required_once_per_criterion(self):
        step = STEPS["reconciliation"]
        valid = scenario(*step.checks)
        for label, change in (
            ("missing", lambda d: d["cases"].pop()),
            ("duplicate", lambda d: d["cases"].append(d["cases"][0])),
            ("empty actual", lambda d: d["cases"][0].update(actual="  ")),
            ("wrong schema", lambda d: d.update(version=True)),
            ("unexpected id", lambda d: d["cases"][0].update(id="AC12")),
        ):
            with self.subTest(label=label):
                data = copy.deepcopy(valid)
                change(data)
                found, _, errors = confirmed(step, "", self.artifact(data), SOURCE)
                self.assertFalse(found)
                self.assertTrue(errors)
        found, facts, errors = confirmed(step, "", self.artifact(valid), SOURCE)
        self.assertEqual(found, set(step.checks))
        self.assertEqual(facts["cases"]["AC03"]["evidence"]["credits"], 1)
        self.assertEqual(errors, [])

    def test_missing_ledger_privilege_check(self):
        step = STEPS["reconciliation"]
        data = scenario(*step.checks)
        next(c for c in data["cases"] if c["id"] == "AC04")["evidence"].pop("denied_ledger_changes")
        found, _, _ = confirmed(step, "", self.artifact(data), SOURCE)
        self.assertNotIn("AC04", found)

    def test_missing_payment_ids(self):
        step = STEPS["payments"]
        lines = list(race_output())
        lines.pop(1)
        found, _, _ = confirmed(step, "\n".join([*lines, PAY_RACE]), None, SOURCE)
        self.assertNotIn("100 пар запросов", found)
        step = STEPS["latency"]
        line = f"AC01 event_id={uuid.uuid4()} HTTP 202 за 1.000000 мс, средства за 2.000000 мс"
        self.assertNotIn("замеры AC01", confirmed(step, line + "\n" + LATENCY_FINAL, None, SOURCE)[0])

    def test_sidecar_negative_record(self):
        step = STEPS["reconciliation"]
        data = scenario(*step.checks)
        data["cases"][0]["passed"] = False
        found, facts, errors = confirmed(step, "", self.artifact(data), SOURCE)
        self.assertNotIn("AC03", found)
        self.assertIn("AC14", found)
        self.assertFalse(facts["cases"]["AC03"]["passed"])
        self.assertEqual(errors, [])

    def test_sidecar_missing_or_broken(self):
        step = STEPS["topups"]
        path = self.directory / "missing.json"
        for output in (None, "not json", '{"version": 1, "version": 1, "cases": []}'):
            with self.subTest(output=output):
                if output:
                    path.write_text(output)
                found, _, errors = confirmed(step, "", path, SOURCE)
                self.assertFalse(found)
                self.assertEqual(errors, ["scenario_file_missing_or_invalid"])

    def test_sidecar_nonzero_does_not_pass_and_keeps_diagnostics(self):
        step = STEPS["topups"]
        item = initial_step(step)

        def fake_run(argv, root, env, timeout):
            path = Path(env["AC_EVIDENCE_FILE"])
            self.assertTrue(path.is_absolute())
            self.assertFalse(path.exists())
            save_json(path, scenario("AC02", "AC11", "AC14", "AC16"))
            return Process(1, output="AssertionError: password=must_not_leak")

        apply_result(step, item, self.directory, self.directory, {}, SOURCE, run=fake_run)
        self.assertEqual(item["status"], "failed")
        self.assertEqual(item["checks"]["AC02"]["observed"], ["AC02"])
        self.assertFalse(item["checks"]["AC02"]["passed"])
        self.assertEqual(item["diagnostics"], ["assertion_failed"])
        self.assertTrue(item["artifact_available"])
        self.assertNotIn("must_not_leak", json.dumps(item))

    def test_go_missing_skipped_and_duplicated_proofs(self):
        step = STEPS["payment-storage"]
        output = ("--- SKIP: TestPaymentStorageDifferentOrders (0.00s)\n"
                  "--- PASS: TestPaymentStorageSameOrder (0.01s)\n"
                  "--- PASS: TestPaymentStorageSameOrder (0.01s)\n"
                  "--- PASS: TestPaymentStorageRollback (0.01s)\n")
        found, facts, _ = confirmed(step, output, None, SOURCE)
        self.assertEqual(found, {"TestPaymentStorageRollback"})
        self.assertEqual(facts["required_tests"]["TestPaymentStorageDifferentOrders"], ["SKIP"])

    def test_node_todo_or_skip_do_not_count(self):
        step = STEPS["buyer-client"]
        name = step.checks["AC02"][0]
        output = f"ok 1 - {name}\n# tests 1\n# pass 1\n# fail 0\n# cancelled 0\n# skipped 0\n# todo 0\n"
        self.assertIn(name, confirmed(step, output, None, SOURCE)[0])
        self.assertFalse(confirmed(step, output.replace("# skipped 0", "# skipped 1"), None, SOURCE)[0])
        self.assertFalse(confirmed(step, output.replace(f"1 - {name}", f"1 - {name} # TODO"), None, SOURCE)[0])

    def test_latency_missing_or_over_target(self):
        step = STEPS["latency"]
        line = f"payment_id={uuid.uuid4()}\nAC01 event_id={uuid.uuid4()} HTTP 202 за 1.000000 мс, средства за 2000.000000 мс"
        self.assertIn("замеры AC01", confirmed(step, line + "\n" + LATENCY_FINAL, None, SOURCE)[0])
        self.assertNotIn("замеры AC01", confirmed(step, LATENCY_FINAL, None, SOURCE)[0])
        self.assertNotIn("замеры AC01", confirmed(step, line.replace("2000", "2001") + "\n" +
                                                 LATENCY_FINAL, None, SOURCE)[0])

    def test_ac06_requires_100_actual_overlapping_pairs(self):
        lines = list(race_output())
        step = STEPS["payments"]
        found, facts, _ = confirmed(step, "\n".join([*lines, PAY_RACE]), None, SOURCE)
        self.assertIn("100 пар запросов", found)
        self.assertEqual(facts["ac06"]["example"]["iteration"], 1)
        self.assertEqual(facts["ac06"]["observed_pairs"], 100)
        self.assertEqual(payment_races(lines[:-1])["invalid_or_missing_pairs"], 1)
        lines[2] = lines[2].replace(START, END)
        self.assertEqual(payment_races(lines)["invalid_or_missing_pairs"], 1)
        self.assertNotIn("100 пар запросов", confirmed(step, PAY_RACE, None, SOURCE)[0])

    def test_ac09_requires_both_profiles_and_complete_evidence(self):
        data = load_fixture()
        self.assertEqual(load_file(self.artifact(data), SOURCE)[0], {"оба профиля AC09"})
        for label, change in (
            ("missing manual", lambda d: d["runs"].pop(0)),
            ("duplicate profile", lambda d: d["runs"].append(d["runs"][1])),
            ("wrong revision", lambda d: d["runs"][1].update(revision={"commit": "b" * 40, "dirty": False})),
            ("no overlap", lambda d: d["runs"][1].update(burst_overlap=[])),
            ("missing latency", lambda d: d["runs"][1]["phases"][0].pop("webhook_response")),
            ("partial", lambda d: d["runs"][0].update(passed=False)),
            ("busy queue", lambda d: d["runs"][0]["queue_end"].update(events={"count": 1})),
        ):
            with self.subTest(label=label):
                altered = copy.deepcopy(data)
                change(altered)
                self.assertFalse(load_file(self.artifact(altered), SOURCE)[0])

    def test_reports_keep_partial_attempts_and_links(self):
        item = initial_step(STEPS["reconciliation"])
        item.update(status="failed", exit_code=1, started_at=START, finished_at=END, reason="timeout", seconds=900)
        report = dict(source=SOURCE, source_changed=False, started_at=START, finished_at=END,
                      environment=dict(system="Darwin", release="1", architecture="arm64", python="3.9",
                                       node=None, docker_engine=None, compose=None), steps=[item])
        save(self.directory, report, item)
        written = json.loads((self.directory / "protocol.json").read_text())
        self.assertFalse(written["passed"])
        self.assertEqual(len(written["cases"]), 16)
        page = (self.directory / "protocol.md").read_text()
        self.assertIn("Превышено время команды", page)
        self.assertIn("(checks/reconciliation.json)", page)
        self.assertNotIn("(evidence/reconciliation.json)", page)
        self.assertEqual(page, markdown(report))

    def test_complete_plan_and_missing_ac14_contribution(self):
        for missing in (False, True):
            with self.subTest(missing=missing):
                directory = ENTRY.new_output(self.directory / f"run-{missing}", ENTRY.ROOT, isolated_environment({}))
                invoked = []

                def fixture(step, report, root, output, env, revision):
                    def run(command, _root, child_env, _timeout):
                        invoked.append(step.id)
                        proofs = sorted({p for values in step.checks.values() for p in values})
                        lines = []
                        if step.parser == "sidecar":
                            ids = [p for p in proofs if p.startswith("AC")]
                            if missing and step.id == "reconciliation":
                                ids.remove("AC14")
                            save_json(Path(child_env["AC_EVIDENCE_FILE"]), scenario(*ids))
                        elif step.parser == "load":
                            save_json(Path(command[-1]), load_fixture())
                        elif step.parser == "go":
                            lines = [f"--- PASS: {p} (0.00s)" for p in proofs]
                        elif step.parser == "node":
                            lines = [f"ok {i} - {p}" for i, p in enumerate(proofs, 1)]
                            lines += [f"# tests {len(proofs)}", f"# pass {len(proofs)}",
                                      "# fail 0", "# cancelled 0", "# skipped 0", "# todo 0"]
                        elif step.parser == "latency":
                            lines = [LATENCY_FINAL, f"payment_id={uuid.uuid4()}",
                                     f"AC01 event_id={uuid.uuid4()} HTTP 202 за 1.000000 мс, "
                                     "средства за 2.000000 мс"]
                        elif step.parser == "payments":
                            lines = [*proofs, *race_output()]
                        elif step.parser == "browser":
                            lines = [*proofs, "Chrome 159.0.8154.113", *(f"payment_id={uuid.uuid4()}" for _ in range(4))]
                        elif step.parser == "unittest":
                            lines = ["Ran 10 tests in 0.001s", "OK"]
                        return Process(0, output="\n".join(lines))
                    return apply_result(step, report, root, output, env, revision, run=run)

                env_info = dict(system="Darwin", release="1", architecture="arm64", python="3.9", node="26",
                                docker_engine="29", compose="5")
                with patch.object(ENTRY, "apply_result", fixture), patch.object(ENTRY, "environment",
                     return_value=env_info), patch.object(ENTRY, "source_state", return_value=(SOURCE, b"")), \
                     patch("sys.stdout", new=io.StringIO()):
                    self.assertEqual(ENTRY.execute(ENTRY.ROOT, directory, {}, SOURCE, b""), int(missing))
                self.assertEqual(invoked, [step.id for step in PLAN])
                report = json.loads((directory / "protocol.json").read_text())
                cases = {case["id"]: case["status"] for case in report["cases"]}
                self.assertEqual(cases["AC14"], "failed" if missing else "passed")
                self.assertEqual(cases["AC09"], "passed")
                self.assertEqual(report["passed"], not missing)
                self.assertEqual((directory / "evidence/reconciliation.json").exists(), not missing)

    def test_output_must_be_new_and_outside_registered_worktrees(self):
        env = isolated_environment({})
        worktree = tempfile.TemporaryDirectory()
        self.addCleanup(worktree.cleanup)
        path = Path(worktree.name).resolve()
        with patch.object(ENTRY, "git", return_value=f"worktree {path}\0HEAD {SOURCE['commit']}\0\0".encode()):
            with self.assertRaises(ValueError):
                ENTRY.new_output(path / "bad", self.directory, env)
            with self.assertRaises(FileExistsError):
                ENTRY.new_output(self.directory / "evidence", self.directory / "root", env)
            valid = ENTRY.new_output(self.directory / "new", self.directory / "root", env)
            self.assertTrue((valid / "checks").is_dir())


if __name__ == "__main__":
    unittest.main()
