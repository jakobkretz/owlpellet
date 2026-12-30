"""Recorded HTTP messages as text, and requests changed without touching the rest.

A security test has to know what it sends, so ``modified`` replaces only what it is told to:
every other line and byte stays as it was recorded. Text is decoded with
``surrogateescape``, which gives the same bytes back; ``printable`` is for showing it.

A program that keeps secrets away from whoever writes the changes, for example from an
AI agent, lets them write placeholders. ``modified`` leaves these readable, ``Draft.filled``
puts the values in right before the request is sent, and ``response_summary`` masks them.
"""

from __future__ import annotations

import re
from collections.abc import Collection
from dataclasses import dataclass, replace
from itertools import chain
from typing import TYPE_CHECKING, Any
from urllib.parse import quote_plus, unquote_plus, urlsplit

from owlpellet.backend import ProxyError, Target
from owlpellet.json_body import is_json, with_values, without_values


if TYPE_CHECKING:
    from collections.abc import Callable, Iterable, Iterator

    from owlpellet.backend import RequestInfo


# Every change that ``modified`` knows. The text goes into the tools of AI agents.
MODIFICATIONS = {
    "method": "another method, such as PUT. The body stays as it is",
    "url": "another absolute URL. A new host also sets the Host header, unless headers names Host",
    "params": "query parameters to set in the address, by name. A list gives the parameter once "
    "for each value, None removes it. A field of the body is changed with form or json",
    "headers": "headers to set, by name. None removes the header",
    "body": "the whole new body. Content-Length is measured, unless headers names Content-Length "
    'or sets Transfer-Encoding. "" sends no body',
    "form": "fields to set in a form body (application/x-www-form-urlencoded), by name. A list "
    "gives the field once for each value, None removes it. The rest of the body stays byte for "
    "byte. A multipart body needs a whole new body",
    "json": 'values to set in a JSON body, by path: {"user.id": 2, "items.0.price": 1}. Lists '
    "count from 0, the next free number adds an entry. None sets null. The rest of the body "
    "stays byte for byte. A path that starts with / is a JSON pointer, for keys with a dot",
    "json_remove": 'a list of paths to remove from a JSON body: ["user.role"]',
    "cookies": "cookies to set, by name. The others stay, None removes the cookie",
}
_FORM = "application/x-www-form-urlencoded"
_FIELDS_WANTED = (
    'params and form hold names and values, for example {"id": 2, "user[name]": "a"}. '
    "A value is text, a number, true, false, a list of them, or None"
)
_FRAMING_HEADERS = frozenset({"content-length", "transfer-encoding"})
# Without a length, some servers answer these with 411 even when there is no body.
_LENGTH_EXPECTED = frozenset({"POST", "PUT", "PATCH"})
_HEAD_END = re.compile(r"\n(\r?\n)")
_DEFAULT_PORTS = {"http": 80, "https": 443}
_RESPONSE_BODY_MAX_CHARS = 8192


def _decoded(raw: bytes) -> str:
    return raw.decode("utf-8", "surrogateescape")


def _encoded(text: str) -> bytes:
    return text.encode("utf-8", "surrogateescape")


def printable(text: str) -> str:
    """``text`` with a replacement character for each byte that is no text."""
    return _encoded(text).decode("utf-8", "replace")


def _header(line: str) -> tuple[str, str] | None:
    name, colon, value = line.partition(":")
    return (name.strip(), value.strip()) if colon else None


@dataclass(frozen=True)
class RequestText:
    """A request, taken apart so that it can be put together again byte for byte."""

    method: str
    path: str  # with the query
    version: str  # what follows the path, with the space before it
    lines: tuple[str, ...]  # of the headers, each with its line ending
    line_end: str  # for new lines
    body: str
    first_end: str = "\r\n"  # of the first line
    blank: str = "\r\n"  # the empty line after the head, or nothing when the head has no end

    @property
    def headers(self) -> dict[str, str]:
        """Name and value; of a header that is there more than once, the last one."""
        return dict(filter(None, map(_header, self.lines)))

    @property
    def content(self) -> str:
        """The body without the framing of chunks."""
        encoding = next(
            (v for k, v in self.headers.items() if k.lower() == "transfer-encoding"), ""
        )
        return _unchunked(self.body) if "chunked" in encoding.lower() else self.body

    def encode(self) -> bytes:
        rest = self.path + self.version
        first = f"{self.method} {rest}" if rest else self.method
        return _encoded(first + self.first_end + "".join(self.lines) + self.blank + self.body)

    def with_headers(self, changes: dict[str, str]) -> RequestText:
        """Each header in ``changes`` once, in its old place if it was there already."""
        left = {name.lower(): (name, value) for name, value in changes.items()}
        lines: list[str] = []
        for line, key, changed in self._marked(set(left)):
            if not changed:
                lines.append(line)
            elif key in left:
                lines.append(self._line(*left.pop(key)))
        if left and lines and not lines[-1].endswith("\n"):
            lines[-1] += self.line_end
        lines += [self._line(name, value) for name, value in left.values()]
        return replace(self, lines=tuple(lines), first_end=self.first_end or self.line_end)

    def without_headers(self, names: Iterable[str]) -> RequestText:
        marked = self._marked({name.lower() for name in names})
        return replace(self, lines=tuple(line for line, _, dropped in marked if not dropped))

    def _marked(self, names: set[str]) -> Iterator[tuple[str, str, bool]]:
        """Each line with its name, and whether it belongs to one of the headers ``names``."""
        theirs = False
        for line in self.lines:
            key = (_header(line) or ("", ""))[0].lower()
            # A line that starts with a space belongs to the header before it.
            theirs = (theirs and line.startswith((" ", "\t"))) or key in names
            yield line, key, theirs

    def _line(self, name: str, value: str) -> str:
        return f"{name}: {value}{self.line_end}"


def _unchunked(body: str) -> str:
    raw, out, at = _encoded(body), bytearray(), 0
    while at < len(raw):
        end = raw.find(b"\n", at)
        end = len(raw) if end < 0 else end
        try:
            size = int(raw[at:end].split(b";")[0].strip(), 16)
        except ValueError:
            return body  # not chunked after all
        if size <= 0:
            break
        out += raw[end + 1 : end + 1 + size]
        at = end + 1 + size
        at += raw[at : at + 1] == b"\r"
        at += raw[at : at + 1] == b"\n"
    return _decoded(bytes(out))


def parse_request(raw: bytes) -> RequestText:
    text = _decoded(raw)
    end = _HEAD_END.search(text)
    head, blank, body = (text[: end.start(1)], end[1], text[end.end() :]) if end else (text, "", "")
    lines = re.findall(r"[^\n]*\n|[^\n]+$", head)
    if not lines:
        raise ProxyError("The recorded request is empty")
    first = re.sub(r"\r?\n$", "", lines[0])
    first_end = lines[0][len(first) :]
    line_end = first_end or "\r\n"
    method, _, rest = first.partition(" ")
    if not rest:
        method = first
    path, space, version = rest.rpartition(" ")
    if not space or not version.startswith("HTTP/"):
        path, version = rest, ""
    version = f" {version}" if version else ""
    return RequestText(method, path, version, tuple(lines[1:]), line_end, body, first_end, blank)


def origin(info: RequestInfo | Target) -> str:
    """Where a request was sent, for example ``https://shop.test:8443``."""
    scheme = "https" if info.is_tls else "http"
    host = f"[{info.host}]" if ":" in info.host else info.host
    port = "" if info.port == _DEFAULT_PORTS[scheme] else f":{info.port}"
    return f"{scheme}://{host}{port}"


def address(info: RequestInfo | Target, path: str) -> str:
    """The URL of a recorded request. Its path never changes the host, like ``@other.test/``."""
    return origin(info) + (path if path.startswith("/") else f"/{path}")


@dataclass(frozen=True)
class Draft:
    """A changed request before it is sent. ``url``, headers and body may hold placeholders."""

    url: str
    request: RequestText
    given: frozenset[str] = frozenset()  # headers that were asked for, in lower case

    @property
    def target(self) -> Target:
        return _target(self.url)

    def filled(self, url: str, headers: dict[str, str], body: str) -> Draft:
        """The same with real values in the place of placeholders."""
        request = self.request
        changed = {k: v for k, v in headers.items() if request.headers.get(k) != v}
        if changed:
            request = request.with_headers(changed)
        if body != request.body:
            request = _with_body(request, body, keep=self.given)
        if url != self.url:
            named = any(name.lower() == "host" for name in request.headers)
            if named and _netloc(url) != _netloc(self.url):
                request = request.with_headers({"Host": _netloc(url)})
            # A recorded path need not be one that a URL can have, like http://shop.test/a.
            start = self.url.removesuffix(request.path)
            as_sent = start != self.url and url.startswith(start)
            request = replace(request, path=url[len(start) :] if as_sent else _path(url))
        return Draft(url, request, self.given)


def modified(
    info: RequestInfo,
    raw: bytes,
    modifications: dict[str, Any],
    *,
    placeholders: re.Pattern[str] | None = None,
) -> Draft:
    """The recorded request with ``modifications``; without any it is the same bytes.

    ``None`` as the value of a parameter, header or cookie removes it.
    What matches ``placeholders`` in the values of ``params`` and ``form`` is not encoded, so
    it can be filled in later. In their names it is.
    """
    unknown = [name for name in modifications if name not in MODIFICATIONS]
    if unknown:
        raise ProxyError(
            f"Unknown modification {unknown[0]!r}. There are: {', '.join(MODIFICATIONS)}"
        )
    request = parse_request(raw)
    if "method" in modifications:
        request = replace(request, method=_method(modifications["method"]))
    url = recorded_url = address(info, request.path)
    if "url" in modifications:
        url = str(modifications["url"])
        _target(url)
    if url != recorded_url:
        url = url.partition("#")[0]  # not sent, unlike one that was recorded
        request = replace(request, path=_path(url))
    if params := modifications.get("params"):
        url = _with_params(url, params, placeholders)
        request = replace(request, path=_with_params(request.path, params, placeholders))
    wanted = dict(modifications.get("headers") or {})
    headers = {str(k): str(v) for k, v in wanted.items() if v is not None}
    removed = {str(k).lower() for k, v in wanted.items() if v is None}
    removed -= {name.lower() for name in headers}
    # No Content-Length is framing that was asked for. Without Transfer-Encoding, a new
    # body gets its length as usual.
    given = {name.lower() for name in headers} | (removed - {"transfer-encoding"})
    if _netloc(url) != _netloc(recorded_url) and "host" not in given:
        headers = {"Host": _netloc(url), **headers}
    if "cookies" in modifications:
        sent = filter(None, map(_header, request.lines))
        recorded = [value for name, value in sent if name.lower() == "cookie"]
        old = "" if "cookie" in removed else "; ".join(recorded)
        old = next((v for k, v in headers.items() if k.lower() == "cookie"), old)
        headers = {k: v for k, v in headers.items() if k.lower() != "cookie"}
        if cookies := _with_cookies(old, modifications["cookies"] or {}):
            headers["Cookie"] = cookies
            removed.discard("cookie")
        else:
            removed.add("cookie")
    request = _with_new_body(request, modifications, headers, placeholders, keep=given)
    if removed:
        request = request.without_headers(removed)
    return Draft(url, request.with_headers(headers) if headers else request, frozenset(given))


def built(method: str, url: str, headers: dict[str, str], body: str) -> Draft:
    """A request from its parts. Its length is computed, headers about framing are dropped."""
    netloc = _netloc(url)
    request = RequestText(method, _path(url), " HTTP/1.1", (), "\r\n", "")
    named = {name.lower() for name in headers}
    first = {} if "host" in named else {"Host": netloc}
    request = request.with_headers({**first, **headers})
    return Draft(url, _with_body(request, body, keep=()))


def _method(method: object) -> str:
    # With a space in it, the target would read a part of it as the path.
    if not isinstance(method, str) or not method or re.search(r"[\s\x00]", method):
        raise ProxyError(f"The new method has to be one word, not {method!r}")
    return method


def _body_text(body: object) -> str:
    if isinstance(body, bytes):
        return _decoded(body)
    if isinstance(body, str | int | float):
        return str(body)
    raise ProxyError(f"The new body has to be text or bytes, not {type(body).__name__}")


def _with_new_body(
    request: RequestText,
    modifications: dict[str, Any],
    headers: dict[str, str],
    placeholders: re.Pattern[str] | None,
    *,
    keep: Iterable[str],
) -> RequestText:
    if "body" in modifications:
        request = _with_body(request, _body_text(modifications["body"]), keep=keep)
    old = body = request.content
    if form := modifications.get("form"):
        recorded = list(filter(None, map(_header, request.lines)))
        if "body" not in modifications:
            _check_unpacked(_values(recorded, "content-encoding"))
        types = _values(recorded, "content-type")
        # Another type for a body that is there already would not make a form of it.
        open_to_types = "body" in modifications or not body or not types
        types += _values(headers.items(), "content-type") if open_to_types else []
        _check_form(body, types, open_to_types=open_to_types)
        body = _with_fields(body, form, placeholders)
    if "json" in modifications or "json_remove" in modifications:
        body = _with_json(body, modifications)
    return request if body == old else _with_body(request, body, keep=keep)


def _values(headers: Iterable[tuple[str, str]], name: str) -> list[str]:
    return [value for key, value in headers if key.lower() == name]


def _check_unpacked(encodings: list[str]) -> None:
    if packed := [one for one in encodings if one.lower() not in {"", "identity"}]:
        raise ProxyError(
            f"The body is compressed ({printable(', '.join(packed))}), so form cannot change it. "
            "Give a whole new body"
        )


def _check_form(body: str, types: list[str], *, open_to_types: bool) -> None:
    """Fields that are added to any other body would only spoil it."""
    # curl calls every body a form if it is not told otherwise. A file can begin with a mark.
    text = body.removeprefix("\ufeff").lstrip()
    if text.startswith("{") or is_json(text):
        raise ProxyError(
            "The body is JSON, so form cannot change it. Use json instead. To send a form, give a "
            "whole new body and set its Content-Type in headers"
        )
    if text.startswith("<"):
        raise ProxyError(
            "The body is XML, so form cannot change it. Give a whole new body. To send a form, set "
            "its Content-Type in headers too"
        )
    if not any(_FORM in one.lower() for one in types):
        found = printable(", ".join(types)) or "missing"
        way = ", or set the Content-Type in headers too" if open_to_types else ""
        raise ProxyError(
            f"form needs a body with the Content-Type {_FORM}, and here it is {found}. Use json or "
            f"body instead{way}"
        )


def _with_json(body: str, modifications: dict[str, Any]) -> str:
    changes, paths = modifications.get("json") or {}, modifications.get("json_remove") or []
    if not isinstance(changes, dict):
        raise ProxyError('json has to hold paths and values, for example {"user.id": 2}')
    if not isinstance(paths, list | tuple):
        raise ProxyError('json_remove has to be a list of paths, for example ["user.role"]')
    return without_values(with_values(body, changes), paths)


def _with_body(request: RequestText, body: str, *, keep: Iterable[str]) -> RequestText:
    # The old framing describes the old body: with both kinds in one request, the target
    # may read it as two. Framing that was asked for is part of the test and stays.
    request = replace(request.without_headers(_FRAMING_HEADERS - set(keep)), body=body)
    if body and not request.blank:  # the head had no end, but a body needs one
        lines = [line if line.endswith("\n") else line + request.line_end for line in request.lines]
        first_end = request.first_end or request.line_end
        request = replace(request, lines=tuple(lines), first_end=first_end, blank=request.line_end)
    measured = body or request.method.upper() in _LENGTH_EXPECTED
    if measured and not _FRAMING_HEADERS & set(keep):
        request = request.with_headers({"Content-Length": str(len(_encoded(body)))})
    return request


def _target(url: str) -> Target:
    try:
        parts = urlsplit(url)
        port = parts.port
    except ValueError as exc:
        raise ProxyError(f"Invalid URL {url}: {exc}") from exc
    scheme = parts.scheme.lower()
    if scheme not in _DEFAULT_PORTS or not parts.hostname:
        raise ProxyError(f"Invalid URL: {url}. It starts with http:// or https:// and a host")
    return Target(parts.hostname, port or _DEFAULT_PORTS[scheme], scheme == "https")


def _netloc(url: str) -> str:
    return urlsplit(url).netloc.rpartition("@")[2]


def _path(url: str) -> str:
    # Cut by hand: urlsplit and urlparse each change some of the paths a test needs.
    rest = url.partition("://")[2]
    start = re.search(r"[/?#]", rest)
    path = rest[start.start() :] if start else "/"
    path = path.partition("#")[0]
    return path if path.startswith("/") else f"/{path}"


def _with_params(url: str, changes: dict[str, Any], placeholders: re.Pattern[str] | None) -> str:
    address, mark, query = url.partition("?")
    # A recorded address can hold a fragment. It stays, behind the parameters.
    before, sharp, fragment = (query if mark else address).partition("#")
    address, query = (address, before) if mark else (before, "")
    query = _with_fields(query, changes, placeholders)
    return (f"{address}?{query}" if query else address) + sharp + fragment


def _with_fields(text: str, changes: dict[str, Any], placeholders: re.Pattern[str] | None) -> str:
    """Set the changed fields of a query or a form in place; every other one stays as it was
    written.

    A list of values gives the field once for each, and None removes it.
    """
    if not isinstance(changes, dict):
        raise ProxyError(_FIELDS_WANTED)
    left = {_plain(k): _fields(_plain(k), v, placeholders) for k, v in changes.items()}
    changed = set(left)
    parts: list[str] = []
    for part in text.split("&") if text else []:
        name = unquote_plus(part.partition("=")[0])
        parts += left.pop(name, []) if name in changed else [part]
    return "&".join([*parts, *chain.from_iterable(left.values())])


def _fields(name: str, value: object, placeholders: re.Pattern[str] | None) -> list[str]:
    values: Iterable[object] = [] if value is None else [value]
    if isinstance(value, Collection) and not isinstance(value, str | bytes | dict):
        values = value
    for one in values:
        if one is None or (isinstance(one, Collection) and not isinstance(one, str | bytes)):
            raise ProxyError(_FIELDS_WANTED)
    # The target chooses the names. With a placeholder as one, it would get the value for it.
    written = _quoted(name, None)
    return [f"{written}={_quoted(_plain(one), placeholders)}" for one in values]


def _plain(value: object) -> str:
    """The text that urlencode takes for a value, but true and false as JSON writes them."""
    if isinstance(value, bytes):
        return _decoded(value)
    if isinstance(value, str):
        return str.__str__(value)  # the text of an enum, not its name
    return str(value).lower() if isinstance(value, bool) else str(value)


def _quoted(text: str, placeholders: re.Pattern[str] | None) -> str:
    """The text, encoded. A placeholder in it has to survive that: it is filled in, and what
    replaces it encoded, right before the request is sent.
    """
    done, at = "", 0
    for found in placeholders.finditer(text) if placeholders else ():
        done += quote_plus(_encoded(text[at : found.start()])) + found[0]
        at = found.end()
    return done + quote_plus(_encoded(text[at:]))


def _with_cookies(header: str, changes: dict[str, Any]) -> str:
    changed = {str(name) for name in changes}
    left = {str(name): str(value) for name, value in changes.items() if value is not None}
    parts: list[str] = []
    for part in filter(None, (part.strip() for part in header.split(";"))):
        name = part.partition("=")[0].strip()
        if name not in changed:
            parts.append(part)
        elif name in left:  # a second cookie of this name would bring the old value back
            parts.append(f"{name}={left.pop(name)}")
    return "; ".join([*parts, *(f"{name}={value}" for name, value in left.items())])


# --- responses, of which the history holds the readable body ---


@dataclass(frozen=True)
class ResponseText:
    status: int
    headers: dict[str, str]  # of a name that is there more than once, each value on a line
    body: bytes


def parse_response(raw: bytes | None) -> ResponseText | None:
    """``None`` when there is no response, or none that is HTTP."""
    if not raw:
        return None
    head, _, body = raw.replace(b"\r\n\r\n", b"\n\n", 1).partition(b"\n\n")
    first, *lines = head.decode("iso-8859-1").split("\n")
    parts = first.split()
    if len(parts) < 2 or not parts[0].startswith("HTTP/") or not parts[1].isdigit():
        return None
    spelled: dict[str, str] = {}
    values: dict[str, list[str]] = {}
    for name, value in filter(None, map(_header, lines)):
        values.setdefault(spelled.setdefault(name.lower(), name), []).append(value)
    headers = {name: "\n".join(found) for name, found in values.items()}
    return ResponseText(int(parts[1]), headers, body)


def response_summary(
    raw: bytes | None, *, mask: Callable[[str], str] | None = None
) -> dict[str, Any] | None:
    """A response to show, from ``.response_raw``: a dictionary with its status, headers,
    length and the beginning of its body.

    A header that is there more than once, such as Set-Cookie, has each value on a line of its
    own. ``mask`` takes secrets out of the body.
    """
    response = parse_response(raw)
    if response is None:
        return None
    body = response.body.decode("utf-8", "replace")
    if mask:  # before it is cut: half of a secret would not be recognized later
        body = mask(body)
    return {
        "status_code": response.status,
        "length": len(response.body),
        "headers": response.headers,
        "body": body[:_RESPONSE_BODY_MAX_CHARS],
        "body_truncated": len(body) > _RESPONSE_BODY_MAX_CHARS,
    }
