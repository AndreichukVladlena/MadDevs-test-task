"""Проверки экспорта на синтетических журналах, без доступа к реальным чатам."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from uuid import uuid4


class ExportTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.script = self.root / "export.py"
        shutil.copyfile(Path(__file__).resolve().parents[1] / "ai-sessions/export.py", self.script)
        self.uid = str(uuid4())

    def segment(self, minute, events, continuation=False, thread=None):
        directory = self.root / "sessions"
        directory.mkdir(exist_ok=True)
        suffix = "_" + str(uuid4()) if continuation else ""
        name = f"rollout-2026-01-01T10-{minute:02}-00-{self.uid}{suffix}.jsonl"
        with (directory / name).open("w", encoding="utf-8") as file:
            meta = dict(id=thread or self.uid, creator_user_id="private")
            if continuation:
                meta["history_base"] = {"thread_id": self.uid}
            for i, (kind, payload) in enumerate([("session_meta", meta), *events]):
                row = dict(timestamp=f"2026-01-01T10:{minute:02}:{i:02}Z", type=kind, payload=payload)
                file.write(json.dumps(row) + "\n")

    def export(self, *args, failure=False):
        result = subprocess.run([sys.executable, "-B", self.script, self.uid, *args],
                                env=dict(os.environ, CODEX_HOME=str(self.root)), capture_output=True, text=True)
        if failure:
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse((self.root / "private").exists())
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        output = Path(result.stdout.splitlines()[0])
        self.assertEqual(output.stat().st_mode & 0o077, 0)
        data = output.read_text(encoding="utf-8")
        self.assertNotIn("private", data)
        return [json.loads(line) for line in data.splitlines()]

    def test_continuation_preserves_aborted_attempt_and_tool_pair(self):
        self.segment(2, [
            ("response_item", dict(type="function_call_output", call_id="a", output="ok")),
            ("response_item", dict(type="agent_message", author="agent", recipient="main", content=[])),
            ("response_item", dict(type="message", role="assistant", content=[])),
            ("event_msg", dict(type="task_complete")),
            ("response_item", dict(type="message", role="user", content=[])),
        ], continuation=True)
        self.segment(1, [
            ("response_item", dict(type="message", role="developer", content=["private"])),
            ("response_item", dict(type="message", role="user", content=[])),
            ("event_msg", dict(type="turn_aborted", reason="interrupted")),
            ("response_item", dict(type="function_call", namespace="mock", name="read", call_id="a", arguments="{}")),
        ])
        rows = self.export()
        self.assertEqual([r["type"] for r in rows], [
            "message", "turn_aborted", "function_call", "function_call_output", "agent_message", "message", "message"])
        self.assertEqual([r["segment"] for r in rows], [1, 1, 1, 2, 2, 2, 2])
        self.assertEqual(rows[2]["namespace"], "mock")
        self.assertEqual(rows[2]["call_id"], rows[3]["call_id"])
        self.assertEqual(self.export("--completed"), rows[:-1])

    def test_mismatched_continuation_fails_before_publication(self):
        self.segment(1, [("response_item", dict(type="message", role="user", content=[]))])
        self.segment(2, [], continuation=True, thread=str(uuid4()))
        self.export(failure=True)

    def test_wrong_parent_fails_before_publication(self):
        self.segment(1, [("response_item", dict(type="message", role="user", content=[]))])
        self.segment(2, [], continuation=True)
        part, = (self.root / "sessions").glob("*_*.jsonl")
        header = json.loads(part.read_text(encoding="utf-8"))
        header["payload"]["history_base"]["thread_id"] = str(uuid4())
        part.write_text(json.dumps(header) + "\n", encoding="utf-8")
        self.export(failure=True)

    def test_overlap_fails_before_publication(self):
        self.segment(1, [("response_item", dict(type="message", role="user", content=[]))] * 2)
        self.segment(1, [("response_item", dict(type="message", role="assistant", content=[]))], continuation=True)
        self.export(failure=True)

    def test_invalid_continuation_id_fails_before_publication(self):
        self.segment(1, [("response_item", dict(type="message", role="user", content=[]))])
        self.segment(2, [], continuation=True)
        part, = (self.root / "sessions").glob("*_*.jsonl")
        part.rename(part.with_name(part.stem.split("_")[0] + "_" + "-" * 36 + ".jsonl"))
        self.export(failure=True)

    def test_standalone_result_retains_tool_name(self):
        self.segment(1, [("response_item", dict(type="function_call_output",
                                               namespace="codex_app", name="create_thread", output="ok"))])
        row, = self.export()
        self.assertEqual(row.get("name"), "create_thread")
        self.assertNotIn("call_id", row)


if __name__ == "__main__":
    unittest.main()
