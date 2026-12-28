"""Export the conversation and tool activity of one local Codex session."""
import argparse
import json
import os
import tempfile
from collections import Counter
from datetime import datetime
from pathlib import Path
from uuid import UUID

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("thread", nargs="?", default=os.getenv("CODEX_THREAD_ID"), type=UUID)
parser.add_argument("--completed", action="store_true", help="stop at the last completed turn")
args = parser.parse_args()
if not args.thread:
    parser.error("Pass the thread UUID or set CODEX_THREAD_ID")
root = Path(os.getenv("CODEX_HOME") or Path.home() / ".codex")
# Codex can resume the same thread in a new rollout after an interrupted turn.
# Keep the old tail too: it records the attempt that was abandoned.
thread = str(args.thread)
sessions = root / "sessions"
sources = list(sessions.rglob(f"rollout-*-{thread}.jsonl"))
if len(sources) != 1:
    parser.error(f"Expected one initial journal, found {len(sources)}")
sources += list(sessions.rglob(f"rollout-*-{thread}_*.jsonl"))

fields = {
    "message": ("role", "phase", "content"),
    "agent_message": ("author", "recipient", "content"),
    "custom_tool_call": ("call_id", "namespace", "name", "input"),
    "function_call": ("call_id", "namespace", "name", "arguments"),
    "custom_tool_call_output": ("call_id", "namespace", "name", "output"),
    "function_call_output": ("call_id", "namespace", "name", "output"),
    "turn_aborted": ("reason", "turn_id"),
}


def instant(event):
    return datetime.fromisoformat(event["timestamp"].replace("Z", "+00:00"))


def first_timestamp(path):
    with path.open(encoding="utf-8") as source:
        header = json.loads(next(source))
    meta = header["payload"]
    if header["type"] != "session_meta" or meta["id"] != thread:
        parser.error("Session metadata mismatch")
    if path != sources[0]:
        suffix = path.stem.partition(f"-{thread}_")[2]
        try:
            continuation = UUID(suffix)
        except ValueError:
            parser.error("Invalid continuation UUID")
        if suffix != str(continuation):
            parser.error("Unexpected continuation filename")
        if (meta.get("history_base") or {}).get("thread_id") != thread:
            parser.error("Unverified continuation")
    return instant(header)


ordered = sorted(sources, key=first_timestamp)
if ordered[0] != sources[0]:
    parser.error("Continuation precedes the initial journal")
rows = []
completed = 0
last = None
for segment, path in enumerate(ordered, 1):
    with path.open(encoding="utf-8") as source:
        next(source)
        for number, line in enumerate(source, 2):
            event = json.loads(line)
            payload = event["payload"]
            kind = payload.get("type", "")
            if event["type"] == "event_msg" and kind == "task_complete":
                completed = len(rows)
            if event["type"] != "response_item" and not (
                    event["type"] == "event_msg" and kind == "turn_aborted"):
                continue
            if kind == "message" and payload["role"] not in ("user", "assistant"):
                continue
            if kind not in fields:
                if "call" in kind or ("tool" in kind and kind != "additional_tools"):
                    parser.error(f"Review unsupported tool event {kind} in segment {segment}, line {number}")
                continue
            current = instant(event)
            if last is not None and current < last:
                parser.error(f"Check chronological order in segment {segment}, line {number}")
            last = current
            row = {key: payload[key] for key in fields[kind] if key in payload}
            rows.append(dict(segment=segment, line=number, timestamp=event["timestamp"], type=kind, **row))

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
