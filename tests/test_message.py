"""Recorded requests are changed only where it was asked for."""

from __future__ import annotations

import re
import time
from datetime import UTC, date, datetime
from decimal import Decimal
from enum import Enum
from typing import Any
from urllib.parse import urlencode
from uuid import UUID

import pytest

from owlpellet.backend import ProxyError, RequestInfo, Target
from owlpellet.message import (
    address,
    built,
    modified,
    parse_request,
    parse_response,
    printable,
    response_summary,
)


_INFO = RequestInfo(
    "7", "shop.test", 443, "POST", "/api/orders", "id=1", is_tls=True, created_at=datetime.now(UTC)
)
_RAW = (
    b"POST /api/orders?id=1 HTTP/1.1\r\nhOsT: shop.test\r\nCookie: sid=1; lang=en\r\n"
    b"X-Two:a\r\nX-Two:  b \r\nContent-Length: 3\r\n\r\na=1"
)
_FORM_HEAD = b"POST /a?id=1 HTTP/1.1\r\nContent-Type: application/x-www-form-urlencoded\r\n"


def _sent(raw: bytes = _RAW, info: RequestInfo = _INFO, **changes: Any) -> bytes:
    return modified(info, raw, changes).request.encode()


@pytest.mark.parametrize(
    "raw",
    [
        _RAW,
        b"GET / HTTP/1.1\nHost: t\n\n",
        b"GET /a b HTTP/1.1\r\nHost: t\r\nno colon\r\n folded\r\n: empty\r\n\r\n",
        b"GET /\xff\x00 HTTP/1.1\r\nX: \xe4\r\n\r\n\x00\xff\r\n\r\n\r\n",
        b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n",
        b"GET /old\r\n\r\n",
        b"GET /a/../b/%2e%2e;x//?a&&b=%zz#c HTTP/1.1\r\n\r\n",
        b"POST /p HTTP/1.1\nHost: x\n\r\nbody",
        b"POST /p HTTP/1.1\r\nHost: x\r\n\nbody",
        b"POST /p HTTP/1.1\nHost: x\r\n\r\nbody",
        b"GET /p HTTP/1.1\r\r\nHost: x\r\n\r\n",
        b"GET /p HTTP/1.1\r\nHost: x\r\n",
        b"GET /p HTTP/1.1\r\nHost: x",
        b"GET /p HTTP/1.1",
        b"GET\r\n\r\n",
        b"GET \r\n\r\n",
        b"GET  HTTP/1.1\r\n\r\n",
        b"POST / HTTP/1.1\r\nTransfer-Encoding : chunked\r\nContent-Length: 4\r\n\r\n0\r\n\r\nG",
    ],
)
def test_without_a_change_every_byte_stays(raw: bytes) -> None:
    assert _sent(raw) == raw
    assert modified(_INFO, raw, {}).filled(*_parts(raw)).request.encode() == raw


def _parts(raw: bytes) -> tuple[str, dict[str, str], str]:
    draft = modified(_INFO, raw, {})
    return draft.url, draft.request.headers, draft.request.body


def test_only_what_was_asked_for_changes() -> None:
    assert _sent(cookies={"sid": "2", "new": "3"}, params={"id": "2"}, body="a=10") == (
        b"POST /api/orders?id=2 HTTP/1.1\r\nhOsT: shop.test\r\n"
        b"Cookie: sid=2; lang=en; new=3\r\nX-Two:a\r\nX-Two:  b \r\nContent-Length: 4\r\n\r\na=10"
    )


def test_cookies_in_several_lines_all_stay() -> None:
    raw = b"GET / HTTP/1.1\r\nCookie: session=A\r\nX: y\r\ncookie: csrf=B\r\n\r\n"
    assert _sent(raw, cookies={"csrf": "C", "new": "1"}) == (
        b"GET / HTTP/1.1\r\nCookie: session=A; csrf=C; new=1\r\nX: y\r\n\r\n"
    )


def test_a_cookie_that_is_there_twice_does_not_keep_its_old_value() -> None:
    raw = b"GET / HTTP/1.1\r\nCookie: sid=1; a=1; sid=9\r\n\r\n"
    assert _sent(raw, cookies={"sid": "2"}) == raw.replace(b"sid=1; a=1; sid=9", b"sid=2; a=1")


def test_an_unfinished_head_can_be_changed() -> None:
    raw = b"GET /p HTTP/1.1\r\nHost: x"
    assert _sent(raw, headers={"A": "b"}) == raw + b"\r\nA: b\r\n"
    assert _sent(b"GET /p HTTP/1.1", headers={"A": "b"}) == b"GET /p HTTP/1.1\r\nA: b\r\n"
    assert _sent(raw, body="hi") == raw + b"\r\nContent-Length: 2\r\n\r\nhi"
    assert _sent(raw, body="hi", headers={"Content-Length": "9"}).endswith(b": 9\r\n\r\nhi")


def test_a_body_can_be_bytes() -> None:
    assert _sent(body=b"\x00\xff").endswith(b"Content-Length: 2\r\n\r\n\x00\xff")
    unfinished = b"POST / HTTP/1.1\r\nContent-Length: 1\r\nHost: a"
    framed = _sent(unfinished, body="x", headers={"Content-Length": "5"})
    assert framed == b"POST / HTTP/1.1\r\nContent-Length: 5\r\nHost: a\r\n\r\nx"
    with pytest.raises(ProxyError, match="text or bytes, not dict"):
        _sent(body={"a": 1})


@pytest.mark.parametrize(
    ("path", "params", "changed"),
    [
        ("/p#f?x=1", {"x": "2"}, "/p#f?x=2"),
        ("http://shop.test/a", {"x": "2"}, "http://shop.test/a?x=2"),
        ("*", {"x": "2"}, "*?x=2"),
        ("/p?id=1&b=2", {"id": ["3", "4"]}, "/p?id=3&id=4&b=2"),
        ("/p?id=1&b=2", {"id": []}, "/p?b=2"),
        ("/p?", {}, "/p?"),
        ("/a#f", {"y": "2"}, "/a?y=2#f"),
        ("/a?x=1#f", {"x": "2", "y": "3"}, "/a?x=2&y=3#f"),
    ],
)
def test_parameters_of_odd_addresses(path: str, params: dict[str, Any], changed: str) -> None:
    raw = f"GET {path} HTTP/1.1\r\n\r\n".encode()
    assert _sent(raw, params=params) == f"GET {changed} HTTP/1.1\r\n\r\n".encode()


@pytest.mark.parametrize("path", ["http://shop.test/a", "/a#f", "/a"])
def test_a_secret_in_the_url_leaves_the_rest_of_the_address(path: str) -> None:
    raw = f"GET {path} HTTP/1.1\r\n\r\n".encode()
    draft = modified(_INFO, raw, {"params": {"q": "NAME"}})
    filled = draft.filled(draft.url.replace("NAME", "secret"), draft.request.headers, "")
    assert filled.request.path == draft.request.path.replace("NAME", "secret")
    elsewhere = draft.filled("https://other.test/b?c#d", draft.request.headers, "")
    assert elsewhere.request.path == "/b?c"


def test_the_fragment_of_a_new_url_is_not_sent() -> None:
    changed = _sent(url="https://shop.test/a?b=1#top", params={"c": "2"})
    assert changed.startswith(b"POST /a?b=1&c=2 HTTP/1.1\r\n")


def test_a_header_replaces_all_of_its_name_in_place() -> None:
    changed = _sent(headers={"x-two": "c", "X-New": "d"})
    assert b"en\r\nx-two: c\r\nContent-Length: 3\r\nX-New: d\r\n\r\na=1" in changed


@pytest.mark.parametrize(
    ("headers", "framing"),
    [
        ({}, b"Content-Length: 5\r\n"),
        ({"Content-Length": "99"}, b"Content-Length: 99\r\n"),
        ({"Transfer-Encoding": "chunked"}, b"Transfer-Encoding: chunked\r\n"),
        (
            {"Content-Length": "4", "Transfer-Encoding": "chunked"},
            b"Content-Length: 4\r\nTransfer-Encoding: chunked\r\n",
        ),
    ],
)
def test_a_new_body_gets_a_length_unless_the_framing_is_the_test(
    headers: dict[str, str], framing: bytes
) -> None:
    head, _, body = _sent(body="b=100", headers=headers).partition(b"\r\n\r\n")
    assert body == b"b=100"
    assert (head + b"\r\n").endswith(framing)
    assert head.lower().count(b"content-length") == framing.lower().count(b"content-length")


@pytest.mark.parametrize(
    ("changes", "length"),
    [
        ({}, b"Content-Length: 0"),
        ({"method": "patch"}, b"Content-Length: 0"),
        ({"method": "GET"}, None),
        ({"method": "DELETE"}, None),
        ({"headers": {"Content-Length": None}}, None),
        ({"headers": {"Content-Length": "7"}}, b"Content-Length: 7"),
    ],
)
def test_an_emptied_body_has_a_length_where_servers_expect_one(
    changes: dict[str, Any], length: bytes | None
) -> None:
    head, _, body = _sent(body="", **changes).partition(b"\r\n\r\n")
    assert body == b""
    sent = [line for line in head.split(b"\r\n") if b"ength" in line]
    assert sent == ([length] if length else [])


def test_a_new_body_replaces_the_framing_of_chunks() -> None:
    raw = b"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n"
    assert parse_request(raw).content == "abc"
    assert _sent(raw, body="xy") == b"POST / HTTP/1.1\r\nContent-Length: 2\r\n\r\nxy"
    assert _sent(raw, body="") == b"POST / HTTP/1.1\r\nContent-Length: 0\r\n\r\n"


def test_the_length_counts_bytes() -> None:
    assert b"Content-Length: 4\r\n" in _sent(body="üü")


@pytest.mark.parametrize(
    ("url", "target", "host"),
    [
        (
            "http://other.test:8080/x",
            Target("other.test", 8080, is_tls=False),
            b"Host: other.test:8080",
        ),
        ("https://[::1]:8443/x", Target("::1", 8443, is_tls=True), b"Host: [::1]:8443"),
        (
            "https://user:pw@other.test/x",
            Target("other.test", 443, is_tls=True),
            b"Host: other.test",
        ),
    ],
)
def test_another_url_goes_to_another_target(url: str, target: Target, host: bytes) -> None:
    draft = modified(_INFO, _RAW, {"url": url})
    assert draft.target == target
    lines = draft.request.encode().split(b"\r\n")
    assert lines[0] == b"POST /x HTTP/1.1"
    assert host in lines
    assert b"hOsT: shop.test" not in lines


def test_a_host_header_that_was_asked_for_stays() -> None:
    draft = modified(_INFO, _RAW, {"url": "https://other.test/", "headers": {"Host": "admin.test"}})
    assert draft.target.host == "other.test"
    assert b"\r\nHost: admin.test\r\n" in draft.request.encode()


def test_the_target_is_where_the_request_went_not_what_it_says() -> None:
    draft = modified(_INFO, b"GET / HTTP/1.1\r\nHost: evil.test\r\n\r\n", {"params": {"a": "1"}})
    assert draft.target == Target("shop.test", 443, is_tls=True)
    assert b"Host: evil.test" in draft.request.encode()


@pytest.mark.parametrize(
    "path",
    ["/admin;x.css?a=1", "/a/../b/%2e%2e", "/a/..;/b;c", '/a|b"<?x={{7*7}}', "//b", "/?q=a%0ab&q="],
)
def test_a_path_is_sent_as_it_is_written(path: str) -> None:
    for request in (
        modified(_INFO, _RAW, {"url": f"https://shop.test{path}"}).request,
        built("GET", f"https://shop.test{path}", {}, "").request,
    ):
        assert request.path == path


def test_changed_parameters_leave_the_others_alone() -> None:
    raw = b"GET /a;v=1?debug&id=1&role=a%20b;c&role=b&id=9&e= HTTP/1.1\r\n\r\n"
    assert _sent(raw, params={"id": "2", "new": "a&b"}).startswith(
        b"GET /a;v=1?debug&id=2&role=a%20b;c&role=b&e=&new=a%26b HTTP/1.1\r\n"
    )


@pytest.mark.parametrize(
    "url", ["shop.test/x", "ftp://shop.test/", "https:///x", "https://t:99999/", "https://[::1/"]
)
def test_an_impossible_url_is_an_error(url: str) -> None:
    with pytest.raises(ProxyError, match="Invalid URL"):
        modified(_INFO, _RAW, {"url": url})


def test_another_method_changes_nothing_else() -> None:
    assert _sent(method="PUT") == _RAW.replace(b"POST", b"PUT", 1)
    assert _sent(method="pOsT") == _RAW.replace(b"POST", b"pOsT", 1)
    assert _sent(b"GET\r\n\r\n", method="PUT") == b"PUT\r\n\r\n"


@pytest.mark.parametrize("method", ["", "GET /admin", "GET\r\nX: 1", "GET\x00", None, 1])
def test_a_method_is_one_word(method: object) -> None:
    with pytest.raises(ProxyError, match="one word"):
        _sent(method=method)


def test_none_removes_every_header_of_a_name() -> None:
    assert _sent(headers={"x-two": None}) == _RAW.replace(b"X-Two:a\r\nX-Two:  b \r\n", b"")
    assert _sent(headers={"X-None": None}) == _RAW
    assert _sent(headers={"HOST": None}) == _RAW.replace(b"hOsT: shop.test\r\n", b"")
    assert b"\r\nHost:" not in _sent(url="https://other.test/", headers={"Host": None})


def test_a_removed_header_takes_its_folded_lines_along() -> None:
    raw = b"GET / HTTP/1.1\r\nA: 1\r\nAuthorization: x\r\n secret: y\r\n\tz\r\nB: 2\r\n c\r\n\r\n"
    left = b"GET / HTTP/1.1\r\nA: 1\r\nB: 2\r\n c\r\n\r\n"
    assert _sent(raw, headers={"Authorization": None}) == left
    replaced = left.replace(b"\r\nB:", b"\r\nAuthorization: new\r\nB:")
    assert _sent(raw, headers={"Authorization": "new"}) == replaced


def test_removed_framing_and_a_new_body() -> None:
    assert b"ength" not in _sent(headers={"Content-Length": None}, body="long")
    chunked = b"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n"
    changed = _sent(chunked, headers={"Transfer-Encoding": None}, body="long")
    assert changed == b"POST / HTTP/1.1\r\nContent-Length: 4\r\n\r\nlong"


def test_none_removes_cookies_and_parameters() -> None:
    assert _sent(cookies={"sid": None}) == _RAW.replace(b"sid=1; ", b"")
    no_cookies = _RAW.replace(b"Cookie: sid=1; lang=en\r\n", b"")
    assert _sent(cookies={"sid": None, "lang": None}) == no_cookies
    assert _sent(headers={"Cookie": None}) == no_cookies
    assert b"\r\nCookie: a=2\r\n" in _sent(headers={"Cookie": None}, cookies={"a": 2})
    assert _sent(params={"id": None}) == _RAW.replace(b"?id=1", b"")
    assert _sent(params={"other": None}) == _RAW


def test_a_removed_header_stays_away_when_values_are_filled_in() -> None:
    changes = {"headers": {"Host": None, "Content-Length": None}}
    draft = modified(_INFO, _RAW, changes)
    filled = draft.filled("https://other.test/api/orders?id=1", draft.request.headers, "a=22")
    assert {name.lower() for name in filled.request.headers} == {"cookie", "x-two"}


def test_json_values_change_with_the_length() -> None:
    head = b"POST / HTTP/1.1\r\nHost: t\r\n"
    raw = head + b'Content-Length: 18\r\n\r\n{"id": 1, "x":\xff\x00 }'
    with pytest.raises(ProxyError, match="not JSON"):
        _sent(raw, json={"id": 2})
    raw = head + b'Content-Length: 19\r\n\r\n{"id": 1, "x":"\xff"}'
    assert _sent(raw, json={"id": 10}) == head + b'Content-Length: 19\r\n\r\n{"id": 10, "x":"\xff"}'
    assert _sent(raw, json_remove=["id"]) == head + b'Content-Length: 9\r\n\r\n{"x":"\xff"}'
    assert _sent(raw, json_remove=["other"]) == raw
    both = _sent(raw, body='{"a": {"b": 1}}', json={"a.c": 2}, json_remove=["a.b"])
    assert both.endswith(b'\r\n\r\n{"a": {"c": 2}}')
    chunked = b'POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n7\r\n{"a":1}\r\n0\r\n\r\n'
    assert _sent(chunked, json={"a": 2}).endswith(b'\r\nContent-Length: 7\r\n\r\n{"a":2}')


@pytest.mark.parametrize("change", [{"json": "id"}, {"json": [1]}, {"json_remove": "id"}])
def test_json_changes_of_the_wrong_kind_are_an_error(change: dict[str, Any]) -> None:
    with pytest.raises(ProxyError, match="has to"):
        _sent(b"POST / HTTP/1.1\r\n\r\n{}", **change)


@pytest.mark.parametrize(
    ("body", "form", "changed"),
    [
        (b"id=1&b=a%20b&x&id=9", {"id": 2, "new": "a&b"}, b"id=2&b=a%20b&x&new=a%26b"),
        (b"user%5Bid%5D=1&b=2", {"user[id]": "3"}, b"user%5Bid%5D=3&b=2"),
        (b"id=1&b=2", {"id": ["3", "4"]}, b"id=3&id=4&b=2"),
        (b"id=1&b=2", {"id": None}, b"b=2"),
        (b"id=1", {"id": None}, b""),
        (b"", {"id": 1}, b"id=1"),
        (b"a=\xff&id=1", {"id": "\u00e4"}, b"a=\xff&id=%C3%A4"),
        (b"[0].Id=1", {"[0].Id": 2}, b"%5B0%5D.Id=2"),
        (b"a=1", {"a": True, "b": [False, 1.5, b"\xff"]}, b"a=true&b=false&b=1.5&b=%FF"),
    ],
)
def test_fields_of_a_form_change_in_place(
    body: bytes, form: dict[str, Any], changed: bytes
) -> None:
    raw = _FORM_HEAD + b"Content-Length: %d\r\n\r\n" % len(body) + body
    assert _sent(raw, form=form) == (
        _FORM_HEAD + b"Content-Length: %d\r\n\r\n" % len(changed) + changed
    )
    assert _sent(raw, form={"other": None}) == _sent(raw, form={}) == raw


def test_a_form_together_with_other_changes() -> None:
    chunked = _FORM_HEAD + b"Transfer-Encoding: chunked\r\n\r\n4\r\nid=1\r\n0\r\n\r\n"
    assert _sent(chunked, form={"id": 20}) == _FORM_HEAD + b"Content-Length: 5\r\n\r\nid=20"
    raw = _FORM_HEAD + b"\r\nid=1"
    assert _sent(raw, body="b=1", form={"b": 2}).endswith(b"\r\n\r\nb=2")
    packed = _FORM_HEAD + b"Content-Encoding: gzip\r\n\r\n\x1f\x8b"
    assert _sent(packed, body="b=1", form={"b": 2}).endswith(b"\r\n\r\nb=2")
    assert _sent(raw, params={"id": 3}, form={"id": 2}).startswith(b"POST /a?id=3 ")
    assert _sent(raw, form={"id": 2}, headers={"Content-Length": "99"}).endswith(b" 99\r\n\r\nid=2")
    typed = {"content-type": "application/x-www-form-urlencoded; charset=utf-8"}
    assert _sent(b"POST / HTTP/1.1\r\n\r\n", headers=typed, form={"a": 1}).endswith(b"\r\n\r\na=1")


@pytest.mark.parametrize(
    ("raw", "problem"),
    [
        (_FORM_HEAD + b'\r\n {"id": 1}', "body is JSON.*Use json"),
        (_FORM_HEAD + b"Content-Encoding: gzip\r\n\r\n\x1f\x8b", "compressed .gzip.*new body"),
        (_RAW, "x-www-form-urlencoded, and here it is missing.*headers too"),
        (b"POST / HTTP/1.1\r\nContent-Type: multipart/form-data; boundary=x\r\n\r\n", "multipart"),
        (
            b"POST / HTTP/1.1\r\nContent-Type: a\xff\r\n\r\nx",
            "here it is a\N{REPLACEMENT CHARACTER}",
        ),
    ],
)
def test_form_does_not_spoil_another_body(raw: bytes, problem: str) -> None:
    with pytest.raises(ProxyError, match=problem):
        _sent(raw, form={"id": "2"})


@pytest.mark.parametrize(
    ("kind", "body"),
    [
        ("JSON", '[{"a": 1}]'),
        ("JSON", " [1]\n"),
        ("JSON", '"a"'),
        ("JSON", "42"),
        ("JSON", '{"a": 1'),
        ("JSON", '\ufeff{"a": 1}'),
        ("JSON", "\ufeff[1]"),
        ("XML", "<a>1</a>"),
        ("XML", '\r\n<?xml version="1.0"?>'),
        ("XML", "\ufeff<a/>"),
    ],
)
def test_form_does_not_spoil_what_curl_calls_a_form(kind: str, body: str) -> None:
    for recorded, new in ((body, {}), ("id=1", {"body": body})):
        with pytest.raises(ProxyError, match=f"The body is {kind}, so form cannot change it"):
            _sent(_FORM_HEAD + b"\r\n" + recorded.encode(), **new, form={"a": 2})


@pytest.mark.parametrize("body", ['{"a": 1}', "[1]", "<a/>"])
def test_the_error_says_how_to_send_a_form_instead(body: str) -> None:
    """Does the target also take a form? Then json is the wrong way."""
    raw = b"POST /a?id=1 HTTP/1.1\r\nContent-Type: application/json\r\n\r\n" + body.encode()
    typed = {"Content-Type": "application/x-www-form-urlencoded"}
    with pytest.raises(ProxyError, match=r"whole new body.* set its Content-Type in headers"):
        _sent(raw, form={"a": 2}, headers=typed)
    sent = _sent(raw, body="a=2", headers=typed)
    assert sent == _FORM_HEAD + b"Content-Length: 3\r\n\r\na=2"


def test_the_error_of_a_packed_body_says_what_to_remove() -> None:
    """A new body that is still called packed would not be read by the target."""
    raw = _FORM_HEAD + b"Content-Encoding: gzip\r\n\r\n\x1f\x8b"
    with pytest.raises(ProxyError, match="new body and remove Content-Encoding in headers"):
        _sent(raw, form={"a": 2})
    sent = _sent(raw, body="a=2", headers={"Content-Encoding": None})
    assert sent == _FORM_HEAD + b"Content-Length: 3\r\n\r\na=2"


@pytest.mark.parametrize("body", ["[0]=a&[1]=b", "[]=1", "[1,2", "1=2", "b=<i>", "null&true", "x"])
def test_an_odd_form_is_still_a_form(body: str) -> None:
    sent = _sent(_FORM_HEAD + b"\r\n" + body.encode(), form={"a": 2})
    assert sent.endswith(b"\r\n\r\n" + body.encode() + b"&a=2")


def test_another_type_makes_no_form_of_a_multipart_body() -> None:
    typed = {"Content-Type": "application/x-www-form-urlencoded"}
    raw = b"POST / HTTP/1.1\r\nContent-Type: multipart/form-data; boundary=x\r\n\r\n"
    with pytest.raises(ProxyError, match=r"boundary=x\. Use json or body instead$"):
        _sent(raw + b"--x--\r\n", form={"id": 2}, headers=typed)
    untyped = b"POST / HTTP/1.1\r\n\r\nid=1"
    for request, body in ((raw, {}), (raw + b"--x--\r\n", {"body": "id=1"}), (untyped, {})):
        assert _sent(request, **body, form={"id": 2}, headers=typed).endswith(b"\r\n\r\nid=2")


@pytest.mark.parametrize(
    "fields",
    ["id=2", [["id", 2]], *({"id": wrong} for wrong in ({"a": 2}, [{"a": 2}], [[2]], [None]))],
)
def test_fields_of_the_wrong_kind_are_an_error(fields: Any) -> None:
    for change in ({"params": fields}, {"form": fields}):
        with pytest.raises(ProxyError, match="hold names and values"):
            _sent(_FORM_HEAD + b"\r\nid=1", **change)


class _Role(str, Enum):  # noqa: UP042 - str() of a StrEnum would be its value
    ADMIN = "an admin"


@pytest.mark.parametrize(
    "value",
    [
        _Role.ADMIN,
        "a b&c=ü%2B+/~",
        b"\xff a",
        UUID(int=1),
        Decimal("1.50"),
        date(2026, 1, 2),
        1.0,
        -3,
        (1, "a", b"b"),
        {2},
        range(3),
        [],
        "",
    ],
)
def test_fields_are_written_as_urlencode_writes_them(value: Any) -> None:
    for name in ("new", "a b&c=ü", b"\xff", 7):
        fields = {name: value}
        written = "&".join(filter(None, ["id=1", urlencode(fields, doseq=True)])).encode()
        sent = _sent(_FORM_HEAD + b"\r\nid=1", params=fields, form=fields)
        assert sent.startswith(b"POST /a?" + written + b" HTTP/1.1\r\n"), (name, value)
        assert sent.endswith(b"\r\n\r\n" + written), (name, value)
    enums = {_Role.ADMIN: [_Role.ADMIN]}  # of these, urlencode writes the name
    assert b"&an+admin=an+admin HTTP" in _sent(params=enums)


def test_a_misspelled_change_is_an_error_not_an_unchanged_request() -> None:
    with pytest.raises(
        ProxyError, match=r"'header'.*url, params, headers, body, form, json, json_remove, cookies"
    ):
        modified(_INFO, _RAW, {"header": {"A": "b"}})
    with pytest.raises(ProxyError, match="empty"):
        modified(_INFO, b"", {})


def test_filling_in_values_changes_nothing_else() -> None:
    draft = modified(
        _INFO, _RAW, {"headers": {"A": "{{x}}"}, "body": "{{b}}", "url": "https://{{h}}/{{p}}"}
    )
    url, headers, body = (
        "https://real.test/1",
        {**draft.request.headers, "A": "secret"},
        "long body",
    )
    filled = draft.filled(url, headers, body)
    assert filled.target.host == "real.test"
    assert filled.request.encode() == (
        b"POST /1 HTTP/1.1\r\nHost: real.test\r\nCookie: sid=1; lang=en\r\nX-Two:a\r\n"
        b"X-Two:  b \r\nA: secret\r\nContent-Length: 9\r\n\r\nlong body"
    )


def test_framing_that_was_asked_for_stays_with_a_secret_in_the_body() -> None:
    changes = {
        "headers": {"Content-Length": "4", "Transfer-Encoding": "chunked"},
        "body": "0\r\n\r\n{{secret:p}}",
    }
    draft = modified(_INFO, _RAW, changes)
    sent = draft.filled(draft.url, draft.request.headers, "0\r\n\r\npw").request.encode()
    assert b"Content-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\npw" in sent


def test_a_recorded_path_never_changes_the_host() -> None:
    target = Target("shop.test", 443, is_tls=True)
    assert address(target, "/x") == "https://shop.test/x"
    assert built("GET", address(target, "@evil.test/x"), {}, "").target == target


def test_a_request_from_its_parts() -> None:
    draft = built("PUT", "http://t.test:81/a?b", {"A": "1", "transfer-encoding": "chunked"}, "xy")
    assert draft.target == Target("t.test", 81, is_tls=False)
    assert draft.request.encode() == (
        b"PUT /a?b HTTP/1.1\r\nHost: t.test:81\r\nA: 1\r\nContent-Length: 2\r\n\r\nxy"
    )
    assert built("GET", "http://t/", {"host": "x"}, "").request.encode() == (
        b"GET / HTTP/1.1\r\nhost: x\r\n\r\n"
    )


def test_a_response_is_shown_with_its_real_length() -> None:
    body = "ü" * 8193
    raw = b"HTTP/1.1 201 Created\r\nX-A: b:c\r\nbroken line\r\n\r\n" + body.encode()
    shown = response_summary(raw)
    assert shown is not None
    assert (shown["status_code"], shown["headers"]) == (201, {"X-A": "b:c"})
    assert (shown["length"], shown["body_truncated"]) == (2 * 8193, True)
    assert len(shown["body"]) == 8192


def test_every_value_of_a_header_is_shown() -> None:
    raw = b"HTTP/1.1 200 OK\r\nSet-Cookie: sid=1\r\nA: b\r\nset-cookie: csrf=2\r\n\r\n"
    shown = response_summary(raw)
    assert shown is not None
    assert shown["headers"] == {"Set-Cookie": "sid=1\ncsrf=2", "A": "b"}


def test_a_secret_at_the_cut_of_a_response_is_masked() -> None:
    raw = b"HTTP/1.1 200 OK\r\n\r\n" + b"x" * 8186 + b"tok-123456789"
    shown = response_summary(raw, mask=lambda text: text.replace("tok-123456789", "***"))
    assert shown is not None
    assert "tok-" not in shown["body"]


def test_many_chunks_are_put_together_quickly() -> None:
    chunks = b"1\r\na\r\n" * 200_000 + b"0\r\n\r\n"
    raw = b"POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n" + chunks
    begun = time.process_time()
    assert parse_request(raw).content == "a" * 200_000
    assert time.process_time() - begun < 5


@pytest.mark.parametrize("raw", [None, b"", b"garbage", b"HTTP/1.1 abc\r\n\r\n"])
def test_an_unreadable_response_is_none(raw: bytes | None) -> None:
    assert parse_response(raw) is None
    assert response_summary(raw) is None


def test_bytes_that_are_no_text_can_be_shown() -> None:
    printable(parse_request(b"GET /\xff HTTP/1.1\r\n\r\n\xfe").body).encode()


def test_a_placeholder_in_a_parameter_is_not_encoded() -> None:
    changes = {"params": {"t": "{{key}} b"}}
    for value in ("{{key}} b", b"{{key}} b"):
        changed = {"params": {"t": value}}
        kept = modified(_INFO, _RAW, changed, placeholders=re.compile(r"\{\{\w+\}\}"))
        assert kept.url.endswith("t={{key}}+b")
    form = {"form": changes["params"]}
    kept = modified(_INFO, _FORM_HEAD + b"\r\n", form, placeholders=re.compile(r"\{\{\w+\}\}"))
    assert kept.request.body == "t={{key}}+b"
    assert modified(_INFO, _RAW, changes).url.endswith("t=%7B%7Bkey%7D%7D+b")


def test_only_new_fields_hold_placeholders() -> None:
    raw = _FORM_HEAD + b"\r\nq=%7B%7Bkey%7D%7D&id=1"
    form = {"form": {"id": "{{key}}", "{{name}} x": 2}}
    kept = modified(_INFO, raw, form, placeholders=re.compile(r"\{\{\w+\}\}"))
    assert kept.request.body == "q=%7B%7Bkey%7D%7D&id={{key}}&%7B%7Bname%7D%7D+x=2"


def test_a_placeholder_is_never_the_name_of_a_field() -> None:
    """The target chooses the names, and would get the secret from whoever tests such a field."""
    raw = b"POST /a?%7B%7Bkey%7D%7D=1 HTTP/1.1\r\nContent-Type: application/x-www-form-urlencoded"
    raw += b"\r\n\r\n%7B%7Bkey%7D%7D=1"
    for name in ("{{key}}", b"{{key}}"):
        fields = {name: "'", "new {{key}}": "{{key}}"}
        changes = {"params": fields, "form": fields}
        kept = modified(_INFO, raw, changes, placeholders=re.compile(r"\{\{\w+\}\}"))
        written = "%7B%7Bkey%7D%7D=%27&new+%7B%7Bkey%7D%7D={{key}}"
        assert kept.url.partition("?")[2] == written
        assert kept.request.path == f"/a?{written}"
        assert kept.request.body == written
