"""Export the conversation and tool activity of one local Codex session."""
import argparse
import json
import os
import tempfile
from collections import Counter
from pathlib import Path
from uuid import UUID

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("thread", nargs="?", default=os.getenv("CODEX_THREAD_ID"), type=UUID)
parser.add_argument("--completed", action="store_true", help="stop at the last completed turn")
args = parser.parse_args()
if not args.thread:
    parser.error("Pass the thread UUID or set CODEX_THREAD_ID")
root = Path(os.getenv("CODEX_HOME") or Path.home() / ".codex")
sources = list((root / "sessions").rglob(f"rollout-*-{args.thread}.jsonl"))
if len(sources) != 1:
    parser.error(f"Expected one local session, found {len(sources)}")

fields = {
    "message": ("role", "phase", "content"),
    "custom_tool_call": ("call_id", "name", "input"),
    "function_call": ("call_id", "name", "arguments"),
    "custom_tool_call_output": ("call_id", "output"),
    "function_call_output": ("call_id", "output"),
}
rows = []
completed = 0
with sources[0].open(encoding="utf-8") as source:
    header = json.loads(next(source))
    if header["type"] != "session_meta" or header["payload"]["id"] != str(args.thread):
        parser.error("Session metadata mismatch")
    for number, line in enumerate(source, 2):
        event = json.loads(line)
        payload = event["payload"]
        kind = payload.get("type", "")
        if event["type"] == "event_msg" and kind == "task_complete":
            completed = len(rows)
        if event["type"] != "response_item":
            continue
        if kind == "message" and payload["role"] not in ("user", "assistant"):
            continue
        if kind not in fields:
            if "call" in kind or "tool" in kind and kind != "additional_tools":
                parser.error(f"Review unsupported tool event {kind} on line {number}")
            continue
        row = {key: payload[key] for key in fields[kind] if key in payload}
        rows.append(dict(line=number, timestamp=event["timestamp"], type=kind, **row))

if args.completed:
    rows = rows[:completed]
if not rows:
    parser.error("No messages to export")
directory = Path(__file__).resolve().parent / "private"
directory.mkdir(mode=0o700, exist_ok=True)
suffix = "completed" if args.completed else "full"
target = directory / f"{args.thread}-{suffix}.jsonl"
with tempfile.NamedTemporaryFile(mode="w", dir=directory, encoding="utf-8", delete=False) as out:
    for row in rows:
        out.write(json.dumps(row, ensure_ascii=False) + "\n")
Path(out.name).replace(target)
print(target)
print(dict(Counter(row.get("role", row["type"]) for row in rows)))
