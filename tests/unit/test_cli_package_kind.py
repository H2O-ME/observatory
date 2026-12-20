"""CLI ``package-add`` 的包类型识别：Go 并存包不得被登记成 Python 受控端包。"""

from __future__ import annotations

import pytest

from observatory.cli import _package_kind

pytestmark = pytest.mark.unit


def test_package_kind_detection() -> None:
    assert _package_kind("observatory-goagent-0.3.29.zip") == "goagent"
    assert _package_kind("observatory-agent-go-0.3.29.zip") == "goagent"
    assert _package_kind("observatory-agent-0.3.29.zip") == "agent"
    assert _package_kind("/tmp/observatory-agent-0.3.29.zip") == "agent"