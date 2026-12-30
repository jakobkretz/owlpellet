"""Single values changed in a JSON text, with every other byte left as it was.

Reading the text and writing it again would change spaces, the order of double keys, large
numbers and escapes. So a value is looked up by its place in the text and only replaced there.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any

from owlpellet.backend import ProxyError


if TYPE_CHECKING:
    from collections.abc import Iterable


# Numbers stay text: a very long one would be an error otherwise.
_DECODER = json.JSONDecoder(parse_int=str, parse_float=str, strict=False)
_SPACE = re.compile(r"[ \t\n\r]*")


@dataclass(frozen=True)
class _Entry:
    """A value in an object or a list."""

    key: str  # its number, in a list
    start: int  # of the key, or of the value in a list
    value: int
    end: int


@dataclass(frozen=True)
class _Edit:
    start: int
    end: int
    text: str


def with_values(text: str, changes: dict[str, Any]) -> str:
    """Set each path, such as ``user.id``. An object gets what it does not have yet."""
    for path, value in changes.items():
        steps = _steps(path)
        try:
            new = json.dumps(value)
        except (TypeError, ValueError) as exc:
            raise ProxyError(f"The value for {path} cannot be written as JSON: {exc}") from exc
        text = _applied(text, _set(text, _start(text), steps, 0, new))
    return text


def without_values(text: str, paths: Iterable[str]) -> str:
    """Remove each path. One that is not there changes nothing."""
    for path in paths:
        steps = _steps(path)
        text = _applied(text, _removals(text, _start(text), steps))
    return text


def _steps(path: str) -> list[str]:
    if not isinstance(path, str) or path in {"", "/"}:
        raise ProxyError(f"{path!r} is no path in a JSON body. Write it as user.id or items.0.id")
    if path.startswith("/"):  # a JSON pointer, for keys with a dot
        return [step.replace("~1", "/").replace("~0", "~") for step in path[1:].split("/")]
    return path.split(".")


def is_json(text: str) -> bool:
    try:
        return _skipped(text, _end(text, _first(text))) == len(text)
    except (ValueError, RecursionError):
        return False


def _start(text: str) -> int:
    """Where the value begins, after a look at whether all of the text is JSON."""
    if not is_json(text):
        raise ProxyError("The body of this request is not JSON. Give a whole new body instead")
    return _first(text)


def _first(text: str) -> int:
    return _skipped(text, int(text.startswith("\ufeff")))  # a file can begin with this mark


def _skipped(text: str, at: int) -> int:
    found = _SPACE.match(text, at)
    return found.end() if found else at


def _end(text: str, start: int) -> int:
    return _DECODER.raw_decode(text, start)[1]


def _entries(text: str, start: int) -> list[_Entry]:
    """What is in the object or list at ``start``. The text is known to be JSON."""
    is_object = text[start] == "{"
    found: list[_Entry] = []
    at = _skipped(text, start + 1)
    while text[at] not in "}]":
        begin, key = at, str(len(found))
        if is_object:
            key, at = _DECODER.raw_decode(text, at)
            at = _skipped(text, _skipped(text, at) + 1)  # over the colon
        end = _end(text, at)
        found.append(_Entry(key, begin, at, end))
        at = _skipped(text, end)
        if text[at] == ",":
            at = _skipped(text, at + 1)
    return found


def _set(text: str, start: int, steps: list[str], depth: int, new: str) -> list[_Edit]:
    if depth == len(steps):
        return [_Edit(start, _end(text, start), new)]
    path = ".".join(steps)
    if text[start] not in "{[":
        above = ".".join(steps[:depth]) or "The body"
        raise ProxyError(f"{path} cannot be set: {above} is no object or list")
    entries = _entries(text, start)
    key = steps[depth]
    if same := [entry for entry in entries if entry.key == key]:
        return [e for entry in same for e in _set(text, entry.value, steps, depth + 1, new)]
    missing = steps[depth + 1 :]
    if text[start] == "[" and key != str(len(entries)):
        raise ProxyError(
            f"{path} cannot be set: the list has {len(entries)} entries, counted from 0. "
            f"{len(entries)} adds one"
        )
    if any(step.isdigit() for step in missing):
        raise ProxyError(f"{path} cannot be set: {key} is not there. Give the whole value for it")
    for step in reversed(missing):
        new = f"{{{json.dumps(step)}: {new}}}"
    if text[start] == "{":
        new = f"{json.dumps(key)}: {new}"
    at = entries[-1].end if entries else start + 1
    return [_Edit(at, at, f", {new}" if entries else new)]


def _removals(text: str, start: int, steps: list[str]) -> list[_Edit]:
    if text[start] not in "{[":
        return []
    entries = _entries(text, start)
    gone = [number for number, entry in enumerate(entries) if entry.key == steps[0]]
    if len(steps) > 1:
        return [e for number in gone for e in _removals(text, entries[number].value, steps[1:])]
    kept = [number for number in range(len(entries)) if number not in gone]
    last = kept[-1] if kept else -1
    # Each one goes with the comma behind it, those at the end with the comma before them.
    edits = [_Edit(entries[n].start, entries[n + 1].start, "") for n in gone if n < last]
    if gone and gone[-1] > last:
        begin = entries[last].end if kept else entries[0].start
        edits.append(_Edit(begin, entries[-1].end, ""))
    return edits


def _applied(text: str, edits: list[_Edit]) -> str:
    for edit in reversed(edits):
        text = text[: edit.start] + edit.text + text[edit.end :]
    return text
