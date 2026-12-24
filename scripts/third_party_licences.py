"""Write THIRD_PARTY_LICENSES.txt: the licences of the Go modules built into owlpellet.

They ask to pass the text on with every copy of the program. Run this after a change to
go.mod; CI compares the result.
"""

from __future__ import annotations

import json
import re
import subprocess
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
_TEXTS = re.compile(r"(un)?licen[cs]e|copying|copyright|notice|patents|.*-licen[cs]e", re.I)
_REQUIRED = re.compile(r"^\s+([\w.-]+\.[a-z]+/\S+) (v\S+)", re.M)


def _texts(name: str, version: str) -> str:
    done = subprocess.run(  # noqa: S603
        ["go", "mod", "download", "-json", f"{name}@{version}"],  # noqa: S607
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=True,
    )
    folder = Path(json.loads(done.stdout)["Dir"])
    files = sorted(p for p in folder.iterdir() if p.is_file() and _TEXTS.match(p.stem))
    if not files:
        raise SystemExit(f"no licence text in {folder}")
    texts = [path.read_text(encoding="utf-8", errors="replace") for path in files]
    return "\n\n".join("\n".join(map(str.rstrip, text.strip().splitlines())) for text in texts)


def main() -> None:
    names: dict[str, list[str]] = {}
    for name, version in sorted(_REQUIRED.findall((ROOT / "go.mod").read_text(encoding="utf-8"))):
        names.setdefault(_texts(name, version), []).append(name)
    parts = [
        (
            "Licences of the Go modules that are built into owlpellet.\n"
            "Written by scripts/third_party_licences.py. For owlpellet itself see LICENSE.\n"
        )
    ]
    for text, users in names.items():
        listed = "\n".join(f"* {name}" for name in users)
        parts.append(f"{'=' * 80}\n{listed}\n{'-' * 80}\n{text}\n")
    (ROOT / "THIRD_PARTY_LICENSES.txt").write_text("\n".join(parts), encoding="utf-8")


if __name__ == "__main__":
    main()
