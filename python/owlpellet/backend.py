"""The types of the recorded traffic."""

from __future__ import annotations

import re
from dataclasses import dataclass
from typing import TYPE_CHECKING, Literal


if TYPE_CHECKING:
    from datetime import datetime


RequestPart = Literal["request", "response"]
SortBy = Literal[
    "timestamp",
    "host",
    "method",
    "path",
    "status_code",
    "response_time",
    "response_size",
    "source",
]
SortOrder = Literal["asc", "desc"]
SitemapDepth = Literal["DIRECT", "ALL"]


class ProxyError(Exception):
    """The proxy refused a call or failed at it, for example over a bad filter."""


# From the proxy, see noteCut, noteBroken, noteIncomplete and noteLateBody in
# internal/proxy/session.go.
_INCOMPLETE = (
    "bytes of the request body were recorded",
    "the client stopped sending within the request",
    "the request is not complete",
)
_ONLY_A_BODY = "the body of a request that the target had already refused"
_HEAD_END = re.compile(rb"\n\r?\n")


@dataclass(frozen=True)
class RequestInfo:
    """A recorded request. ``id`` is a number as text and grows with each request.

    ``agent`` is the name its sender gave, which proves nothing. ``repeats`` is the id of
    the request it was made from.
    """

    id: str
    host: str
    port: int
    method: str
    path: str
    query: str
    is_tls: bool
    created_at: datetime
    agent: str | None = None
    repeats: str | None = None


@dataclass(frozen=True)
class ResponseInfo:
    id: str
    status_code: int
    length: int
    created_at: datetime
    roundtrip_ms: int | None  # None: not measured


@dataclass(frozen=True)
class HistoryRow:
    cursor: str
    request: RequestInfo
    response: ResponseInfo | None


@dataclass(frozen=True)
class HistoryPage:
    """Cursors are only valid for the same filter and order.

    ``total`` counts what matches the filter on all pages; None when that takes long.
    """

    rows: list[HistoryRow]
    has_next: bool
    has_previous: bool
    start_cursor: str | None
    end_cursor: str | None
    total: int | None = None


@dataclass(frozen=True)
class RawRequest:
    id: str
    host: str
    port: int
    is_tls: bool
    raw: bytes


@dataclass(frozen=True)
class Exchange:
    """A request with its response as HTTP/1.1 text.

    An HTTP/1 request is byte for byte what was sent; an HTTP/2 request is written
    the same way. The body of the response is readable: without compression and
    without the framing of chunks. ``note`` says what is odd about the exchange.
    """

    request: RequestInfo
    request_raw: bytes | None
    response_raw: bytes | None
    note: str | None = None

    def why_not_repeatable(self, *, new_body: bool) -> str | None:
        """The reason why this entry cannot be sent again as a request."""
        if self.request.method == "WEBSOCKET":
            return "This is a WebSocket message. Only the request that opened it can be repeated"
        if not self.request_raw or _ONLY_A_BODY in (self.note or ""):
            return f"This entry has no request: {self.note or 'only an answer was recorded'}"
        if not any(said in (self.note or "") for said in _INCOMPLETE):
            return None
        if not _HEAD_END.search(self.request_raw or b""):
            return "The recorded request ends within its headers. Send it yourself"
        if new_body:
            return None
        return "The recorded request body is not complete. Give a new body, or send it yourself"


@dataclass(frozen=True)
class Target:
    host: str
    port: int
    is_tls: bool


@dataclass(frozen=True)
class ReplayOutcome:
    """``ok`` means that an answer came. ``request_id`` names the replay in the history.

    ``error`` says why there is no answer, ``note`` what is odd about the one that came.
    """

    ok: bool
    request_id: str | None
    error: str | None
    elapsed_ms: int
    response_raw: bytes | None
    note: str | None = None


@dataclass(frozen=True)
class HistoryScope:
    """A filter for the recorded traffic. It never limits what may be sent."""

    id: str
    name: str
    allowlist: list[str]
    denylist: list[str]
