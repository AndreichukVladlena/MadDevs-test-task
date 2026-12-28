"""Integration with the real exporter, isolated from the local Codex home."""
import json
from pathlib import Path
import tempfile
import unittest
try:
    from compression import zstd
except ImportError:
    zstd = None

from uuid import uuid4
from zipfile import ZipFile

from session_bundle import build, verify_archive


class BundleTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.registry = self.root / "README.md"
        self.uid = str(uuid4())
        self.registry.write_text(
            "## Реестр\n| Сессия | Агент | Область работы |\n| --- | --- | --- |\n"
            f"| `{self.uid}` | Agent | Test |\n", encoding="utf-8")
        self.output = self.root / "history.zip"
        (self.root / "sessions").mkdir()
        self.journal = self.root / "sessions" / f"rollout-2026-01-01-{self.uid}.jsonl"
        self.append("session_meta", id=self.uid)
        self.append("response_item", type="message", role="user", content=["test"])
        self.append("response_item", type="function_call", name="run", call_id="abc", arguments="{}")

    def append(self, kind, **payload):
        with self.journal.open("a", encoding="utf-8") as file:
            file.write(json.dumps(dict(timestamp="2026-01-01T10:00:00Z", type=kind, payload=payload)) + "\n")

    def finish(self):
        self.append("response_item", type="function_call_output", call_id="abc", output="TOKEN=private-value")
        self.append("response_item", type="message", role="assistant", content=["done"])
        self.append("event_msg", type="task_complete")

    def build(self, active=None):
        return build(self.registry, self.root, self.output, active, {})

    def test_roundtrip_and_integrity(self):
        self.finish()
        manifest = self.build()
        self.assertEqual(manifest["sessions"][self.uid]["paired_calls"], 1)
        self.assertIsNone(manifest["snapshot"])
        with ZipFile(self.output) as z:
            self.assertEqual(set(z.namelist()), {"manifest.json", self.uid + ".jsonl"})
            data = z.read(self.uid + ".jsonl")
            self.assertNotIn(b"private-value", data)
            self.assertIn(b"REDACTED", data)
        self.assertEqual(self.output.stat().st_mode & 0o077, 0)
        with self.assertRaises(FileExistsError):
            self.build()
        with ZipFile(self.output, "w") as z:
            z.writestr("manifest.json", json.dumps(manifest))
            z.writestr(self.uid + ".jsonl", data + b"\n")
        with self.assertRaises(ValueError):
            verify_archive(self.output, manifest)

    @unittest.skipUnless(zstd, "requires compression.zstd")
    def test_compressed_start_and_continuation(self):
        self.finish()
        continuation = self.journal.with_name(f"{self.journal.stem}_{uuid4()}.jsonl.zst")
        events = [json.loads(row) for row in self.journal.read_text().splitlines()]
        header = dict(events[0], payload=dict(id=self.uid, history_base=dict(thread_id=self.uid)))
        with zstd.open(continuation, "wt", encoding="utf-8") as out:
            for event in [header, *events[3:]]:
                out.write(json.dumps(dict(event, timestamp="2026-01-01T10:01:00Z")) + "\n")
        packed = self.journal.with_suffix(".jsonl.zst")
        packed.write_bytes(zstd.compress(b"".join(self.journal.read_bytes().splitlines(True)[:3])))
        self.journal.unlink()
        info = self.build()["sessions"][self.uid]
        self.assertEqual((info["journals"], info["paired_calls"], info["rows"]), (2, 1, 4))

    @unittest.skipUnless(zstd, "requires compression.zstd")
    def test_duplicate_compressed_start_is_fatal(self):
        self.finish()
        packed = self.journal.with_suffix(".jsonl.zst")
        packed.write_bytes(zstd.compress(self.journal.read_bytes()))
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse(self.output.exists())

    @unittest.skipUnless(zstd, "requires compression.zstd")
    def test_duplicate_continuation_is_fatal(self):
        self.finish()
        continuation = self.journal.with_name(f"{self.journal.stem}_{uuid4()}.jsonl")
        events = [json.loads(row) for row in self.journal.read_text().splitlines()]
        header = dict(events[0], payload=dict(id=self.uid, history_base=dict(thread_id=self.uid)))
        with continuation.open("w", encoding="utf-8") as out:
            for event in [header, events[4], events[5]]:
                out.write(json.dumps(dict(event, timestamp="2026-01-01T10:01:00Z")) + "\n")
        continuation.with_suffix(".jsonl.zst").write_bytes(zstd.compress(continuation.read_bytes()))
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse(self.output.exists())

    def test_unmatched_call_only_allowed_at_active_boundary(self):
        self.append("response_item", type="message", role="assistant", content=["done"])
        with self.assertRaises(ValueError):
            self.build(self.uid)
        self.assertFalse(self.output.exists())

    def test_live_turn_needs_explicit_snapshot(self):
        self.append("response_item", type="message", role="assistant", content=["working"])
        self.append("response_item", type="function_call_output", call_id="abc", output="ok")
        with self.assertRaises(ValueError):
            self.build()
        self.append("response_item", type="custom_tool_call", call_id="c", name="local", input="read")
        result = self.build(self.uid)
        self.assertEqual(result["snapshot"], self.uid)
        self.assertEqual(result["sessions"][self.uid]["unmatched_calls"], [{"segment": 1, "line": 6}])

    def test_unresolved_risk_blocks_archive(self):
        self.append("response_item", type="function_call_output", call_id="abc",
                    output={"token": {"unexpected": "opaque"}})
        self.append("event_msg", type="task_complete")
        with self.assertRaisesRegex(ValueError, "structured_secret"):
            self.build()
        self.assertFalse(self.output.exists())

    def test_invalid_manual_replacement_cannot_break_json_arguments(self):
        self.finish()
        rows = [json.loads(row) for row in self.journal.read_text(encoding="utf-8").splitlines()]
        rows[2]["payload"]["arguments"] = json.dumps({"cmd": "example"})
        self.journal.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "nested JSON"):
            build(self.registry, self.root, self.output, None, {"example": '"'})

    def test_missing_registered_session_is_fatal(self):
        self.journal.unlink()
        with self.assertRaisesRegex(ValueError, "Missing registered"):
            self.build()
        self.assertFalse(self.output.exists())

    def test_unknown_session_cannot_be_silently_skipped(self):
        self.finish()
        unknown = self.journal.with_name(f"rollout-2026-01-01-{uuid4()}.jsonl")
        unknown.write_text(json.dumps({"type": "session_meta", "payload": {
            "id": str(uuid4()), "cwd": "/tmp/MadDevs-test-task"}}) + "\n", encoding="utf-8")
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse(self.output.exists())


if __name__ == "__main__":
    unittest.main()
