"""The recorded traffic for tests: a real history, without a proxy."""

from __future__ import annotations

import time
from typing import TYPE_CHECKING, Any

from owlpellet.history_store import Answer, HistoryStore, Recording


if TYPE_CHECKING:
    from pathlib import Path


class Traffic:
    """Writes exchanges to a history file."""

    def __init__(self, folder: Path) -> None:
        self.path = folder / "history.db"

    def add(
        self,
        raw: str | bytes = "GET / HTTP/1.1\r\nHost: shop.test\r\n\r\n",
        response: str | bytes | None = "HTTP/1.1 200 OK\r\n\r\nhello",
        *,
        host: str = "shop.test",
        port: int = 443,
        is_tls: bool = True,
        **more: Any,
    ) -> str:
        """Record an exchange and return its id."""
        raw = raw.encode() if isinstance(raw, str) else raw
        response = response.encode() if isinstance(response, str) else response
        method, _, rest = raw.split(b"\r\n")[0].decode("utf-8", "replace").partition(" ")
        path, _, query = rest.rpartition(" ")[0].partition("?")
        now = time.time()
        answer = Answer(int(response.split()[1]), response, now, 12) if response else None
        entry = Recording(
            **{
                "created_at": now,
                "source": "proxy",
                "host": host,
                "port": port,
                "is_tls": is_tls,
                "method": method,
                "path": path,
                "query": query,
                "raw": raw,
                "answer": answer,
                **more,
            }
        )
        with HistoryStore(self.path) as store:
            return store.record(entry)
