"""An agent knows only what these texts say, so nothing may be missing in them."""

from __future__ import annotations

import inspect
import re
import subprocess
import sys
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import pytest

import owlpellet
from owlpellet import describe
from owlpellet.backend import RequestInfo
from owlpellet.history_filter import OPERATORS, compile_filter, describe_fields
from owlpellet.message import MODIFICATIONS, modified


_DOCS = Path(__file__).parents[1] / "docs"
_INFO = RequestInfo(
    "1", "shop.test", 443, "POST", "/a", "id=1", is_tls=True, created_at=datetime.now(UTC)
)
_RAW = b'POST /a?id=1 HTTP/1.1\r\nHost: shop.test\r\nA: 1\r\nCookie: a=1\r\n\r\n{"b":1}'
_FORM = b"POST /a HTTP/1.1\r\nContent-Type: application/x-www-form-urlencoded\r\n\r\nb=1"
# One change for each modification. A new one needs an entry here and a text in the code.
_CHANGES: dict[str, Any] = {
    "method": "PUT",
    "url": "https://shop.test/b",
    "params": {"id": None},
    "headers": {"A": None},
    "body": "y",
    "form": {"b": 2},
    "json": {"b": 2},
    "json_remove": ["b"],
    "cookies": {"a": None},
}


def test_every_modification_is_described_and_does_something() -> None:
    assert list(_CHANGES) == list(MODIFICATIONS)
    for name, change in _CHANGES.items():
        assert f"- {name}: {MODIFICATIONS[name]}" in describe.modifications()
        assert len(MODIFICATIONS[name]) > 10
        raw = _FORM if name == "form" else _RAW
        assert modified(_INFO, raw, {name: change}).request.encode() != raw


def test_every_field_and_operator_of_the_search_is_described() -> None:
    text = describe.search_language()
    for name, field in describe_fields().items():
        assert f"- {name} (" in text
        assert str(field["description"]) in text
    used = {operator for field in describe_fields().values() for operator in field["operators"]}
    assert used == set(OPERATORS)
    for operator, meaning in OPERATORS.items():
        assert f"\n- {operator} {meaning}" in text


def test_the_examples_of_the_search_work() -> None:
    examples = describe.search_language().partition("Examples:\n")[2].partition("\n\n")[0]
    assert examples.count("\n") == 1
    for line in examples.splitlines():
        compile_filter(line.removeprefix("- "))


@pytest.mark.parametrize(
    "name", [name for name in owlpellet.__all__ if inspect.isfunction(getattr(owlpellet, name))]
)
def test_every_function_is_described_with_its_arguments(name: str) -> None:
    function = getattr(owlpellet, name)
    said = re.search(rf"^{name}\((.*)\)\n    \S", describe.functions(), re.MULTILINE)
    assert said is not None
    assert all(argument in said[1] for argument in inspect.signature(function).parameters)
    assert "'str" not in said[1]
    assert f"`{name}(" in (_DOCS / "guide.md").read_text(encoding="utf-8")


def test_the_help_needs_no_history(tmp_path: Path) -> None:
    done = subprocess.run(
        [sys.executable, "-m", "owlpellet", "help"],
        capture_output=True,
        check=True,
        text=True,
        encoding="utf-8",
        env={"HOME": str(tmp_path), "PYTHONIOENCODING": "utf-8"},
    )
    assert done.stdout == f"{describe.everything()}\n"
    assert list(tmp_path.iterdir()) == []


def test_the_check_in_the_guide_for_agents_works() -> None:
    """The code others copy: what a check is told has to be what is sent."""
    text = (_DOCS / "agents.md").read_text(encoding="utf-8")
    (code,) = re.findall(r"```python\n(# test_modifications\.py.*?)```", text, re.DOTALL)
    names: dict[str, Any] = {}
    exec(compile(code, "agents.md", "exec"), names)  # noqa: S102
    for name, change in names["SAMPLES"].items():
        names["test_the_check_sees_what_is_sent"](name, change)
    names["test_every_modification_was_decided_on"]()
