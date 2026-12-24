from __future__ import annotations

from typing import TYPE_CHECKING

import pytest

from tests.running import build_proxy


if TYPE_CHECKING:
    from pathlib import Path


@pytest.fixture(scope="session")
def program(tmp_path_factory: pytest.TempPathFactory) -> Path:
    """The real proxy, built once."""
    return build_proxy(tmp_path_factory.mktemp("proxy"))
