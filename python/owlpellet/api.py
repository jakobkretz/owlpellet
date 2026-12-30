"""Search and repeat the recorded traffic from Python.

    from owlpellet import list_requests, view_request, repeat_request

``python -m owlpellet serve`` answers the same calls for another program, over its
input and output, and ``python -m owlpellet index`` keeps the search index current.
The environment says where things are:

    OWLPELLET_HISTORY   the history (default ~/.owlpellet/history.db)
    OWLPELLET_PROXY     the program that sends (default owlpellet, on the PATH)
    OWLPELLET_ADDRESS   where the proxy listens (default 127.0.0.1:48080)
    OWLPELLET_UPSTREAM  host:port of an HTTP proxy that is the way out
    OWLPELLET_AGENT     the name that repeat_request and send_request record as the sender

Only the standard library is used.
"""

from __future__ import annotations

import base64
import contextlib
import dataclasses
import json
import os
import re
import signal
import socket
import sqlite3
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any, Literal

from owlpellet.backend import (
    Exchange,
    HistoryPage,
    HistoryScope,
    ProxyError,
    ReplayOutcome,
    Target,
)
from owlpellet.history_store import HistoryStore
from owlpellet.message import modified, response_summary


if TYPE_CHECKING:
    from owlpellet.backend import SitemapDepth, SortBy, SortOrder


_ADDRESS = "127.0.0.1:48080"
_SENDER = "owlpellet"
_ANSWER_SECONDS = 30
_SENDER_SECONDS = 150  # connecting and TLS have limits of their own
_START_SECONDS = 40.0
_CALLS = frozenset(
    {
        "create_scope",
        "delete_scope",
        "existing_ids",
        "get_exchange",
        "get_scope",
        "list_raw_requests",
        "list_requests",
        "list_scopes",
        "sitemap",
        "sitemap_entry",
        "update_scope",
    }
)  # of HistoryStore, for another program


def _history() -> Path:
    named = os.environ.get("OWLPELLET_HISTORY")
    return Path(named) if named else Path.home() / ".owlpellet" / "history.db"


def _address() -> tuple[str, int]:
    host, _, port = os.environ.get("OWLPELLET_ADDRESS", _ADDRESS).rpartition(":")
    return host.strip("[]"), int(port)


def _store(*, new: bool = False) -> HistoryStore:
    path = _history()
    if not new and not path.exists():
        raise ProxyError(
            f"There is no history at {path}. The proxy makes it; OWLPELLET_HISTORY says where it is"
        )
    try:
        return HistoryStore(path)
    except (OSError, sqlite3.Error) as exc:
        raise ProxyError(f"The history {path} cannot be opened: {exc}") from exc


def list_requests(
    search: str | None = None,
    *,
    first: int = 50,
    after: str | None = None,
    sort_by: SortBy = "timestamp",
    sort_order: SortOrder = "desc",
    scope_id: str | None = None,
) -> HistoryPage:
    """Recorded requests that match ``search``, for example ``host=shop.test status>=400``.

    Each of ``.rows`` has ``.request`` (id, host, port, method, path, query, is_tls,
    created_at, agent, repeats, kind, part_of) and ``.response`` (status_code, length,
    roundtrip_ms) or None. ``.total`` counts all matches, or is None when that takes too long.
    While ``.has_next`` is true, ``.end_cursor`` is the ``after`` of the next page. ``first``
    is at most 1000. Not every entry is a request: ``kind=request`` finds only those.

    ``sort_by`` is timestamp, host, method, path, status_code, response_time, response_size
    or source, ``sort_order`` is desc or asc. ``scope_id`` names a filter of ``scope_rules``.
    """
    with _store() as store:
        return store.list_requests(
            filter_=search,
            first=first,
            after=after,
            sort_by=sort_by,
            sort_order=sort_order,
            scope_id=scope_id,
        )


def view_request(request_id: str | int) -> Exchange:
    """The exchange with ``.request_raw`` and ``.response_raw`` as bytes.

    ``.request`` is as in ``list_requests``. ``.note`` says what went wrong or is odd.
    ``.request_complete`` and ``.response_complete`` are False when a part is missing in the
    history, and None when nobody knows or there is none.
    """
    with _store() as store:
        found = store.get_exchange(str(request_id))
    if found is None:
        raise ProxyError(f"Request {request_id} not found")
    return found


def repeat_request(
    request_id: str | int,
    modifications: dict[str, Any] | None = None,
    *,
    agent: str | None = None,
) -> ReplayOutcome:
    """Send a recorded request again, changed only where ``modifications`` says so, for
    example ``{"method": "PUT", "headers": {"Authorization": None}}``.

    Everything else stays byte for byte the same. The new exchange names the recorded one
    in ``.repeats``. ``agent`` is as in ``send_request``.

    ``.ok`` is False when no answer came, ``.error`` says why. ``.response_raw`` holds the
    answer as bytes, ``.request_id`` the id of the new exchange, ``.elapsed_ms`` the time
    and ``.note`` what else happened on the connection. ``.response_complete`` is False when
    a part of the answer is missing, and None when nobody knows.
    """
    recorded = view_request(request_id)
    if problem := recorded.why_not_repeatable(new_body="body" in (modifications or {})):
        raise ProxyError(problem)
    draft = modified(recorded.request, recorded.request_raw or b"", modifications or {})
    target = draft.target
    return send_request(
        draft.request.encode(),
        host=target.host,
        port=target.port,
        is_tls=target.is_tls,
        agent=agent,
        repeats=recorded.request.id,
    )


def send_request(
    raw: bytes,
    *,
    host: str,
    port: int,
    is_tls: bool,
    agent: str | None = None,
    repeats: str | int | None = None,
) -> ReplayOutcome:
    """Send exactly these bytes, valid HTTP or not, and record the exchange.

    A first line that ends in ``HTTP/2`` is sent as HTTP/2. ``agent`` is the name recorded
    as the sender, else that in OWLPELLET_AGENT. ``repeats`` is the id of the entry this
    request was made from. The outcome is as in ``repeat_request``.
    """
    target = f"[{host}]:{port}" if ":" in host else f"{host}:{port}"
    command = [os.environ.get("OWLPELLET_PROXY", _SENDER), "send", "-history", str(_history())]
    command += ["-target", target, "-limit", f"{_ANSWER_SECONDS}s", f"-tls={str(is_tls).lower()}"]
    command += ["-own-port", str(_address()[1])]
    if upstream := os.environ.get("OWLPELLET_UPSTREAM"):
        command += ["-upstream", upstream]
    if agent := agent or os.environ.get("OWLPELLET_AGENT"):
        command += [f"-agent={agent}"]
    if repeats is not None:
        if not re.fullmatch(r"[0-9]{1,18}", str(repeats)):
            raise ProxyError(f"Nothing was sent, repeats needs the id of an entry, not {repeats}")
        command += [f"-repeats={int(repeats)}"]  # Go would read 010 as 8
    try:
        done = subprocess.run(  # noqa: S603  # nosec B603
            command, input=raw, capture_output=True, check=False, timeout=_SENDER_SECONDS
        )
    except OSError as exc:
        raise ProxyError(f"The sender {command[0]} cannot be started: {exc.strerror}") from exc
    except subprocess.TimeoutExpired as exc:
        raise ProxyError("The sender did not end. The request may have reached the target") from exc
    if not done.stdout.endswith(b"\n"):  # else it says what happened, also when a signal ended it
        said = done.stderr.decode("utf-8", "replace").strip()[-500:]
        raise ProxyError(f"The sender failed: {said}")
    found = json.loads(done.stdout)
    response = found.get("response")
    return ReplayOutcome(
        ok=response is not None,
        request_id=str(found["id"]),
        error=found.get("error"),
        elapsed_ms=int(found["elapsed_ms"]),
        response_raw=None if response is None else base64.b64decode(response),
        note=found.get("note"),
        request_complete=found.get("request_complete"),
        response_complete=found.get("response_complete"),
    )


def list_sitemap(
    parent_id: str | None = None,
    *,
    scope_id: str | None = None,
    depth: SitemapDepth = "DIRECT",
    page: int = 1,
) -> dict[str, Any]:
    """The hosts, or what lies below ``parent_id``; ``depth="ALL"`` lists every endpoint.

    A dictionary. Each of its ``entries`` has an ``id`` that can be the next ``parent_id``.
    """
    with _store() as store:
        return store.sitemap(scope_id=scope_id, parent_id=parent_id, depth=depth, page=page)


def view_sitemap_entry(entry_id: str) -> dict[str, Any]:
    """An entry with its newest requests and the names of its parameters."""
    with _store() as store:
        return store.sitemap_entry(entry_id)


def scope_rules(
    action: Literal["get", "list", "create", "update", "delete"],
    *,
    allowlist: list[str] | None = None,
    denylist: list[str] | None = None,
    scope_id: str | None = None,
    scope_name: str | None = None,
) -> HistoryScope | list[HistoryScope] | None:
    """Named filters for the recorded traffic, for ``scope_id`` of the other functions.

    ``action`` is get, list, create, update or delete. The lists hold host patterns such as
    ``*.shop.test``. A filter only narrows what is listed, it does not stop a request.
    """
    actions = ("get", "list", "create", "update", "delete")
    if action not in actions:
        raise ProxyError(f"action is one of: {', '.join(actions)}")
    if action in {"get", "update", "delete"} and not scope_id:
        raise ProxyError(f"scope_id is required for {action}")
    if action in {"create", "update"} and not scope_name:
        raise ProxyError(f"scope_name is required for {action}")
    number, name = scope_id or "", scope_name or ""
    with _store() as store:
        if action == "list":
            return store.list_scopes()
        if action == "get":
            return store.get_scope(number)
        if action == "create":
            return store.create_scope(name, allowlist=allowlist, denylist=denylist)
        if action == "update":
            return store.update_scope(number, name, allowlist=allowlist, denylist=denylist)
        store.delete_scope(number)
        return None


# --- calls of another program ---


def _wait_for_proxy() -> None:
    address = _address()
    deadline = time.monotonic() + _START_SECONDS
    while True:
        with contextlib.suppress(OSError), socket.create_connection(address, timeout=1) as probe:
            if probe.getsockname() != probe.getpeername():  # else it met itself, on Linux
                return
        if time.monotonic() > deadline:
            raise ProxyError("The proxy did not start")
        time.sleep(0.1)


def _call(store: HistoryStore, method: str, arguments: dict[str, Any]) -> Any:
    if method == "replay":
        target = Target(**arguments["target"])
        raw = base64.b64decode(arguments["raw"])
        return send_request(
            raw,
            host=target.host,
            port=target.port,
            is_tls=target.is_tls,
            agent=arguments.get("agent"),
            repeats=arguments.get("repeats"),
        )
    if method not in _CALLS:
        raise ProxyError(f"There is no call {method}")
    return getattr(store, method)(**arguments)


def _as_json(value: Any) -> Any:
    if isinstance(value, bytes):
        return base64.b64encode(value).decode()
    if isinstance(value, datetime):
        return value.isoformat()
    if isinstance(value, set):
        return sorted(value)
    if dataclasses.is_dataclass(value) and not isinstance(value, type):
        return {field.name: getattr(value, field.name) for field in dataclasses.fields(value)}
    raise TypeError(type(value).__name__)


def _serve() -> None:
    """Answer one call after the other, each a line of JSON, until the caller is gone.

    The empty line before an answer tells the caller that the call has begun.
    """
    store: HistoryStore | None = None
    for line in sys.stdin.buffer:
        sys.stdout.write("\n")
        sys.stdout.flush()
        asked = json.loads(line)
        # Ends the process even inside a regular expression, which no exception could.
        signal.alarm(asked["seconds"])
        answer: dict[str, Any] = {"id": asked["id"]}
        try:
            if asked["method"] == "wait":  # the folder of the history may not be there yet
                _wait_for_proxy()
                answer["result"] = None
            else:
                store = store or _store()
                answer["result"] = _call(store, asked["method"], asked["arguments"])
        except ProxyError as exc:
            answer["error"] = str(exc)
        except (AttributeError, KeyError, TypeError, ValueError, sqlite3.Error) as exc:
            answer["error"] = f"{asked['method']} failed: {type(exc).__name__}: {exc}"
        text = json.dumps(answer, default=_as_json)
        signal.alarm(0)
        sys.stdout.write(f"{text}\n")
        sys.stdout.flush()


def main(arguments: list[str]) -> int:
    if arguments == ["serve"]:
        _serve()
    elif arguments == ["index"]:
        try:
            store = _store(new=True)
        except ProxyError as exc:
            sys.stderr.write(f"{exc}\n")
            return 1
        with store:
            store.keep_indexed()
    else:
        sys.stderr.write("usage: python -m owlpellet serve | index | help\n")
        return 2
    return 0


__all__ = [
    "list_requests",
    "list_sitemap",
    "repeat_request",
    "response_summary",
    "scope_rules",
    "send_request",
    "view_request",
    "view_sitemap_entry",
]
