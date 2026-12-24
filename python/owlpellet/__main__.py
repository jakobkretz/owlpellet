"""``python -m owlpellet serve`` and ``index``, see ``api``."""

from __future__ import annotations

import sys

from owlpellet.api import main


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
