"""``python -m owlpellet serve`` and ``index``, see ``api``, and ``help``, see ``describe``."""

from __future__ import annotations

import sys

from owlpellet.api import main
from owlpellet.describe import everything


if __name__ == "__main__":
    if sys.argv[1:] in (["help"], ["--help"]):
        sys.stdout.write(f"{everything()}\n")
    else:
        sys.exit(main(sys.argv[1:]))
