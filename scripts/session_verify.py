"""Verify stage 13 session exports without including payloads in diagnostics."""

import json
import re
from collections import Counter, defaultdict, deque
from datetime import datetime
from decimal import Decimal, InvalidOperation
from itertools import zip_longest
from pathlib import Path
from uuid import UUID


BASE_FIELDS = {"segment", "line", "timestamp", "type"}
CALL_FIELDS = {"function_call": "arguments", "custom_tool_call": "input"}
RESULT_TYPES = {"function_call_output", "custom_tool_call_output"}
TOOL_FIELDS = {"call_id", "namespace", "name"}
EVENT_FIELDS = {
    "message": {"role", "phase", "content"},
    "agent_message": {"author", "recipient", "content"},
    "turn_aborted": {"reason", "turn_id"},
    **{kind: TOOL_FIELDS | {field} for kind, field in CALL_FIELDS.items()},
    **{kind: TOOL_FIELDS | {"output"} for kind in RESULT_TYPES},
}
PAYLOAD_FIELDS = {
    "message": "content",
    "agent_message": "content",
    **CALL_FIELDS,
    **{kind: "output" for kind in RESULT_TYPES},
}
TIMESTAMP = re.compile(
    r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})"
    r"(?:\.([0-9]+))?(Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])"
)


def _error(source, number, reason):
    return ValueError(f"{source}, line {number}: {reason}")


def _lines(path, source):
    number = 1
    try:
        # Decode one line at a time so a bad byte is reported at its own line.
        with path.open("rb") as file:
            for data in file:
                try:
                    yield data.decode("utf-8").rstrip("\r\n")
                except UnicodeDecodeError:
                    raise _error(source, number, "invalid UTF-8") from None
                number += 1
    except OSError:
        raise _error(source, number, "unable to read input") from None


def _cells(text):
    if not text.startswith("|") or not text.endswith("|"):
        return []
    return [cell.strip().replace(r"\|", "|")
            for cell in re.split(r"(?<!\\)\|", text[1:-1])]


def parse_registry(path: Path) -> dict[str, dict[str, str]]:
    """Read the three-column Реестр table, keyed by canonical UUID strings."""
    registry = {}
    heading = False
    table_row = 0
    table_closed = False
    number = 0
    for number, line in enumerate(_lines(path, "registry"), 1):
        line = line.strip()
        if line == "## Реестр":
            if heading:
                raise _error("registry", number, "duplicate registry section")
            heading = True
            continue
        if not heading:
            continue
        if line.startswith("#"):
            break
        if not line:
            if table_row >= 2:
                table_closed = True
            continue
        if table_closed:
            if line.startswith("|"):
                raise _error("registry", number, "unexpected row after table")
            continue
        cells = _cells(line)
        if table_row == 0:
            if cells != ["Сессия", "Агент", "Область работы"]:
                raise _error("registry", number, "invalid table header")
        elif table_row == 1:
            if len(cells) != 3 or not all(re.fullmatch(r":?-{3,}:?", cell) for cell in cells):
                raise _error("registry", number, "invalid table separator")
        else:
            if len(cells) != 3 or not all(cells):
                raise _error("registry", number, "expected UUID, agent, and scope")
            thread, agent, scope = cells
            if thread.startswith("`") and thread.endswith("`"):
                thread = thread[1:-1]
            try:
                canonical = str(UUID(thread))
            except ValueError:
                raise _error("registry", number, "invalid session UUID") from None
            if thread != canonical:
                raise _error("registry", number, "expected canonical session UUID")
            if thread in registry:
                raise _error("registry", number, "duplicate session UUID")
            registry[thread] = {"agent": agent, "scope": scope}
        table_row += 1
    if not registry:
        raise _error("registry", max(number, 1), "missing registry entries")
    return registry


def _unique_keys(items):
    result = {}
    for key, value in items:
        if key in result:
            raise ValueError
        result[key] = value
    return result


def _invalid_constant(_):
    raise ValueError


def _load_row(text, source, number):
    try:
        row = json.loads(text, object_pairs_hook=_unique_keys, parse_constant=_invalid_constant,
                         parse_float=Decimal)
    except (ValueError, InvalidOperation, RecursionError):
        raise _error(source, number, "invalid JSON object") from None

    if not isinstance(row, dict):
        raise _error(source, number, "expected a JSON object")
    kind = row.get("type")
    if not isinstance(kind, str) or kind not in EVENT_FIELDS:
        raise _error(source, number, "unsupported event type")
    if not BASE_FIELDS <= row.keys() or row.keys() - BASE_FIELDS - EVENT_FIELDS[kind]:
        raise _error(source, number, "unexpected event fields")
    if (type(row["segment"]) is not int or row["segment"] < 1
            or type(row["line"]) is not int or row["line"] < 2):
        raise _error(source, number, "invalid source coordinates")

    timestamp = row["timestamp"]
    match = TIMESTAMP.fullmatch(timestamp) if isinstance(timestamp, str) else None
    if match is None:
        raise _error(source, number, "invalid timestamp")
    base, fraction, zone = match.groups()
    try:
        second = datetime.fromisoformat(base + ("+00:00" if zone == "Z" else zone))
    except ValueError:
        raise _error(source, number, "invalid timestamp") from None
    instant = (second, (fraction or "").rstrip("0"))

    required_payload = PAYLOAD_FIELDS.get(kind)
    if required_payload is not None and required_payload not in row:
        raise _error(source, number, "missing event payload")
    if kind == "message" and row.get("role") not in ("user", "assistant"):
        raise _error(source, number, "invalid message role")
    for field in EVENT_FIELDS[kind] - {"role", "reason", required_payload}:
        value = row.get(field)
        if value is not None and not isinstance(value, str):
            raise _error(source, number, "invalid event identifier")
    if kind in CALL_FIELDS and not (_nonempty(row.get("call_id")) and _nonempty(row.get("name"))):
        raise _error(source, number, "tool call requires an ID and name")
    return row, instant


def _nonempty(value):
    if isinstance(value, str):
        return bool(value.strip())
    if isinstance(value, list):
        return any(_nonempty(item) for item in value)
    if isinstance(value, dict):
        return any(_nonempty(item) for item in value.values())
    return value is not None


def _same_payload(raw, masked):
    if type(raw) is not type(masked):
        return False
    if isinstance(raw, str):
        return _nonempty(raw) == _nonempty(masked)
    if isinstance(raw, list):
        return len(raw) == len(masked) and all(
            _same_payload(left, right) for left, right in zip(raw, masked)
        )
    if isinstance(raw, dict):
        return raw.keys() == masked.keys() and all(
            _same_payload(value, masked[key]) for key, value in raw.items()
        )
    return raw == masked


def _same_content_types(raw, masked):
    if isinstance(raw, list):
        return all(
            left.get("type") == right.get("type")
            for left, right in zip(raw, masked) if isinstance(left, dict)
        )
    return not isinstance(raw, dict) or raw.get("type") == masked.get("type")


def _compare(raw, masked, number):
    if raw.keys() != masked.keys():
        raise _error("pair", number, "event fields differ")
    for field, value in raw.items():
        other = masked[field]
        if field in {PAYLOAD_FIELDS.get(raw["type"]), "reason"}:
            if not _same_payload(value, other):
                raise _error("pair", number, "payload structure or presence differs")
            if field == "content" and not _same_content_types(value, other):
                raise _error("pair", number, "message content type differs")
        elif value != other:
            raise _error("pair", number, "event metadata differs")


def _position(row):
    return {"segment": row["segment"], "line": row["line"]}


def _boundary(row):
    return {field: row[field] for field in ("segment", "line", "timestamp", "type")}


def verify_pair(raw_path: Path, masked_path: Path) -> dict:
    """Compare two exports in order and return JSON-serializable manifest data.

    Counts distinguish event types, message roles, and nonempty payloads per type.
    Source coordinates identify anomalies and standalone results. An unmatched
    result with an ID is reported even if a call with that ID appears later.
    Empty payloads already present in the source are retained in the counts.
    """
    raw_lines = _lines(raw_path, "raw")
    masked_lines = _lines(masked_path, "masked")
    events = Counter()
    roles = Counter()
    nonempty = Counter()
    pending = defaultdict(deque)
    unmatched_results = []
    standalone_results = []
    aborted_turns = []
    first = last = previous = None
    segments = paired_calls = rows = 0

    try:
        for number, (raw_line, masked_line) in enumerate(zip_longest(raw_lines, masked_lines), 1):
            if raw_line is None:
                raise _error("pair", number, "extra masked event")
            if masked_line is None:
                raise _error("pair", number, "missing masked event")
            raw, instant = _load_row(raw_line, "raw", number)
            masked, _ = _load_row(masked_line, "masked", number)
            try:
                _compare(raw, masked, number)
            except RecursionError:
                raise _error("pair", number, "event nesting is too deep") from None
            position = (raw["segment"], raw["line"])
            if previous is not None:
                if position <= previous:
                    raise _error("pair", number, "source coordinates out of order")
                if instant < last_instant:
                    raise _error("pair", number, "timestamp out of order")
            if previous is None or position[0] != previous[0]:
                segments += 1
            previous, last_instant = position, instant

            rows += 1
            last = _boundary(raw)
            if first is None:
                first = last
            kind = raw["type"]
            events[kind] += 1
            if kind == "message":
                roles[raw["role"]] += 1
            if kind in PAYLOAD_FIELDS:
                try:
                    nonempty[kind] += int(_nonempty(raw[PAYLOAD_FIELDS[kind]]))
                except RecursionError:
                    raise _error("raw", number, "event nesting is too deep") from None
            if kind in CALL_FIELDS:
                pending[raw["call_id"]].append(_position(raw))
            elif kind in RESULT_TYPES:
                call_id = raw.get("call_id")
                if not _nonempty(call_id) and _nonempty(raw.get("name")):
                    standalone_results.append(_position(raw))
                elif call_id in pending:
                    calls = pending[call_id]
                    calls.popleft()
                    paired_calls += 1
                    if not calls:
                        del pending[call_id]
                else:
                    unmatched_results.append(_position(raw))
            elif kind == "turn_aborted":
                aborted_turns.append(_position(raw))
    finally:
        raw_lines.close()
        masked_lines.close()

    if not rows:
        raise _error("pair", 1, "empty session")

    return {
        "rows": rows,
        "segments": segments,
        "events": dict(events),
        "roles": dict(roles),
        "nonempty": dict(nonempty),
        "first": first,
        "last": last,
        "paired_calls": paired_calls,
        "unmatched_calls": sorted(
            (position for calls in pending.values() for position in calls),
            key=lambda position: (position["segment"], position["line"]),
        ),
        "unmatched_results": unmatched_results,
        "standalone_results": standalone_results,
        "aborted_turns": aborted_turns,
    }
