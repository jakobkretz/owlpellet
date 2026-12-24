"""What this version can do, as text for the tools of an AI agent.

The texts are made from the code, so a program that puts them into its descriptions knows
what is new as soon as it uses a new version. They are the same on every call.
``python -m owlpellet help`` prints all of them.
"""

from __future__ import annotations

import inspect
import textwrap

import owlpellet
from owlpellet.history_filter import OPERATORS, describe_fields
from owlpellet.message import MODIFICATIONS


_TERMS = (
    "A search is a list of terms: field, operator and value, with no space inside a term. "
    "Terms next to each other must all match. OR, parentheses, and - or NOT in front of a "
    "term work as well. A value with spaces, parentheses or quotes goes into double quotes."
)


def search_language() -> str:
    """How ``search`` of ``list_requests`` is written, with every field and operator."""
    fields = [
        f"- {name} ({field['type']}; {' '.join(field['operators'])}): {field['description']}"
        for name, field in describe_fields().items()
    ]
    operators = [f"- {operator} {meaning}" for operator, meaning in OPERATORS.items()]
    return "\n".join(
        [
            _TERMS,
            "",
            "Examples:",
            "- host=shop.test status>=400 -ext=js",
            '- (path:admin OR request:"api key") -status=404',
            "",
            "Fields, with their type and operators:",
            *fields,
            "",
            "Operators:",
            *operators,
            "- field:* finds the entries that have the field at all.",
            "- -status:* finds the requests that got no answer.",
            "- A term without a field searches whole requests and responses.",
        ]
    )


def modifications() -> str:
    """What ``modifications`` of ``repeat_request`` can hold."""
    return "\n".join(f"- {name}: {meaning}" for name, meaning in MODIFICATIONS.items())


def functions() -> str:
    """Every function for scripts, with its arguments and what it returns."""
    return "\n\n".join(
        f"{name}{_arguments(function)}\n{textwrap.indent(inspect.getdoc(function) or '', '    ')}"
        for name in owlpellet.__all__
        if inspect.isfunction(function := getattr(owlpellet, name))
    )


def everything() -> str:
    return "\n\n".join(
        [
            "FUNCTIONS of the module owlpellet. A refused call raises ProxyError and says why.",
            functions(),
            "MODIFICATIONS of repeat_request",
            modifications(),
            "SEARCH LANGUAGE of list_requests",
            search_language(),
        ]
    )


def _arguments(function: object) -> str:
    assert callable(function)
    signature = inspect.signature(function)
    bare = [one.replace(annotation=one.empty) for one in signature.parameters.values()]
    return str(signature.replace(parameters=bare, return_annotation=signature.empty))


__all__ = ["everything", "functions", "modifications", "search_language"]
