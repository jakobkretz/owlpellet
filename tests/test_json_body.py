"""Only the named values of a JSON body change, and the result is still what was meant."""

from __future__ import annotations

import copy
import json
import random
import time
from typing import Any

import pytest

from owlpellet.backend import ProxyError
from owlpellet.json_body import with_values, without_values


_TEXT = (
    '{ "id" : 1.0,\n "user":{"id":7,"tags":["a", "b"]}, '
    '"big":12345678901234567890.10, "u":"\\u00e4ä" }\n'
)


@pytest.mark.parametrize(
    ("path", "value", "old", "new"),
    [
        ("id", 2, "1.0", "2"),
        ("user.id", "7' OR 1=1", '"id":7', '"id":"7\' OR 1=1"'),
        ("user.id", None, '"id":7', '"id":null'),
        ("user.tags.1", {"x": 1}, '"b"', '{"x": 1}'),
        ("user.tags.2", "c", '"b"', '"b", "c"'),
        ("user", [], '{"id":7,"tags":["a", "b"]}', "[]"),
        ("user.admin", True, '"b"]}', '"b"], "admin": true}'),
        ("a.b", 1, 'ä" }', 'ä", "a": {"b": 1} }'),
        ("/user/id", 8, '"id":7', '"id":8'),
    ],
)
def test_only_the_value_changes(path: str, value: Any, old: str, new: str) -> None:
    assert _TEXT.count(old) == 1
    assert with_values(_TEXT, {path: value}) == _TEXT.replace(old, new)


@pytest.mark.parametrize(
    ("text", "path", "left"),
    [
        ('{"a":1, "b":2,"c":3}', "a", '{"b":2,"c":3}'),
        ('{"a":1, "b":2,"c":3}', "b", '{"a":1, "c":3}'),
        ('{"a":1, "b":2,"c":3 }', "c", '{"a":1, "b":2 }'),
        ('{ "a":1 }', "a", "{  }"),
        ("[1,2,3]", "0", "[2,3]"),
        ("[1,2,3]", "2", "[1,2]"),
        ('{"a":1,"b":2,"a":3}', "a", '{"b":2}'),
        ('{"b":2,"a":1,"a":3}', "a", '{"b":2}'),
        ('{"a":1,"a":3}', "a", "{}"),
        ('{"a":[1,2],"a":[3,4]}', "a.0", '{"a":[2],"a":[4]}'),
        ('{"a":{"b":1}}', "a.x.y", '{"a":{"b":1}}'),
        ('{"a":1}', "a.b", '{"a":1}'),
    ],
)
def test_removed_with_its_comma(text: str, path: str, left: str) -> None:
    assert without_values(text, [path]) == left


@pytest.mark.parametrize("before", ["\ufeff", " \r\n", "\ufeff "])
def test_what_is_before_the_value_stays(before: str) -> None:
    """A file can begin with a mark, and curl sends it along."""
    text = before + '{"a": 1, "b": 2}\n'
    assert with_values(text, {"a": 3}) == before + '{"a": 3, "b": 2}\n'
    assert without_values(text, ["a"]) == before + '{"b": 2}\n'


def test_odd_keys() -> None:
    assert with_values('{"a.b":{"c/d":1}}', {"/a.b/c~1d": 2}) == '{"a.b":{"c/d":2}}'
    assert with_values('{"\\u0069d":1}', {"id": 2}) == '{"\\u0069d":2}'
    assert with_values('{"id":1,"id":2}', {"id": 3}) == '{"id":3,"id":3}'
    assert with_values('{"0":1}', {"0": 2}) == '{"0":2}'


@pytest.mark.parametrize(
    ("text", "path", "said"),
    [
        ("a=1", "a", "not JSON"),
        ("", "a", "not JSON"),
        ('{"a":1} x', "a", "not JSON"),
        ('{"a":1}\n{"a":2}', "a", "not JSON"),
        ("[" * 200_000, "0", "not JSON"),
        ("[1]", "3", "has 1 entries"),
        ("[1]", "x", "has 1 entries"),
        ('{"a":1}', "a.b", "a is no object"),
        ("1", "a", "The body is no object"),
        ('{"a":1}', "b.0", "Give the whole value"),
        ('{"a":1}', "", "no path"),
    ],
)
def test_what_cannot_be_set_is_an_error(text: str, path: str, said: str) -> None:
    with pytest.raises(ProxyError, match=said):
        with_values(text, {path: 1})


def test_a_value_that_is_no_json_is_an_error() -> None:
    with pytest.raises(ProxyError, match="cannot be written"):
        with_values('{"a":1}', {"a": b"x"})


def test_very_long_numbers_and_large_bodies() -> None:
    long = "9" * 10_000
    assert with_values(f'{{"n":{long},"a":1}}', {"a": 2}) == f'{{"n":{long},"a":2}}'
    large = json.dumps({"rows": [{"id": n, "name": "x" * 20} for n in range(50_000)], "a": 1})
    started = time.monotonic()
    assert with_values(large, {"rows.40000.id": -1, "a": 2}).endswith('"a": 2}')
    assert time.monotonic() - started < 10


def _some(chance: random.Random, depth: int = 0) -> Any:
    kind = chance.randrange(6 if depth < 4 else 4)
    if kind == 4:
        return [_some(chance, depth + 1) for _ in range(chance.randrange(4))]
    if kind == 5:
        return {chance.choice('ab"\\é,}'): _some(chance, depth + 1) for _ in range(4)}
    return chance.choice([None, True, -1.5e3, 0, "", 'x"]},{[:', "\\", "é\n"])


def _paths(value: Any, above: tuple[Any, ...] = ()) -> list[tuple[Any, ...]]:
    inner = value.items() if isinstance(value, dict) else enumerate(value)
    found = []
    for key, one in inner:
        found.append((*above, key))
        if isinstance(one, dict | list):
            found += _paths(one, (*above, key))
    return found


def test_the_same_as_changing_the_value_itself() -> None:
    chance = random.Random(7)  # noqa: S311
    changed = 0
    for _ in range(3000):
        value = _some(chance)
        if not isinstance(value, dict | list) or not (paths := _paths(value)):
            continue
        path = chance.choice(paths)
        text = json.dumps(
            value, indent=chance.choice([None, 1]), ensure_ascii=chance.random() < 0.5
        )
        pointer = "/" + "/".join(str(step) for step in path)
        new, less = copy.deepcopy(value), copy.deepcopy(value)
        for whole in (new, less):
            inner = whole
            for step in path[:-1]:
                inner = inner[step]
            if whole is new:
                inner[path[-1]] = {"n": 1}
            else:
                del inner[path[-1]]
        assert json.loads(with_values(text, {pointer: {"n": 1}})) == new
        assert json.loads(without_values(text, [pointer])) == less
        changed += 1
    assert changed > 500
