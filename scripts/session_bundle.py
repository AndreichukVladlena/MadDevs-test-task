"""Build a local, verified history bundle. Never include a raw export in the ZIP."""
import argparse
from collections import defaultdict
from datetime import datetime, timezone
from hashlib import sha256
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from zipfile import ZipFile, ZIP_DEFLATED

from session_mask import find_risks, mask_event
from session_verify import EVENT_FIELDS, parse_registry, verify_pair

BASE = Path(__file__).resolve().parents[1] / "ai-sessions"


def open_journal(path):
    if path.suffix == ".zst":
        try:
            from compression import zstd
        except ImportError:
            raise ValueError("Compressed Codex journals require Python 3.14+ with compression.zstd") from None
        return zstd.open(path, "rt", encoding="utf-8")
    return path.open(encoding="utf-8")


def inventory(home, registry):
    """Only read headers to find project sessions absent from the registry."""
    parts = defaultdict(list)
    for folder in ("sessions", "archived_sessions"):
        for path in (home / folder).rglob("rollout-*.jsonl*"):
            if not path.name.endswith((".jsonl", ".jsonl.zst")):
                continue
            with open_journal(path) as file:
                try:
                    header = json.loads(file.readline())
                    meta = header["payload"]
                except (KeyError, ValueError):
                    if any(uid in path.name for uid in registry):
                        raise ValueError("Malformed project journal header") from None
                    continue
            uid = meta.get("id")
            if uid not in registry:
                if "MadDevs-test-task" in Path(meta.get("cwd") or "").parts:
                    raise ValueError("Unregistered project session")
                continue
            if folder != "sessions":
                raise ValueError(f"{uid}: archived journal needs review")
            parts[uid].append((datetime.fromisoformat(header["timestamp"].replace("Z", "+00:00")), path))
    if parts.keys() != registry.keys():
        raise ValueError("Missing registered session")
    return {uid: [p for _, p in sorted(entries)] for uid, entries in parts.items()}


def check_source(raw, parts, live):
    """Independently match every selected source item, including the first and last."""
    closed = False
    with raw.open(encoding="utf-8") as file:
        for index, path in enumerate(parts, 1):
            with open_journal(path) as journal:
                next(journal)
                for number, line in enumerate(journal, 2):
                    event = json.loads(line)
                    data = event["payload"]
                    kind = data.get("type")
                    if event["type"] == "event_msg":
                        if kind in ("task_started", "task_complete", "turn_aborted"):
                            closed = kind != "task_started"
                        if kind != "turn_aborted":
                            continue
                    elif event["type"] == "response_item":
                        if kind in ("reasoning", "additional_tools", "configuration_update"):
                            continue
                        if kind == "message" and data.get("role") in ("system", "developer"):
                            continue
                        closed = False
                    else:
                        continue
                    if kind not in EVENT_FIELDS:
                        raise ValueError(f"Unknown source event in part {index}, line {number}")
                    fields = {k: data[k] for k in EVENT_FIELDS[kind] if k in data}
                    expected = dict(segment=index, line=number, type=kind, timestamp=event["timestamp"], **fields)
                    row = file.readline()
                    if not row or json.loads(row) != expected:
                        raise ValueError(f"Source differs in part {index}, line {number}")
        if file.readline():
            raise ValueError("Unexpected export tail")
    if not closed and not live:
        raise ValueError("Open turn requires an explicit snapshot")


def check_embedded_json(before, after, number):
    """Literal replacements must not corrupt serialized tool arguments or results."""
    if isinstance(before, dict) and isinstance(after, dict):
        for key in before.keys() & after.keys():
            check_embedded_json(before[key], after[key], number)
    elif isinstance(before, list) and isinstance(after, list):
        for left, right in zip(before, after):
            check_embedded_json(left, right, number)
    elif isinstance(before, str) and before != after and before.lstrip().startswith(("{", "[")):
        try:
            original = json.loads(before)
        except ValueError:
            return  # A log or code excerpt, not a JSON document.
        try:
            updated = json.loads(after)
        except (ValueError, TypeError):
            raise ValueError(f"line {number}: broken nested JSON") from None
        if type(original) is not type(updated):
            raise ValueError(f"line {number}: changed nested JSON type")


def sanitize(raw, masked, literals):
    changed = 0
    with raw.open(encoding="utf-8") as source, masked.open("x", encoding="utf-8") as dest:
        for number, line in enumerate(source, 1):
            event = json.loads(line)
            clean = mask_event(event, literal_replacements=literals)
            check_embedded_json(event, clean, number)
            risks = find_risks(clean, literal_replacements=literals)
            if risks:
                raise ValueError(f"line {number}: residual risk {', '.join(risks)}")
            changed += int(clean != event)
            dest.write(json.dumps(clean, ensure_ascii=False) + "\n")
    return changed


def process(uid, parts, tmp, home, live, literals):
    # The exporter always writes next to itself. Isolate both it and its private directory.
    run = subprocess.run([sys.executable, "-B", tmp / "export.py", uid],
                         env=dict(os.environ, CODEX_HOME=str(home)), capture_output=True)
    if run.returncode:
        raise ValueError("Export failed, check journal headers and event types")
    raw = tmp / "private" / f"{uid}-full.jsonl"
    check_source(raw, parts, live)
    masked = tmp / f"{uid}.jsonl"
    changed = sanitize(raw, masked, literals)
    stats = verify_pair(raw, masked)
    raw.unlink()
    if not stats["roles"].get("user") or not (
            stats["roles"].get("assistant") or stats["events"].get("agent_message")):
        raise ValueError("Missing user or assistant messages")
    pending = stats["unmatched_calls"]
    last = stats["last"]
    boundary = {key: last[key] for key in ("segment", "line")}
    if stats["unmatched_results"] or (pending and not (live and pending == [boundary])):
        raise ValueError("Unexplained unmatched tool event")
    return dict(stats, file=masked.name, sha256=sha256(masked.read_bytes()).hexdigest(),
                masked_rows=changed, journals=len(parts))


def verify_archive(path, manifest):
    with ZipFile(path) as archive:
        entries = manifest["sessions"]
        names = ["manifest.json", *(info["file"] for info in entries.values())]
        if sorted(archive.namelist()) != sorted(names) or archive.testzip() is not None:
            raise ValueError("Unexpected or corrupt ZIP entries")
        if json.loads(archive.read("manifest.json")) != manifest:
            raise ValueError("Manifest differs")
        for info in entries.values():
            if sha256(archive.read(info["file"])).hexdigest() != info["sha256"]:
                raise ValueError("Archive content differs from verified export")


def build(registry_path, home, output, snapshot, literals):
    registry = parse_registry(registry_path)
    if snapshot is not None and snapshot not in registry:
        raise ValueError("Snapshot ID absent from registry")
    if output.exists():
        raise FileExistsError("Choose a new output file")
    parts = inventory(home, registry)
    manifest = dict(version=1, snapshot=snapshot, sessions={})
    with tempfile.TemporaryDirectory(dir=output.parent) as name:
        tmp = Path(name)
        shutil.copyfile(BASE / "export.py", tmp / "export.py")
        # Process the active chat last, so the recorded boundary is as recent as possible.
        for uid in sorted(registry, key=lambda uid: uid == snapshot):
            try:
                info = process(uid, parts[uid], tmp, home, uid == snapshot, literals)
            except ValueError as exc:
                raise ValueError(f"{uid}: {exc}") from None
            if find_risks(registry[uid], literal_replacements=literals):
                raise ValueError("Review registry metadata")
            manifest["sessions"][uid] = dict(registry[uid], **info)
        manifest["created_at"] = datetime.now(timezone.utc).isoformat()
        temp = tmp / "bundle.zip"
        with ZipFile(temp, "x", compression=ZIP_DEFLATED) as archive:
            archive.writestr("manifest.json", json.dumps(manifest, ensure_ascii=False, indent=2) + "\n")
            for info in manifest["sessions"].values():
                archive.write(tmp / info["file"], info["file"])
        temp.chmod(0o600)
        verify_archive(temp, manifest)
        os.link(temp, output)  # Atomic, never overwrite a previous bundle.
    return manifest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--snapshot", help="UUID of the currently active chat (provisional archive)")
    parser.add_argument("--literals", type=Path, help="Local JSON object with additional text replacements")
    args = parser.parse_args()
    private = BASE / "private"
    private.mkdir(mode=0o700, exist_ok=True)
    if private.is_symlink() or private.stat().st_mode & 0o077:
        parser.error("Use a private directory with mode 0700")
    label = "snapshot" if args.snapshot else "history"
    output = private / f"{label}-{datetime.now(timezone.utc):%Y%m%dT%H%M%SZ}.zip"
    home = Path(os.environ.get("CODEX_HOME") or Path.home() / ".codex")
    literals = json.loads(args.literals.read_text(encoding="utf-8")) if args.literals else {}
    if not isinstance(literals, dict):
        parser.error("Expected a JSON object")
    try:
        manifest = build(BASE / "README.md", home, output, args.snapshot, literals)
    except ValueError as exc:
        parser.error(str(exc))
    info = manifest["sessions"].values()
    print(output.name, "sessions", len(info), "events", sum(x["rows"] for x in info),
          "pairs", sum(x["paired_calls"] for x in info), "snapshot", bool(args.snapshot))


if __name__ == "__main__":
    main()
