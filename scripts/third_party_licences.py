"""Write THIRD_PARTY_LICENSES.txt: the licences of the code that is built into owlpellet.

They ask to pass the text on with every copy of the program. Run this after a change to
go.mod; CI compares the result.
"""

from __future__ import annotations

import json
import os
import re
import subprocess
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
_TEXTS = re.compile(r"(un)?licen[cs]e|copying|copyright|notice|patents|.*-licen[cs]e", re.I)
_SYSTEMS = (("linux", "amd64"), ("linux", "arm64"), ("darwin", "amd64"), ("darwin", "arm64"))


def _go(*arguments: str, **environment: str) -> str:
    done = subprocess.run(  # noqa: S603
        ["go", *arguments],  # noqa: S607
        cwd=ROOT,
        env={**os.environ, "CGO_ENABLED": "0", **environment},
        capture_output=True,
        text=True,
        check=True,
    )
    return done.stdout


def _built_in() -> dict[str, tuple[Path, set[Path]]]:
    """Each module in the program: its folder, and those of its packages that are used."""
    found: dict[str, tuple[Path, set[Path]]] = {}
    for system, processor in _SYSTEMS:
        listed = _go(
            "list", "-deps", "-json=Dir,Module", "./cmd/owlpellet", GOOS=system, GOARCH=processor
        )
        decoder, at = json.JSONDecoder(), 0
        while at < len(listed.rstrip()):
            package, end = decoder.raw_decode(listed, at)
            at = end + 1
            module = package.get("Module")
            if module and not module.get("Main"):
                _, folders = found.setdefault(module["Path"], (Path(module["Dir"]), set()))
                folders.add(Path(package["Dir"]))
    return found


def _texts(module: Path, packages: set[Path]) -> str:
    """The texts of the module, and of code in it that comes from somebody else."""
    folders = {module}
    for package in packages:
        folders |= {package, *(up for up in package.parents if module in up.parents)}
    files = [
        path
        for folder in sorted(folders)
        for path in sorted(folder.iterdir())
        if path.is_file() and path.suffix in {"", ".txt", ".md"} and _TEXTS.match(path.stem)
    ]
    if not any(path.parent == module for path in files):
        raise SystemExit(f"no licence text in {module}")
    return "\n\n".join(map(_text, files))


def _text(path: Path) -> str:
    lines = path.read_text(encoding="utf-8", errors="replace").strip().splitlines()
    return "\n".join(map(str.rstrip, lines))


def main() -> None:
    names: dict[str, list[str]] = {}
    go = Path(_go("env", "GOROOT").strip()) / "LICENSE"
    names[_text(go)] = ["Go, its runtime and standard library"]
    for name, (module, packages) in sorted(_built_in().items()):
        names.setdefault(_texts(module, packages), []).append(name)
    parts = [
        (
            "Licences of the code that is built into owlpellet.\n"
            "Written by scripts/third_party_licences.py. For owlpellet itself see LICENSE.\n"
        )
    ]
    for text, users in names.items():
        listed = "\n".join(f"* {name}" for name in users)
        parts.append(f"{'=' * 80}\n{listed}\n{'-' * 80}\n{text}\n")
    (ROOT / "THIRD_PARTY_LICENSES.txt").write_text("\n".join(parts), encoding="utf-8")


if __name__ == "__main__":
    main()
