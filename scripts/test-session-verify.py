"""Tests for the registry and export comparison using synthetic inputs only."""

import copy
import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from session_verify import parse_registry, verify_pair


THREAD = "00000000-0000-4000-8000-000000000001"
OTHER_THREAD = "00000000-0000-4000-8000-000000000002"
MARKER = "synthetic-sensitive-text"
HEADER = [
    "# История",
    "## Реестр",
    "",
    "| Сессия | Агент | Область работы |",
    "| --- | --- | --- |",
]


def event(line, kind="message", segment=1, timestamp="2026-01-01T10:00:00Z", **fields):
    return dict(segment=segment, line=line, timestamp=timestamp, type=kind, **fields)


def message(line, role="user", text=MARKER, **fields):
    return event(line, role=role, content=[{"type": "input_text", "text": text}], **fields)


class RegistryTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.path = Path(temp.name) / "registry.md"

    def write(self, *rows):
        self.path.write_text("\n".join([*HEADER, *rows]) + "\n", encoding="utf-8")

    def test_reads_registry_only_and_unescapes_cells(self):
        self.write(f"| `{THREAD}` | Codex, основной | Сборка |",
                   rf"| {OTHER_THREAD} | Agent | Проверка A \| B |",
                   "", "## Другое", "| unrelated | table | row |")
        self.assertEqual(parse_registry(self.path), {
            THREAD: {"agent": "Codex, основной", "scope": "Сборка"},
            OTHER_THREAD: {"agent": "Agent", "scope": "Проверка A | B"},
        })

    def test_rejects_bad_rows_without_echoing_content(self):
        valid = f"| `{THREAD}` | Agent | {MARKER} |"
        for rows, line, reason in [
            ([], 5, "missing registry entries"),
            ([valid, valid], 7, "duplicate session UUID"),
            ([valid, "", f"| {OTHER_THREAD} | Agent | Work |"], 8, "unexpected row after table"),
            ([f"| {MARKER} | Agent | Work |"], 6, "invalid session UUID"),
            ([f"| {THREAD} | | {MARKER} |"], 6, "expected UUID, agent, and scope"),
            ([f"| {THREAD} | Agent | {MARKER} | extra |"], 6, "expected UUID, agent, and scope"),
        ]:
            with self.subTest(line=line, reason=reason):
                self.write(*rows)
                with self.assertRaisesRegex(ValueError, f"^registry, line {line}: {reason}$"):
                    parse_registry(self.path)

    def test_requires_table_separator(self):
        self.path.write_text("\n".join([*HEADER[:-1], MARKER]), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "^registry, line 5: invalid table separator$"):
            parse_registry(self.path)


class VerifyPairTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.raw = root / f"{MARKER}-raw.jsonl"
        self.masked = root / "masked.jsonl"

    def write(self, path, rows):
        path.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")

    def verify(self, rows, masked=None):
        self.write(self.raw, rows)
        self.write(self.masked, rows if masked is None else masked)
        return verify_pair(self.raw, self.masked)

    def test_preserves_attempts_parallel_calls_and_named_results(self):
        rows = [
            message(4),
            event(5, "function_call", call_id="a", name="run", arguments=MARKER),
            event(6, "custom_tool_call", call_id="b", name="check", input=MARKER),
            event(7, "custom_tool_call_output", call_id="b", output={"text": MARKER, "ok": False}),
            event(9, "function_call", call_id="pending", name="run", arguments=MARKER),
            event(11, "turn_aborted", turn_id="t1", reason="interrupted"),
            event(2, "function_call_output", segment=3, call_id="a", output=MARKER),
            event(3, "function_call_output", segment=3, name="create_thread",
                  namespace="codex_app", output=MARKER),
            event(4, "custom_tool_call_output", segment=3, call_id=None, name="opaque", output=""),
            event(5, "function_call_output", segment=3, call_id="orphan", output=MARKER),
            event(6, "agent_message", segment=3, author="agent", recipient="main", content=MARKER),
            message(7, "assistant", segment=3, phase="final"),
            message(9, segment=3),
            event(10, "function_call", segment=3, call_id="another", name="run", arguments=MARKER),
        ]
        masked = json.loads(json.dumps(rows).replace(MARKER, "[masked]"))
        stats = self.verify(rows, masked)
        self.assertEqual(stats["rows"], 14)
        self.assertEqual(stats["segments"], 2)
        self.assertEqual(stats["roles"], {"user": 2, "assistant": 1})
        self.assertEqual(stats["first"], dict(segment=1, line=4, timestamp=rows[0]["timestamp"],
                                              type="message"))
        self.assertEqual(stats["last"], dict(segment=3, line=10, timestamp=rows[-1]["timestamp"],
                                             type="function_call"))
        self.assertEqual(stats["paired_calls"], 2)
        self.assertEqual(stats["aborted_turns"], [{"segment": 1, "line": 11}])
        self.assertEqual(stats["unmatched_calls"], [{"segment": 1, "line": 9}, {"segment": 3, "line": 10}])
        self.assertEqual(stats["standalone_results"], [{"segment": 3, "line": 3}, {"segment": 3, "line": 4}])
        self.assertEqual(stats["unmatched_results"], [{"segment": 3, "line": 5}])
        self.assertEqual(stats["events"]["custom_tool_call_output"], 2)
        self.assertEqual(stats["nonempty"]["custom_tool_call_output"], 1)
        self.assertEqual(stats["nonempty"]["message"], 3)
        self.assertNotIn(MARKER, json.dumps(stats))
        self.assertNotIn("create_thread", json.dumps(stats))

    def test_result_before_call_does_not_close_later_attempt(self):
        stats = self.verify([
            event(7, "function_call_output", call_id="reused", output=MARKER),
            event(8, "function_call", call_id="reused", name="run", arguments="{}"),
            event(9, "function_call", call_id="reused", name="run", arguments="{}"),
            event(10, "function_call_output", call_id="reused", output=MARKER),
        ])
        self.assertEqual(stats["paired_calls"], 1)
        self.assertEqual(stats["unmatched_calls"], [{"segment": 1, "line": 9}])
        self.assertEqual(stats["unmatched_results"], [{"segment": 1, "line": 7}])

    def test_accepts_real_exporter_shape_from_a_synthetic_journal(self):
        root = self.raw.parent
        exporter = root / "export.py"
        shutil.copyfile(Path(__file__).resolve().parents[1] / "ai-sessions/export.py", exporter)
        journal = root / "sessions" / f"rollout-2026-01-01T10-00-00-{THREAD}.jsonl"
        journal.parent.mkdir()
        payloads = [
            ("session_meta", {"id": THREAD}),
            ("response_item", {"type": "message", "role": "developer", "content": []}),
            ("response_item", {"type": "message", "role": "user", "content": [MARKER]}),
            ("response_item", {"type": "function_call", "call_id": "pending", "name": "run",
                               "arguments": MARKER}),
            ("event_msg", {"type": "turn_aborted", "reason": "interrupted"}),
        ]
        self.write(journal, [
            {"timestamp": f"2026-01-01T10:00:{second:02}Z", "type": kind, "payload": payload}
            for second, (kind, payload) in enumerate(payloads)
        ])
        run = subprocess.run([sys.executable, "-B", str(exporter), THREAD],
                             env={"CODEX_HOME": str(root)}, capture_output=True, text=True)
        self.assertEqual(run.returncode, 0, run.stderr)
        raw = root / "private" / f"{THREAD}-full.jsonl"
        self.masked.write_text(raw.read_text(encoding="utf-8").replace(MARKER, "[masked]"),
                               encoding="utf-8")
        stats = verify_pair(raw, self.masked)
        self.assertEqual(stats["rows"], 3)
        self.assertEqual(stats["first"]["line"], 3)
        self.assertEqual(stats["last"]["type"], "turn_aborted")
        self.assertEqual(stats["unmatched_calls"], [{"segment": 1, "line": 4}])

    def test_rejects_missing_or_inserted_boundary_events(self):
        rows = [message(4), message(5, "assistant")]
        for masked, error in [
            (rows[1:], "line 1: event metadata differs"),
            (rows[:-1], "line 2: missing masked event"),
            ([*rows, message(6)], "line 3: extra masked event"),
            ([], "line 1: missing masked event"),
        ]:
            with self.subTest(error=error):
                with self.assertRaisesRegex(ValueError, f"^pair, {error}$"):
                    self.verify(rows, masked)
        with self.assertRaisesRegex(ValueError, "^pair, line 1: empty session$"):
            self.verify([])

    def test_rejects_changed_roles_identifiers_and_event_types(self):
        records = [
            (message(2), {"role": "assistant"}),
            (message(2, phase="commentary"), {"phase": "final"}),
            (message(2), {"timestamp": "2026-01-01T10:00:00.0Z"}),
            (event(2, "agent_message", author="agent", recipient="main", content=MARKER),
             {"recipient": "other"}),
            (event(2, "function_call", name="run", call_id="a", arguments="{}"), {"call_id": "b"}),
            (event(2, "custom_tool_call_output", name="run", namespace="mock", output=MARKER),
             {"namespace": "other"}),
            (event(2, "function_call_output", call_id="a", output=MARKER), {"type": "custom_tool_call_output"}),
            (event(2, "turn_aborted", turn_id="t1", reason="interrupted"), {"turn_id": "t2"}),
        ]
        for raw, changes in records:
            with self.subTest(changes=changes):
                with self.assertRaisesRegex(ValueError, "^pair, line 1: event metadata differs$"):
                    self.verify([raw], [dict(raw, **changes)])

    def test_rejects_disappearing_payload_parts(self):
        raw = message(2)
        for replacement in [[], [{"type": "input_text", "text": " "}], [{"type": "input_text"}]]:
            with self.subTest(replacement=replacement):
                with self.assertRaisesRegex(ValueError, "^pair, line 1: payload structure or presence differs$"):
                    self.verify([raw], [dict(raw, content=replacement)])
        changed = copy.deepcopy(raw)
        changed["content"][0]["type"] = "output_text"
        with self.assertRaisesRegex(ValueError, "^pair, line 1: message content type differs$"):
            self.verify([raw], [changed])
        with self.assertRaisesRegex(ValueError, "^masked, line 1: missing event payload$"):
            self.verify([raw], [event(2, role="user")])

    def test_rejects_blank_tool_payload_substitutions(self):
        for kind, field in [
            ("function_call", "arguments"), ("custom_tool_call", "input"),
            ("function_call_output", "output"), ("custom_tool_call_output", "output"),
        ]:
            with self.subTest(kind=kind):
                raw = event(2, kind, call_id="a", name="run", **{field: MARKER})
                with self.assertRaisesRegex(ValueError, "^pair, line 1: payload structure or presence differs$"):
                    self.verify([raw], [dict(raw, **{field: ""})])

    def test_validates_coordinates_and_absolute_timestamp_order(self):
        first = message(9, timestamp="2026-01-01T10:00:00.000000002Z")
        second = message(3, segment=2, timestamp="2026-01-01T08:00:00.000000002-02:00")
        self.assertEqual(self.verify([first, second])["rows"], 2)
        for invalid, reason in [
            (first, "source coordinates out of order"),
            (dict(first, line=8), "source coordinates out of order"),
            (dict(second, timestamp="2026-01-01T10:00:00.000000001Z"), "timestamp out of order"),
        ]:
            with self.subTest(reason=reason):
                with self.assertRaisesRegex(ValueError, f"^pair, line 2: {reason}$"):
                    self.verify([first, invalid])

    def test_rejects_invalid_events_with_safe_reasons(self):
        raw = message(2)
        for row, reason in [
            (dict(raw, segment=True), "invalid source coordinates"),
            (dict(raw, line=1), "invalid source coordinates"),
            (dict(raw, timestamp=MARKER), "invalid timestamp"),
            (dict(raw, timestamp="2026-02-30T10:00:00Z"), "invalid timestamp"),
            (dict(raw, role=MARKER), "invalid message role"),
            (dict(raw, type=MARKER), "unsupported event type"),
            (dict(raw, unexpected=MARKER), "unexpected event fields"),
            (event(2, "function_call", name=MARKER, arguments=MARKER), "tool call requires an ID and name"),
        ]:
            with self.subTest(reason=reason):
                with self.assertRaisesRegex(ValueError, f"^raw, line 1: {reason}$"):
                    self.verify([row])

    def test_invalid_input_files_report_physical_line_without_details(self):
        first = (json.dumps(message(2)) + "\n").encode()
        self.write(self.raw, [message(2), message(4)])
        for tail, reason in [
            (MARKER.encode(), "invalid JSON object"),
            (b"", "missing masked event"),
            (b"\n", "invalid JSON object"),
            (b'{"type":"message","type":"message"}', "invalid JSON object"),
            (b'{"content":NaN}', "invalid JSON object"),
            (b"[]", "expected a JSON object"),
            (b"\xff", "invalid UTF-8"),
        ]:
            with self.subTest(tail=tail):
                self.masked.write_bytes(first + tail)
                source = "pair" if not tail else "masked"
                with self.assertRaisesRegex(ValueError, f"^{source}, line 2: {reason}$"):
                    verify_pair(self.raw, self.masked)
        self.raw.unlink()
        with self.assertRaisesRegex(ValueError, "^raw, line 1: unable to read input$"):
            verify_pair(self.raw, self.masked)


if __name__ == "__main__":
    unittest.main()
