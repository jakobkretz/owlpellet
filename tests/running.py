"""The real proxy, running for a test."""

from __future__ import annotations

import json
import os
import shutil
import socket
import subprocess
import sys
import time
from contextlib import contextmanager
from pathlib import Path
from typing import TYPE_CHECKING, Any

import pytest


if TYPE_CHECKING:
    from collections.abc import Iterator


ROOT = Path(__file__).resolve().parent.parent


def build_proxy(folder: Path) -> Path:
    if sys.platform == "win32":
        pytest.skip("the proxy runs on Linux and macOS")
    go = shutil.which("go")
    if go is None:
        if os.environ.get("CI"):
            pytest.fail("Go is missing, so nothing here tests the proxy")
        pytest.skip("needs Go")
    program = folder / "owlpellet"
    subprocess.run(  # noqa: S603
        [go, "build", "-o", str(program), "./cmd/owlpellet"],
        cwd=ROOT,
        env={**os.environ, "CGO_ENABLED": "0"},
        check=True,
    )
    return program


class Running:
    """A proxy with its history. ``environment`` lets owlpellet's Python side find both."""

    process: subprocess.Popen[bytes]

    def __init__(self, folder: Path, program: Path, port: int, upstream: str) -> None:
        self.port, self.history = port, folder / "history.db"
        self.environment = {
            "OWLPELLET_HISTORY": str(self.history),
            "OWLPELLET_PROXY": str(program),
            "OWLPELLET_ADDRESS": f"127.0.0.1:{port}",
            "OWLPELLET_UPSTREAM": upstream,
        }

    def start(self, *arguments: str) -> subprocess.Popen[bytes]:
        """``python -m owlpellet`` with these arguments."""
        return subprocess.Popen(  # noqa: S603
            [sys.executable, "-m", "owlpellet", *arguments],
            env={**os.environ, **self.environment},
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
        )


def ask(process: subprocess.Popen[bytes], method: str, *, seconds: int = 20, **more: Any) -> Any:
    """One call to ``python -m owlpellet serve``; None when the process ended over it."""
    assert process.stdin is not None
    assert process.stdout is not None
    call = {"id": 7, "method": method, "arguments": more, "seconds": seconds}
    process.stdin.write(json.dumps(call).encode() + b"\n")
    process.stdin.flush()
    assert process.stdout.readline() == b"\n"  # the call has begun
    answer = process.stdout.readline()
    return json.loads(answer) if answer else None


def free_port() -> int:
    with socket.create_server(("127.0.0.1", 0)) as listener:
        return int(listener.getsockname()[1])


@contextmanager
def running_proxy(
    folder: Path, program: Path, upstream: str = "", *options: str
) -> Iterator[Running]:
    folder.mkdir(exist_ok=True)
    proxy = Running(folder, program, free_port(), upstream)
    with (folder / "proxy.log").open("wb") as log:
        proxy.process = process = subprocess.Popen(  # noqa: S603
            [
                *(str(program), "-listen", f"127.0.0.1:{proxy.port}"),
                *("-history", str(proxy.history), "-ca", str(folder / "ca")),
                *(("-upstream", upstream) if upstream else ()),
                *options,
            ],
            stdout=log,
            stderr=log,
        )
    try:
        deadline = time.monotonic() + 20
        while True:
            try:
                socket.create_connection(("127.0.0.1", proxy.port), timeout=1).close()
                break
            except OSError:
                assert process.poll() is None, (folder / "proxy.log").read_text()
                assert time.monotonic() < deadline
                time.sleep(0.05)
        yield proxy
    finally:
        process.terminate()
        process.wait(timeout=20)
