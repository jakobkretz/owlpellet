"""The real proxy, the real history and the Python side, against a local target."""

from __future__ import annotations

import base64
import contextlib
import json
import re
import signal
import socket
import sqlite3
import subprocess
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import TYPE_CHECKING, Any

import pytest

import owlpellet
from owlpellet import api
from owlpellet.message import modified
from tests.running import ROOT, Running, ask, free_port, running_proxy


if TYPE_CHECKING:
    from collections.abc import Callable, Iterator
    from pathlib import Path


class _Shop(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self) -> None:
        sent = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode()
        said = {"path": self.path, "body": sent, "user": self.headers.get("X-User", "")}
        body = json.dumps(said).encode()
        if self.path == "/early":
            self.send_response_only(103)
            self.send_header("Link", "</style.css>; rel=preload")
            self.end_headers()
        self.send_response(404 if self.path.startswith("/nothing") else 200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_POST = do_PUT = do_GET  # noqa: N815

    def handle_expect_100(self) -> bool:
        self.send_response(401)
        self.send_header("Content-Length", "0")
        self.end_headers()
        self.rfile.read(int(self.headers["Content-Length"]))
        return False

    def log_message(self, *_: Any) -> None:
        pass


class _ShopServer(ThreadingHTTPServer):
    request_queue_size = 64  # with the usual 5, macOS refuses some of many at once


@pytest.fixture(scope="module")
def shop() -> Iterator[int]:
    server = _ShopServer(("127.0.0.1", 0), _Shop)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    yield server.server_address[1]
    server.shutdown()
    server.server_close()


def _use(monkeypatch: pytest.MonkeyPatch, proxy: Running) -> None:
    for name, value in proxy.environment.items():
        monkeypatch.setenv(name, value)


@pytest.fixture
def proxy(tmp_path: Path, program: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[Running]:
    with running_proxy(tmp_path, program) as running:
        _use(monkeypatch, running)
        yield running


@pytest.fixture
def serve(proxy: Running) -> Iterator[subprocess.Popen[bytes]]:
    with proxy.start("serve") as process:
        yield process
        process.kill()


def _through(proxy: Running, raw: bytes) -> bytes:
    """What a client of the proxy gets for these bytes."""
    with socket.create_connection(("127.0.0.1", proxy.port), timeout=20) as client:
        client.sendall(raw)
        client.shutdown(socket.SHUT_WR)
        return b"".join(iter(lambda: client.recv(65536), b""))


def _browse(proxy: Running, port: int, path: str, headers: str = "", body: str = "") -> None:
    method = "POST" if body else "GET"
    length = f"Content-Length: {len(body)}\r\n" if body else ""
    answer = _through(
        proxy,
        f"{method} http://127.0.0.1:{port}{path} HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\n"
        f"{headers}{length}Connection: close\r\n\r\n{body}".encode(),
    )
    assert answer.startswith(b"HTTP/1.1 "), answer


def _until(done: Callable[[], bool]) -> None:
    """An exchange is recorded after the client has its answer."""
    deadline = time.monotonic() + 20
    while not done():
        assert time.monotonic() < deadline
        time.sleep(0.05)


def _recorded(count: int) -> None:
    _until(lambda: owlpellet.list_requests().total == count)


def _body(outcome: Any) -> dict[str, Any]:
    said: dict[str, Any] = json.loads(outcome.response_raw.partition(b"\r\n\r\n")[2])
    return said


def test_browse_find_change_and_send_again(proxy: Running, shop: int) -> None:
    _browse(proxy, shop, "/api/orders?id=1", "X-User: alice\r\nx-ODD:  kept \r\n")
    _browse(proxy, shop, "/nothing")
    _recorded(2)

    found = owlpellet.list_requests("path:/api status=200")
    assert found.total == 1
    number = found.rows[0].request.id
    seen = owlpellet.view_request(number)
    assert b"x-ODD:  kept \r\n" in (seen.request_raw or b"")
    assert b'"user": "alice"' in (seen.response_raw or b"")

    changes = {"params": {"id": "2"}, "headers": {"X-User": "bob"}}
    replay = owlpellet.repeat_request(number, changes)
    assert replay.ok, replay
    assert (_body(replay)["path"], _body(replay)["user"]) == ("/api/orders?id=2", "bob")
    shown = owlpellet.response_summary(replay.response_raw)
    assert shown is not None
    assert shown["status_code"] == 200

    replays = owlpellet.list_requests("source=replay")
    assert [row.request.id for row in replays.rows] == [replay.request_id]
    sent = owlpellet.view_request(replay.request_id or "")
    assert b"x-ODD:  kept \r\n" in (sent.request_raw or b"")


def test_a_request_again_with_another_method_and_no_login(proxy: Running, shop: int) -> None:
    form = "Content-Type: application/x-www-form-urlencoded\r\n"
    login = "X-User: alice\r\nCookie: sid=1\r\n"
    _browse(proxy, shop, "/api/orders?id=1", login + form, body="a=1&b=2")
    _recorded(1)
    changes = {"method": "PUT", "headers": {"X-User": None}, "cookies": {"sid": None}}
    replay = owlpellet.repeat_request(1, {**changes, "form": {"a": "x&y"}})
    assert _body(replay)["body"] == "a=x%26y&b=2"
    assert _body(replay)["user"] != "alice"
    (row,) = owlpellet.list_requests("source=replay method=PUT").rows
    raw = owlpellet.view_request(row.request.id).request_raw or b""
    assert raw.startswith(b"PUT /api/orders?id=1 ")
    assert b"X-User" not in raw
    assert b"Cookie" not in raw


def test_sitemap_and_scopes(proxy: Running, shop: int) -> None:
    _browse(proxy, shop, "/api/orders", body="a=1&b=2")
    _browse(proxy, shop, "/nothing")
    _recorded(2)
    root = f"http://127.0.0.1:{shop}/"

    assert [entry["id"] for entry in owlpellet.list_sitemap()["entries"]] == [root]
    below = owlpellet.list_sitemap(root, depth="ALL")
    assert [entry["id"] for entry in below["entries"]] == [f"POST {root}api/orders"]
    assert below["hidden_without_content"] == 1
    entry = owlpellet.view_sitemap_entry(f"POST {root}api/orders")
    assert entry["entry"]["requests"] == 1

    made: Any = owlpellet.scope_rules("create", scope_name="x", denylist=["127.*"])
    assert owlpellet.list_requests(scope_id=made.id).rows == []
    changed: Any = owlpellet.scope_rules(
        "update", scope_id=made.id, scope_name="b", allowlist=["b.*"], denylist=["c.*"]
    )
    assert (changed.name, changed.allowlist, changed.denylist) == ("b", ["b.*"], ["c.*"])
    wrong: Any = "Update"
    with pytest.raises(owlpellet.ProxyError, match="get, list, create, update, delete"):
        owlpellet.scope_rules(wrong, scope_id=made.id, scope_name="b")
    assert owlpellet.scope_rules("get", scope_id=made.id) == changed
    assert owlpellet.scope_rules("list") == [changed]
    owlpellet.scope_rules("delete", scope_id=made.id)
    assert owlpellet.scope_rules("get", scope_id=made.id) is None


def test_a_dead_target_is_no_answer(proxy: Running) -> None:
    dead = free_port()
    answer = _through(proxy, f"GET http://127.0.0.1:{dead}/ HTTP/1.1\r\nHost: x\r\n\r\n".encode())
    assert answer.startswith(b"HTTP/1.1 502 ")
    assert b"owlpellet: " in answer
    _recorded(1)
    (row,) = owlpellet.list_requests("-status:*").rows
    assert row.response is None
    assert "refused" in (owlpellet.view_request(row.request.id).note or "")
    replay = owlpellet.repeat_request(row.request.id)
    assert not replay.ok
    assert "refused" in (replay.error or "")
    _browse(proxy, dead, "/", body="a=1")  # nobody has read this body
    _recorded(3)
    with pytest.raises(owlpellet.ProxyError, match="not complete"):
        owlpellet.repeat_request(3)


def test_exactly_these_bytes_are_sent(proxy: Running, shop: int) -> None:
    raw = b"GET /raw HTTP/1.1\r\nHost: x\r\nX-Bad : 1\r\n\r\n"
    sent = owlpellet.send_request(raw, host="127.0.0.1", port=shop, is_tls=False)
    assert owlpellet.view_request(sent.request_id or "").request_raw == raw
    assert proxy.history.stat().st_mode & 0o77 == 0


def test_searches_replays_and_traffic_at_the_same_time(proxy: Running, shop: int) -> None:
    def load() -> None:
        for number in range(60):
            _browse(proxy, shop, f"/load/{number}")

    def replay(number: int) -> Any:
        raw = f"GET /r{number} HTTP/1.1\r\nHost: x\r\n\r\n".encode()
        return owlpellet.send_request(raw, host="127.0.0.1", port=shop, is_tls=False)

    _browse(proxy, shop, "/first")
    _recorded(1)
    with ThreadPoolExecutor(17) as pool:
        loading = pool.submit(load)
        replays = [pool.submit(replay, number) for number in range(8)]
        lists = [pool.submit(owlpellet.list_requests, "host=127.0.0.1") for _ in range(8)]
        for number, sent in enumerate(replays):
            assert _body(sent.result())["path"] == f"/r{number}"
        assert all(page.result().rows for page in lists)
        loading.result()
    _recorded(69)


def _login(agent: str) -> str:
    return f"Proxy-Authorization: Basic {base64.b64encode(f'{agent}:x'.encode()).decode()}\r\n"


def test_three_agents_share_one_history(proxy: Running, shop: int) -> None:
    def work(agent: str) -> None:
        for number in range(20):
            _browse(proxy, shop, f"/{agent}/{number}", _login(agent))

    agents = ["recon", "scanner-1", "verifier"]
    with ThreadPoolExecutor(3) as pool:
        list(pool.map(work, agents))
    _browse(proxy, shop, "/nobody")
    _recorded(61)
    for agent in agents:
        page = owlpellet.list_requests(f"agent={agent}")
        assert page.total == 20
        assert {row.request.agent for row in page.rows} == {agent}
        assert {row.request.path.split("/")[1] for row in page.rows} == {agent}
    (nobody,) = owlpellet.list_requests("-agent:*").rows
    assert (nobody.request.path, nobody.request.agent) == ("/nobody", None)


def test_a_repeat_names_its_original_and_its_agent(
    proxy: Running, shop: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    _browse(proxy, shop, "/order?id=1", _login("recon"))
    _recorded(1)
    first = owlpellet.repeat_request(1, {"params": {"id": "2"}}, agent="scanner-1")
    monkeypatch.setenv("OWLPELLET_AGENT", "verifier")
    second = owlpellet.repeat_request(first.request_id or "")
    owlpellet.repeat_request("01")

    seen = owlpellet.view_request(second.request_id or "").request
    assert (seen.agent, seen.repeats) == ("verifier", first.request_id)
    seen = owlpellet.view_request(seen.repeats or "").request
    assert (seen.agent, seen.repeats) == ("scanner-1", "1")
    seen = owlpellet.view_request(seen.repeats or "").request
    assert (seen.agent, seen.repeats) == ("recon", None)
    assert owlpellet.list_requests("repeats=1").total == 2
    assert owlpellet.list_requests("repeats=1 agent=verifier").total == 1


@pytest.mark.parametrize(
    ("wrong", "problem"),
    [
        ({"agent": "a b"}, "no name for an agent"),
        ({"repeats": 99}, "no entry 99"),
        ({"repeats": "#1"}, "needs the id of an entry, not #1"),
    ],
)
def test_a_wrong_origin_stops_the_request(
    proxy: Running, shop: int, wrong: dict[str, Any], problem: str
) -> None:
    with pytest.raises(owlpellet.ProxyError, match=f"othing was sent.*{problem}"):
        owlpellet.send_request(
            b"GET / HTTP/1.1\r\n\r\n", host="127.0.0.1", port=shop, is_tls=False, **wrong
        )
    assert owlpellet.list_requests().total == 0


def test_a_large_upload_is_repeated_whole(proxy: Running, shop: int) -> None:
    body = "x" * 3_000_000
    _browse(proxy, shop, "/upload", body=body)
    _recorded(1)
    replay = owlpellet.repeat_request(1, {"headers": {"X-User": "b"}})
    assert _body(replay)["body"] == body
    sent = owlpellet.view_request(replay.request_id or "")
    assert (sent.request_raw or b"").endswith(b"\r\n\r\n" + body.encode())
    assert sent.note is None


def test_a_request_recorded_in_part_is_not_repeated(proxy: Running, shop: int) -> None:
    """The proxy and the Python side have to agree on how that is noted."""
    _browse(proxy, shop, "/upload", body="x" * (10 * 1024 * 1024 + 1))
    _recorded(1)
    seen = owlpellet.view_request(1)  # the shop says all of the body again
    assert (seen.request_complete, seen.response_complete) == (False, False)
    with pytest.raises(owlpellet.ProxyError, match="not complete"):
        owlpellet.repeat_request(1)
    assert owlpellet.repeat_request(1, {"body": "short"}).ok

    half = f"POST http://127.0.0.1:{shop}/ HTTP/1.1\r\nHost: x\r\nContent-Length: 9\r\n\r\nhalf"
    _through(proxy, half.encode())
    _recorded(3)
    with pytest.raises(owlpellet.ProxyError, match="not complete"):
        owlpellet.repeat_request(3)

    # With a new body, the half of a header would be sent as if it were all of it.
    head = f"POST http://127.0.0.1:{shop}/ HTTP/1.1\r\nHost: x\r\nAuthorization: Bea"
    _through(proxy, head.encode())
    _recorded(4)
    for changes in ({}, {"body": "new"}):
        with pytest.raises(owlpellet.ProxyError, match="ends within its headers"):
            owlpellet.repeat_request(4, changes)


def test_a_body_that_came_after_its_refusal_is_no_request(proxy: Running, shop: int) -> None:
    """Go sends it all the same. With an empty line in it, it can look like a whole request."""
    body = b"--x\r\nA: b\r\n\r\nc"
    head = f"POST http://127.0.0.1:{shop}/upload HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\n"
    with socket.create_connection(("127.0.0.1", proxy.port), timeout=20) as client:
        client.sendall(f"{head}Content-Length: {len(body)}\r\n\r\n".encode())
        assert client.recv(999).startswith(b"HTTP/1.1 401 ")
        client.sendall(body)
    _recorded(2)
    late, refused = (row.request.id for row in owlpellet.list_requests().rows)
    seen = owlpellet.view_request(late)
    assert seen.request_raw == body
    assert (seen.request.kind, seen.request.part_of) == ("late_body", refused)
    assert (seen.request_complete, seen.response_complete) == (True, None)
    for changes in ({}, {"body": "new"}):
        with pytest.raises(owlpellet.ProxyError, match="has no request: the body of a request"):
            owlpellet.repeat_request(late, changes)
    seen = owlpellet.view_request(refused)
    assert (seen.request.kind, seen.request.part_of) == ("request", None)
    assert (seen.request_complete, seen.response_complete) == (False, True)
    with pytest.raises(owlpellet.ProxyError, match="not complete"):
        owlpellet.repeat_request(refused)


def test_an_interim_answer_is_not_in_the_way(proxy: Running, shop: int) -> None:
    """Whoever looks for the first entry of an address finds the request."""
    _browse(proxy, shop, "/early")
    _recorded(2)
    rows = owlpellet.list_requests("path=/early", sort_order="asc").rows
    first, interim = (row.request for row in rows)
    assert (first.id, first.kind, first.part_of) == ("1", "request", None)
    assert (interim.id, interim.kind, interim.part_of) == ("2", "interim", "1")
    assert first.created_at < interim.created_at
    for search in ("method=GET", "kind=request"):
        assert [row.request.id for row in owlpellet.list_requests(search).rows] == ["1"]
    for search in ("kind=interim", "part_of=1"):
        assert [row.request.id for row in owlpellet.list_requests(search).rows] == ["2"]
    replay = owlpellet.repeat_request(first.id)
    assert _body(replay)["path"] == "/early"
    assert (replay.request_id, replay.request_complete, replay.response_complete) == (
        *("3", True),
        True,
    )
    assert replay.note == "the target sent an interim answer first, see the history entry 4"
    seen = owlpellet.view_request(interim.id)
    assert (seen.response_raw or b"").startswith(b"HTTP/1.1 103 ")
    assert (seen.request_complete, seen.response_complete) == (None, True)
    with pytest.raises(owlpellet.ProxyError, match="has no request: an interim answer, the real"):
        owlpellet.repeat_request(interim.id)


def test_an_answer_says_whether_it_is_complete(proxy: Running) -> None:
    """An odd answer has a note too, so the note alone does not tell."""
    answers = {
        "/whole": (b"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello", True),
        "/odd": (b"HTTP/1.1 200 OK\r\nContent-Length : 5\r\n\r\nhello", True),
        "/packed": (
            b"HTTP/1.1 200 OK\r\nContent-Encoding: x\r\nContent-Length: 5\r\n\r\nhello",
            True,
        ),
        "/half": (b"HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nhello", False),
        "/silent": (b"", None),
    }
    with socket.create_server(("127.0.0.1", 0)) as target:

        def answer() -> None:
            for _ in range(2 * len(answers)):
                with target.accept()[0] as client:
                    path = client.recv(9999).split()[1].decode()
                    client.sendall(answers[path][0])

        threading.Thread(target=answer, daemon=True).start()
        for number, (path, (_, complete)) in enumerate(answers.items(), 1):
            _through(
                proxy,
                f"GET http://127.0.0.1:{target.getsockname()[1]}{path} HTTP/1.1\r\n"
                "Host: x\r\nConnection: close\r\n\r\n".encode(),
            )
            _recorded(2 * number - 1)
            seen = owlpellet.view_request(2 * number - 1)
            assert (seen.request_complete, seen.response_complete) == (True, complete), path
            assert (seen.note is None) == (path == "/whole")
            replay = owlpellet.repeat_request(2 * number - 1)
            assert (replay.request_complete, replay.response_complete) == (True, complete), path


def test_a_restarted_proxy_continues_the_history(
    tmp_path: Path, program: Path, shop: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    with running_proxy(tmp_path, program) as first:
        _browse(first, shop, "/one")
    (tmp_path / "ca").rename(tmp_path / "old-ca")
    with running_proxy(tmp_path, program) as second:
        _use(monkeypatch, second)
        _browse(second, shop, "/two")
        _recorded(2)
    paths = [row.request.path for row in owlpellet.list_requests(sort_order="asc").rows]
    assert paths == ["/one", "/two"]


@pytest.mark.parametrize("stop", [signal.SIGTERM, signal.SIGHUP])
def test_what_is_open_when_the_proxy_ends_is_recorded(
    tmp_path: Path, program: Path, monkeypatch: pytest.MonkeyPatch, stop: signal.Signals
) -> None:
    if signal.getsignal(stop) == signal.SIG_IGN:
        pytest.skip("nohup runs these tests, and so the proxy goes on, too")
    with socket.create_server(("127.0.0.1", 0)) as silent:
        with running_proxy(tmp_path, program) as proxy:
            _use(monkeypatch, proxy)
            client = socket.create_connection(("127.0.0.1", proxy.port))
            address = f"http://127.0.0.1:{silent.getsockname()[1]}/open"
            client.sendall(f"POST {address} HTTP/1.1\r\nContent-Length: 9\r\n\r\nhalf".encode())
            target, _ = silent.accept()
            assert target.recv(100).startswith(b"POST /open ")
            proxy.process.send_signal(stop)
            assert proxy.process.wait(20) == 0
        with client, target:
            assert owlpellet.list_requests("path=/open -status:*").total == 1
    note = "the proxy stopped before the exchange ended; the request is not complete"
    assert owlpellet.view_request(1).note == note
    with pytest.raises(owlpellet.ProxyError, match="not complete"):
        owlpellet.repeat_request(1)


def test_ids_begin_where_they_are_told_to_and_never_go_back(
    tmp_path: Path, program: Path, shop: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Two histories of one test must not have the same ids."""
    for number, (options, new) in enumerate(
        [
            (["-first-id", "1000000"], "1000000"),
            (["-first-id", "1000000"], "1000001"),
            (["-first-id", "5"], "1000002"),
            ([], "1000003"),
            (["-first-id", "2000000"], "2000000"),
        ],
        start=1,
    ):
        with running_proxy(tmp_path, program, "", *options) as proxy:
            _use(monkeypatch, proxy)
            _browse(proxy, shop, f"/run/{number}")
            _recorded(number)
            assert owlpellet.list_requests().rows[0].request.id == new
    assert owlpellet.list_requests("path:/run/ id>=1000000").total == 5
    with pytest.raises(owlpellet.ProxyError, match="not found"):
        owlpellet.view_request(1)


def test_a_second_start_does_not_move_the_ids(
    tmp_path: Path, program: Path, shop: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    with running_proxy(tmp_path, program) as proxy:
        _use(monkeypatch, proxy)
        command = [str(program), "-listen", f"127.0.0.1:{proxy.port}", "-first-id", "1000000"]
        command += ["-history", str(proxy.history), "-ca", str(tmp_path / "ca")]
        done = subprocess.run(command, capture_output=True, check=False, timeout=20)  # noqa: S603
        assert done.returncode == 1
        _browse(proxy, shop, "/run/1")
        _recorded(1)
        assert owlpellet.list_requests().rows[0].request.id == "1"


@pytest.mark.parametrize("first", ["0", "-5", "1000000000000000000"])
def test_an_impossible_first_id_is_refused(tmp_path: Path, program: Path, first: str) -> None:
    command = [str(program), "-first-id", first, "-history", str(tmp_path / "history.db")]
    done = subprocess.run(command, capture_output=True, check=False, timeout=20)  # noqa: S603
    assert done.returncode == 2
    assert not list(tmp_path.iterdir())


def test_everything_goes_through_the_upstream_proxy(
    tmp_path: Path, program: Path, shop: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    with (
        running_proxy(tmp_path / "out", program) as out,
        running_proxy(tmp_path / "in", program, f"127.0.0.1:{out.port}") as inner,
    ):
        _use(monkeypatch, inner)
        _browse(inner, shop, "/browsed")
        _recorded(1)
        assert owlpellet.repeat_request(1, {"params": {"again": "1"}}).ok
        _use(monkeypatch, out)
        _recorded(2)
        rows = owlpellet.list_requests(sort_order="asc").rows
    assert [(r.request.path, r.request.query) for r in rows] == [
        ("/browsed", ""),
        ("/browsed", "again=1"),
    ]


@pytest.mark.parametrize(
    ("script", "problem"),
    [("echo no history >&2; exit 1", "The sender failed: no history"), ("sleep 5", "did not end")],
)
def test_a_sender_that_fails_is_no_answer(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, script: str, problem: str
) -> None:
    broken = tmp_path / "sender"
    broken.write_text(f"#!/bin/sh\n{script}\n")
    broken.chmod(0o700)
    monkeypatch.setenv("OWLPELLET_PROXY", str(broken))
    monkeypatch.setattr(api, "_SENDER_SECONDS", 0.5)
    with pytest.raises(owlpellet.ProxyError, match=problem):
        owlpellet.send_request(b"GET /", host="a", port=80, is_tls=False)


def test_a_stopped_send_says_what_happened_and_ends_by_the_signal(
    proxy: Running, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """With another end, a loop of the shell that runs it would go on."""
    with socket.create_server(("127.0.0.1", 0)) as silent:
        command = [proxy.environment["OWLPELLET_PROXY"], "send", "-history", str(proxy.history)]
        command += ["-target", f"127.0.0.1:{silent.getsockname()[1]}"]
        with subprocess.Popen(  # noqa: S603
            command, stdin=subprocess.PIPE, stdout=subprocess.PIPE
        ) as sender:
            assert sender.stdin is not None
            assert sender.stdout is not None
            sender.stdin.write(b"GET /open HTTP/1.1\r\n\r\n")
            sender.stdin.close()
            target, _ = silent.accept()
            assert target.recv(100)
            sender.send_signal(signal.SIGTERM)
            said = sender.stdout.read()
        target.close()
    assert sender.returncode == -signal.SIGTERM

    stopped = tmp_path / "sender"
    stopped.write_text(f"#!/bin/sh\necho '{said.decode().strip()}'\nkill -TERM $$\n")
    stopped.chmod(0o700)
    monkeypatch.setenv("OWLPELLET_PROXY", str(stopped))
    outcome = owlpellet.send_request(b"GET /", host="a", port=80, is_tls=False)
    assert not outcome.ok
    assert (outcome.error or "").startswith("stopped before the answer was complete")
    assert owlpellet.view_request(outcome.request_id or "").request.path == "/open"


def test_nothing_is_sent_to_the_proxy_itself(proxy: Running) -> None:
    raw = b"GET / HTTP/1.1\r\nHost: x\r\n\r\n"
    sent = owlpellet.send_request(raw, host="127.0.0.1", port=proxy.port, is_tls=False)
    assert not sent.ok
    assert sent.error


def test_the_client_in_the_guide_for_agents_works(
    proxy: Running, shop: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The code others copy: look at a request outside, change it there, send it inside."""
    _browse(proxy, shop, "/run/1")
    _recorded(1)
    text = (ROOT / "docs" / "agents.md").read_text(encoding="utf-8")
    (code,) = re.findall(r"```python\n(# sandbox\.py.*?)```", text, re.DOTALL)
    names: dict[str, Any] = {}
    exec(compile(code, "agents.md", "exec"), names)  # noqa: S102
    serve = proxy.start("serve")
    with serve:
        with monkeypatch.context() as patched:
            patched.setattr(subprocess, "Popen", lambda *_, **__: serve)
            sandbox = names["Sandbox"]([])
        sandbox.call("wait")
        seen = sandbox.view_request("1")
        draft = modified(seen.request, seen.request_raw, {"headers": {"X-New": "1"}})
        sent = sandbox.send(draft, agent="scanner-1", repeats="1")
        assert sent["ok"]
        again = sandbox.view_request(sent["request_id"])
        assert again.request_raw == draft.request.encode()
        assert (again.request.agent, again.request.repeats) == ("scanner-1", "1")
        with pytest.raises(owlpellet.ProxyError, match="999 not found"):
            sandbox.view_request("999")
        with pytest.raises(owlpellet.ProxyError, match="Try: status=1"):
            sandbox.call("list_requests", filter_="statuss=1")
        assert serve.stdin is not None
        serve.stdin.close()


def test_a_missing_sender_is_named(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("OWLPELLET_PROXY", "/nowhere/owlpellet")
    with pytest.raises(owlpellet.ProxyError, match="/nowhere/owlpellet cannot be started"):
        owlpellet.send_request(b"GET /", host="a", port=80, is_tls=False)


# --- calls of another program ---


def test_another_program_is_answered(
    proxy: Running, shop: int, serve: subprocess.Popen[bytes]
) -> None:
    assert ask(serve, "wait") == {"id": 7, "result": None}
    raw = b"POST /big HTTP/1.1\r\nHost: x\r\nContent-Length: 400000\r\n\r\n" + b"x" * 400_000
    target = {"host": "127.0.0.1", "port": shop, "is_tls": False}
    sent = ask(serve, "replay", raw=base64.b64encode(raw).decode(), target=target)["result"]
    assert b"x" * 400_000 in base64.b64decode(sent["response_raw"])
    found = ask(serve, "get_exchange", request_id=sent["request_id"])["result"]
    assert base64.b64decode(found["request_raw"]) == raw
    assert ask(serve, "list_requests", filter_="source=replay")["result"]["total"] == 1
    origin = {"agent": "scanner-1", "repeats": sent["request_id"]}
    again = ask(serve, "replay", raw=base64.b64encode(raw).decode(), target=target, **origin)
    (row,) = ask(serve, "list_requests", filter_="agent=scanner-1")["result"]["rows"]
    assert row["request"]["id"] == again["result"]["request_id"]
    assert row["request"]["repeats"] == sent["request_id"]
    assert "Try: status=1" in ask(serve, "list_requests", filter_="statuss=1")["error"]


def test_a_wrong_call_does_not_end_the_service(
    proxy: Running, shop: int, serve: subprocess.Popen[bytes]
) -> None:
    assert "no call __init__" in ask(serve, "__init__", path="/tmp/x")["error"]  # noqa: S108
    assert "no call record" in ask(serve, "record")["error"]
    assert "sort_by is one of" in ask(serve, "list_requests", sort_by="status")["error"]
    assert "TypeError" in ask(serve, "list_requests", wrong=1)["error"]
    assert "AttributeError" in ask(serve, "list_requests", filter_=["a"])["error"]
    assert "KeyError" in ask(serve, "replay")["error"]
    assert ask(serve, "list_requests")["result"]["total"] == 0


def test_every_call_is_answered(proxy: Running, shop: int, serve: subprocess.Popen[bytes]) -> None:
    _browse(proxy, shop, "/a/b?c=1")
    _recorded(1)
    assert ask(serve, "existing_ids", request_ids=["1", "9"])["result"] == ["1"]
    assert ask(serve, "list_raw_requests", filter_="", first=5)["result"][0]["id"] == "1"
    host = ask(serve, "sitemap", scope_id=None, parent_id=None, depth="DIRECT", page=1)
    assert host["result"]["total_count"] == 1
    entry = ask(serve, "sitemap_entry", entry_id=f"GET http://127.0.0.1:{shop}/a/b")["result"]
    assert entry["entry"]["parameters"]["query"] == ["c"]
    made = ask(serve, "create_scope", name="a", allowlist=["*"], denylist=[])["result"]
    number = {"scope_id": made["id"]}
    ask(serve, "update_scope", **number, name="b", allowlist=[], denylist=[])
    assert ask(serve, "get_scope", **number)["result"]["name"] == "b"
    assert len(ask(serve, "list_scopes")["result"]) == 1
    assert ask(serve, "delete_scope", **number) == {"id": 7, "result": None}


def test_a_missing_history_is_named_and_not_made(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setenv("OWLPELLET_HISTORY", str(tmp_path / "typo.db"))
    with pytest.raises(owlpellet.ProxyError, match=r"no history at .*typo\.db"):
        owlpellet.list_requests()
    assert not list(tmp_path.iterdir())
    monkeypatch.setenv("OWLPELLET_HISTORY", str(tmp_path / "missing" / "history.db"))
    assert api.main(["index"]) == 1
    assert "cannot be opened" in capsys.readouterr().err
    (tmp_path / "other.db").write_text("this is no database, but long enough to look like one")
    monkeypatch.setenv("OWLPELLET_HISTORY", str(tmp_path / "other.db"))
    with pytest.raises(owlpellet.ProxyError, match="cannot be opened"):
        owlpellet.list_requests()


def test_a_search_that_hangs_is_ended(
    proxy: Running, shop: int, serve: subprocess.Popen[bytes]
) -> None:
    """Python cannot interrupt a regular expression, so the process has to end."""
    _browse(proxy, shop, f"/{'a' * 60}")
    _recorded(1)
    assert ask(serve, "list_requests", seconds=1, filter_='path~"(a+)+$b"') is None
    assert serve.wait(10) != 0


def test_a_proxy_that_is_down_is_named(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("OWLPELLET_ADDRESS", f"127.0.0.1:{free_port()}")
    monkeypatch.setattr(api, "_START_SECONDS", 0.2)
    with pytest.raises(owlpellet.ProxyError, match="did not start"):
        api._wait_for_proxy()


def test_a_connection_that_meets_itself_is_no_proxy(monkeypatch: pytest.MonkeyPatch) -> None:
    """Linux can give a connection the port of the proxy as its own, and connects it to itself."""
    # Both ends of a pair have the same name, too, and that on every system.
    monkeypatch.setattr(socket, "create_connection", lambda *_, **__: socket.socketpair()[0])
    monkeypatch.setattr(api, "_START_SECONDS", 0.2)
    with pytest.raises(owlpellet.ProxyError, match="did not start"):
        api._wait_for_proxy()


def test_the_index_is_kept_current_and_repaired(proxy: Running, shop: int) -> None:
    file = proxy.history.with_name("history-index.db")

    def indexed(count: int) -> bool:
        with contextlib.suppress(sqlite3.Error), closing(sqlite3.connect(file)) as raw:
            return bool(raw.execute("SELECT indexed FROM state").fetchone() == (count,))
        return False

    _browse(proxy, shop, "/one")
    file.write_bytes(b"no database" * 1000)
    with proxy.start("index") as process:
        try:
            _until(lambda: indexed(1))
            _browse(proxy, shop, "/two")
            _until(lambda: indexed(2))
        finally:
            process.kill()
    assert owlpellet.list_requests("/two").total == 1


def test_only_the_standard_library_is_needed() -> None:
    # -I -S: no installed package is importable.
    code = f"import sys; sys.path.insert(0, {str(ROOT / 'python')!r}); import owlpellet"
    done = subprocess.run(  # noqa: S603
        [sys.executable, "-I", "-S", "-c", code], capture_output=True, text=True, check=False
    )
    assert done.returncode == 0, done.stderr


def test_wrong_arguments_show_the_usage() -> None:
    done = subprocess.run(
        [sys.executable, "-m", "owlpellet"], capture_output=True, text=True, check=False
    )
    assert (done.returncode, done.stderr) == (
        2,
        "usage: python -m owlpellet serve | index | help\n",
    )
