"""Mask credentials and personal data in one exported JSON event.

The rules are heuristic. Review attachments, opaque text, and residual risks
before sharing. The module reads no files or environment variables.
"""

import json
import re
from typing import Mapping, Optional


_EVENT_FIELDS = frozenset({
    "segment", "line", "timestamp", "type", "role", "phase", "namespace",
    "name", "call_id", "turn_id",
})
_MARKERS = {
    "credential": "REDACTED_CREDENTIAL",
    "account": "REDACTED_ACCOUNT",
    "opaque": "REDACTED_OPAQUE",
    "authorization": "REDACTED_AUTHORIZATION",
    "url_password": "REDACTED_PASSWORD",
    "api_key": "REDACTED_API_KEY",
    "private_key": "REDACTED_PRIVATE_KEY",
    "email": "redacted@example.invalid",
    "home_path": "REDACTED_USER",
    "git_author": "REDACTED_AUTHOR",
    "binary_attachment": "REDACTED_ATTACHMENT",
}

_OPAQUE = re.compile(r"gAAAA[A-Za-z0-9_-]{75,}={0,2}")
_MAC_TEMP = re.compile(r"/var/folders/[\w-]+/(?P<value>[\w-]+)(?=/)")
_PEM = re.compile(
    r"-----BEGIN (?P<label>[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?)-----"
    r"[\s\S]*?-----END (?P=label)-----"
)
_PEM_START = re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----")
_DATA_URI = re.compile(
    r"(?P<prefix>\bdata:(?:[\w.+-]+/[\w.+-]+)?(?:;[\w.+%=-]+)*;base64,|"
    r"\bdata:(?:application|audio|font|image|model|video)/[\w.+-]+(?:;[\w.+%=-]+)*,)"
    r"(?P<value>[^\s`'\"<>\\)\]}]+)",
    re.IGNORECASE,
)
_URL_PASSWORD = re.compile(
    r"\b[a-z][a-z0-9+.-]*://[^\s/:@'\"<>]*:(?P<value>[^\s/?#@'\"<>]+)(?=@)",
    re.IGNORECASE,
)
_POSIX_HOME = re.compile(
    r"""(?<![\w])/(?:Users|home)/(?P<value>\$\{USER\}|[^/\s`'"<>\\,;:?#)\]}]+)"""
)
_WINDOWS_HOME = re.compile(
    r"""\b[A-Z]:[\\/]Users[\\/](?P<value>[^\\/\r\n`'"<>:;,?#)\]}]+)""",
    re.IGNORECASE,
)
_EMAIL = re.compile(
    r"(?<![\w.+%~-])(?<!//)(?!REDACTED_PASSWORD@|git@[\w.-]+:)"
    r"[\w.+%~-]+@[\w-]+(?:\.[\w-]+)+(?![\w-])"
)
_GIT_IDENT = re.compile(
    r"(?m)^[ \t]*(?:(?:Author|Commit|Committer):|(?:author|committer)[ \t]+)"
    r"[ \t]*(?P<value>[^\r\n<]+?)(?=[ \t]*<[^<>\n]*@)"
)
_ANGLE_EMAIL = re.compile(r"(?<=<)[^\s<>@]+@[^\s<>@]+(?=>)")
_GIT_CONFIG = re.compile(
    r"\bgit[ \t]+config(?:[ \t]+--[\w-]+)*[ \t]+(?P<name>user\.(?:name|email))[ \t]+"
)
_HEADER_NAME = r"(?P<name>(?:proxy-)?authorization|(?:x-)?api-key|x-auth-token|x-demo-token|cookie|set-cookie)"
_QUOTED_HEADER = re.compile(
    r"""(?P<quote>["'])""" + _HEADER_NAME
    + r"""[ \t]*:[ \t]*(?P<value>(?:\\[^\r\n]|(?!(?P=quote))[^\\\r\n])*)(?P=quote)""",
    re.IGNORECASE,
)
_HEADER_LINE = re.compile(
    r"(?m)^[ \t]*(?:[><*][ \t]+)?" + _HEADER_NAME + r"[ \t]*:[ \t]*(?P<value>[^\r\n]*)",
    re.IGNORECASE,
)
_API_KEY = re.compile(
    r"(?<![\w-])(?:sk-(?:proj-|svcacct-|ant-api\d+-)?[a-zA-Z0-9_-]{20,}|"
    r"gh[pousr]_[a-zA-Z0-9]{20,}|github_pat_[a-zA-Z0-9_]{20,}|"
    r"xox[baprs]-[a-zA-Z0-9-]{15,}|AIza[a-zA-Z0-9_-]{35}|"
    r"(?:sk|rk)_(?:live|test)_[a-zA-Z0-9]{16,}|AKIA[A-Z0-9]{16})(?![\w-])"
)
_FIELD = re.compile(
    r"""(?<![\w$./-])(?P<flag>--)?(?P<quote>["']?)(?P<name>[a-zA-Z_][\w.-]*)(?P=quote)"""
    r"(?:[ \t]*[:=][ \t]*|(?(flag)[ \t]+|(?!)))"
)
_DEFAULT = re.compile(
    r"""\$\{(?P<name>[a-zA-Z_]\w*)(?::?[-=])(?P<value>[^{}\r\n]*)\}"""
)
_REFERENCE = re.compile(
    r"""\$(?:[a-zA-Z_]\w*|\{[^{}\n]+\}|\([^\r\n]*\))|`[^`\r\n]*`"""
)
_VALUE = re.compile(
    r"""(?P<quote>["'])(?P<quoted>(?:\\[\s\S]|(?!(?P=quote))[^\\])*)(?P=quote)"""
    r"""|(?P<bare>(?:\\[^\r\n]|[^\s`"';,&|<>\\)\]}])+)"""
)
_SCHEME = re.compile(r"(?:Bearer|Basic|Token|Negotiate|Digest|AWS4-HMAC-SHA256)[ \t]+", re.I)
_JSON_START = re.compile(r"""\{\s*"|\[\s*[\[{"-]|"\s*[\[{]""")


def _normalized(name):
    snake_case = re.sub(r"(?<=[a-z0-9])(?=[A-Z])", "_", name)
    return snake_case.lower().replace("-", "_")


def _field_kind(name):
    name = _normalized(name)
    if name in {"account_id", "creator_user_id"}:
        return "account"
    if name == "encrypted_content":
        return "opaque"
    if name in {"cookie", "set_cookie"}:
        return "credential"
    if name in {"git_author_name", "git_committer_name", "author_name", "committer_name", "user.name"}:
        return "git_author"
    if name in {"email", "git_author_email", "git_committer_email", "author_email", "committer_email", "user.email"}:
        return "email"
    if name in {"authorization", "proxy_authorization"}:
        return "authorization"
    if name == "private_key" or name.endswith("_private_key"):
        return "private_key"
    if name in {"apikey", "api_key", "access_key_id"} or name.endswith(("_api_key", "_access_key_id")):
        return "api_key"
    if name in {"pgpassword", "passwd", "pwd", "password", "token", "secret", "secret_access_key"}:
        return "credential"
    if name.endswith(("_password", "_passwd", "_pwd", "_token", "_secret", "_secret_access_key")):
        return "credential"
    return None


class _JsonObject(list):
    """Keep ordered pairs, including duplicate keys in embedded JSON."""


class _JsonNumber(str):
    """Keep the original numeric lexeme of an embedded JSON value."""


def _render_json(value):
    if isinstance(value, _JsonObject):
        return "{" + ", ".join(json.dumps(key) + ": " + _render_json(item) for key, item in value) + "}"
    if isinstance(value, _JsonNumber):
        return str(value)
    if isinstance(value, list):
        return "[" + ", ".join(map(_render_json, value)) + "]"
    return json.dumps(value, ensure_ascii=False)


class _Masker:
    def __init__(self, replacements):
        self.risks = set()
        self.replacements = dict(replacements or {})
        if any(not isinstance(key, str) or not key or not isinstance(value, str)
               for key, value in self.replacements.items()):
            raise ValueError("Literal replacements need nonempty string keys and string values")
        # A single pass prefers longer literals and avoids replacing inside a substitute.
        literals = sorted(self.replacements, key=len, reverse=True)
        self.literal_pattern = re.compile("|".join(map(re.escape, literals))) if literals else None
        self.decoder = json.JSONDecoder(
            object_pairs_hook=_JsonObject, parse_int=_JsonNumber, parse_float=_JsonNumber,
            parse_constant=_JsonNumber,
        )

    def _redact(self, value, kind):
        marker = _MARKERS[kind]
        if value == marker or value is None or value is False or value is True:
            return value
        if isinstance(value, str):
            scheme = _SCHEME.match(value) if kind == "authorization" else None
            prefix = scheme[0] if scheme else ""
            if kind == "binary_attachment" and (uri := _DATA_URI.fullmatch(value)):
                prefix = uri["prefix"]
            body = value[len(prefix):]
            body = self._defaults(body)
            if not body.strip() or body == marker or _REFERENCE.fullmatch(body):
                return prefix + body
            if kind == "home_path" and body == "%USERNAME%":
                return value
            marker = prefix + marker
        self.risks.add(kind)
        return marker

    def _substitute(self, pattern, text, kind=None, group=0):
        def replace(match):
            start = match.start(group) - match.start()
            end = match.end(group) - match.start()
            category = kind or _field_kind(match["name"])
            return match[0][:start] + self._redact(match[group], category) + match[0][end:]

        return pattern.sub(replace, text)

    def _defaults(self, text):
        def replace(match):
            kind = _field_kind(match["name"])
            value = match["value"]
            if not kind or not value:
                return match[0]
            return match[0][:match.start("value") - match.start()] + self._redact(value, kind) + "}"

        return _DEFAULT.sub(replace, text)

    def _fields(self, pattern, text):
        parts = []
        end = 0
        for field in pattern.finditer(text):
            kind = _field_kind(field["name"])
            if field.groupdict().get("flag") and field["name"] == "author":
                kind = "git_author"
            if kind is None or field.start() < end:
                continue
            start = field.end()
            scheme = _SCHEME.match(text, start) if kind == "authorization" else None
            value_start = scheme.end() if scheme else start
            reference = _REFERENCE.match(text, value_start)
            if reference:
                following = text[reference.end():reference.end() + 1]
                if not following or following in " \t\r\n`'\",;&|<>)]}":
                    continue
            value = _VALUE.match(text, value_start)
            if value is None:
                continue
            group = "quoted" if value["quote"] else "bare"
            lo, hi = value.span(group)
            if group == "bare" and field.start() and text[field.start() - 1] in "?&":
                fragment = text.find("#", lo, hi)
                if fragment != -1:
                    hi = fragment
            if group == "bare" and text[lo] == "#" and text[lo - 1].isspace():
                continue
            parts.extend((text[end:lo], self._redact(text[lo:hi], kind)))
            end = hi
        parts.append(text[end:])
        return "".join(parts)

    def _literal_text(self, text):
        if not self.literal_pattern:
            return text

        def replace(match):
            self.risks.add("known_literal")
            return self.replacements[match[0]]

        return self.literal_pattern.sub(replace, text)

    def _plain_text(self, text):
        text = self._literal_text(text)
        text = self._substitute(_OPAQUE, text, "opaque")
        text = self._substitute(_MAC_TEMP, text, "home_path", "value")
        text = self._substitute(_PEM, text, "private_key")
        if _PEM_START.search(text):
            self.risks.add("incomplete_private_key")
        text = self._substitute(_DATA_URI, text, "binary_attachment", "value")
        text = self._substitute(_URL_PASSWORD, text, "url_password", "value")
        text = self._substitute(_POSIX_HOME, text, "home_path", "value")
        text = self._substitute(_WINDOWS_HOME, text, "home_path", "value")
        text = self._substitute(_GIT_IDENT, text, "git_author", "value")
        text = self._defaults(text)
        text = self._substitute(_QUOTED_HEADER, text, group="value")
        text = self._substitute(_HEADER_LINE, text, group="value")
        text = self._fields(_GIT_CONFIG, text)
        text = self._fields(_FIELD, text)
        text = self._substitute(_ANGLE_EMAIL, text, "email")
        text = self._substitute(_EMAIL, text, "email")
        return self._substitute(_API_KEY, text, "api_key")

    def _text(self, text):
        # A reviewed literal can span several keys in an embedded document.
        text = self._literal_text(text)
        # Only reserialize a decoded fragment when its contents changed.
        # Plain tool logs can contain JSON alongside unchanged surrounding text.
        parts = []
        start = search_from = 0
        while candidate := _JSON_START.search(text, search_from):
            pos = candidate.start()
            search_from = candidate.end()
            try:
                value, after = self.decoder.raw_decode(text, pos)
            except ValueError:
                continue
            masked = self._visit(value)
            parts.append(self._plain_text(text[start:pos]))
            parts.append(text[pos:after] if value == masked else _render_json(masked))
            start = search_from = after
        parts.append(self._plain_text(text[start:]))
        return "".join(parts)

    def _named_value(self, item, kind):
        if isinstance(item, (dict, _JsonObject)):
            self.risks.add("structured_secret")
            return self._visit(item)
        if isinstance(item, list):
            return [self._named_value(value, kind) for value in item]
        if isinstance(item, str) and not isinstance(item, _JsonNumber):
            item = self._literal_text(item)
        return self._redact(item, kind)

    def _headers(self, values):
        if not isinstance(values, list) or isinstance(values, _JsonObject):
            return self._visit(values)
        masked = []
        for pair in values:
            if type(pair) is list and len(pair) == 2 and isinstance(pair[0], str):
                key, value = pair
                if kind := _field_kind(key):
                    masked.append([key, self._named_value(value, kind)])
                    continue
            masked.append(self._visit(pair))
        return masked

    def _visit(self, value, event=False, git_identity=False):
        if isinstance(value, (dict, _JsonObject)):
            pairs = value if isinstance(value, _JsonObject) else value.items()
            fields = dict(pairs)
            mime = fields.get("mimeType", fields.get("mime_type", ""))
            encoding = fields.get("encoding")
            binary = isinstance(encoding, str) and encoding.lower() == "base64"
            if fields.get("type") in ("image", "audio", "video"):
                binary = True
            if isinstance(mime, str) and mime.startswith(
                ("application/", "audio/", "font/", "image/", "model/", "video/")
            ):
                binary = True
            result = []
            for key, item in pairs:
                if event and key in _EVENT_FIELDS:
                    result.append((key, item))
                    continue
                # Arbitrary keys are preserved so addressing fields remains possible.
                self._plain_text(key)
                kind = _field_kind(key)
                name = _normalized(key)
                if name in {"b64_json", "base64", "file_data"} or name in {"data", "blob"} and binary:
                    kind = "binary_attachment"
                if git_identity and name == "name":
                    kind = "git_author"
                if kind:
                    masked = self._named_value(item, kind)
                elif name == "headers":
                    masked = self._headers(item)
                else:
                    masked = self._visit(item, git_identity=name in {"author", "committer"})
                result.append((key, masked))
            return _JsonObject(result) if isinstance(value, _JsonObject) else dict(result)
        if isinstance(value, list):
            return [self._visit(item) for item in value]
        if isinstance(value, str) and not isinstance(value, _JsonNumber):
            return self._text(value)
        return value

    def review(self, event):
        if not isinstance(event, dict):
            raise TypeError("Expected an exported JSON object")
        return self._visit(event, event=True)


def mask_event(event: dict, *, literal_replacements: Optional[Mapping[str, str]] = None) -> dict:
    """Return a masked copy of a JSON event, with optional exact text substitutes."""
    return _Masker(literal_replacements).review(event)


def find_risks(event: dict, *, literal_replacements: Optional[Mapping[str, str]] = None) -> list[str]:
    """Return sorted categories of recognizable risks in the given event."""
    masker = _Masker(literal_replacements)
    masker.review(event)
    return sorted(masker.risks)
