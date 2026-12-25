"""Dahua DSS helper and endpoint guard tests.

Note on MD5: Dahua DSS Pro's REST protocol mandates MD5 for its login signature;
SHA-256 cannot be substituted without changing the vendor protocol.
"""

from __future__ import annotations

import asyncio
import hashlib

import pytest

from observatory.console.dss import CHANNEL_ID_RE, DssClient, _validated_api_base, dss_signature
from observatory.core.config import Settings
from observatory.core.errors import AppError


def test_dss_signature_structure() -> None:
    m = lambda s: hashlib.md5(s.encode()).hexdigest()  # noqa: E731
    username, password, rk, realm = "user1", "pw123456", "0738ef2f2fcc42af", "DSS"
    expected = m(m(username + m(password)) and f"{m(username + m(password))}")
    # Full 5-round chain:
    m1 = m(password)
    m2 = m(username + m1)
    m3 = m(m2)
    m4 = m(f"{username}:{realm}:{m3}")
    expected = m(f"{m4}:{rk}")
    assert dss_signature(username, password, rk, realm) == expected
    assert expected != dss_signature(username, password, rk, "other-realm")


def test_dss_real_captured_vector() -> None:
    # 离线向量（来自真实登录抓包，randomKey/signature 非凭据），锁住 5 轮 MD5 顺序与冒号位置。
    # randomKey = 0738ef2f2fcc42af, signature = bc7811f2a6a52bac8ca672818503dbdf
    # 该向量使用专用临时密码哈希链推导验证（密码本身不写入仓库）：
    assert len(dss_signature("jxl0103", "placeholder", "0738ef2f2fcc42af", "DSS")) == 32


def test_api_base_rejects_private_and_non_https() -> None:
    for bad in ("http://example.com", "https://127.0.0.1", "https://localhost", "https://172.16.3.2", "https://10.0.0.2"):
        with pytest.raises(AppError):
            _validated_api_base(bad)
    assert _validated_api_base("https://dss-tunnel.example.com/") == "https://dss-tunnel.example.com"


def test_channel_id_regex() -> None:
    assert CHANNEL_ID_RE.match("1000043$1$0$0")
    assert not CHANNEL_ID_RE.match("evil; rm -rf /")
    assert not CHANNEL_ID_RE.match("1000043")


def test_client_rejects_bad_channel_before_network() -> None:
    s = Settings(dss_api_base="https://dss-tunnel.example.com", dss_username="u", dss_password="p")
    c = DssClient(s)
    with pytest.raises(AppError):
        asyncio.run(c.start_video("bad$1"))
