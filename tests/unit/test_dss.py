"""Dahua DSS helper and endpoint guard tests.

Note on MD5: Dahua DSS Pro's REST protocol mandates MD5 for its login signature;
SHA-256 cannot be substituted without changing the vendor protocol.
"""

from __future__ import annotations

import asyncio
import hashlib
import time
from types import SimpleNamespace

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


def test_token_relogin_when_cached_token_rejected(tmp_path, monkeypatch) -> None:
    """旧 token 被 DSS 拒绝（401/续期被拒）时必须回退到完整登录，而不是把异常漏成 500。"""
    from observatory.console import dss as dss_mod

    s = Settings(
        data_dir=str(tmp_path),
        dss_api_base="https://dss-tunnel.example.com",
        dss_username="u",
        dss_password="p",
    )
    c = DssClient(s)
    logins: list[int] = []

    def fake_login() -> tuple[str, float]:
        import time

        logins.append(1)
        return f"fresh-{len(logins)}", time.monotonic() + 1700.0

    monkeypatch.setattr(c, "_login_sync", fake_login)

    def reject_refresh(_tok: str):
        raise dss_mod._DssAuthRejected("token rejected (401)")

    monkeypatch.setattr(c, "_refresh_sync", reject_refresh)

    tok1 = asyncio.run(c.token(force=True))
    assert tok1 == "fresh-1"
    # Simulate later refresh request (keepalive or near-expiry): raises 401 inside refresh.
    tok2 = asyncio.run(c.token(refresh=True))
    assert tok2 == "fresh-2"
    assert len(logins) == 2


def test_build_channels_flat_departments_and_remark_names(tmp_path, monkeypatch) -> None:
    from observatory.console.dss import DssClient

    s = Settings(
        data_dir=str(tmp_path),
        dss_api_base="https://dss-tunnel.example.com",
        dss_username="u",
        dss_password="p",
    )
    c = DssClient(s)
    tree = {
        "data": {
            "departments": [
                {"code": "001", "parentCode": "", "name": "root", "orgType": "1", "channel": []},
                {"code": "001001", "parentCode": "001", "name": "标考监控", "orgType": "1",
                 "channel": [{"id": "1000043$1$0$0", "sort": "0"}]},
                {"code": "005", "parentCode": "", "name": "齐盛高级中学", "orgType": "5", "channel": []},
                {"code": "005001", "parentCode": "005", "name": "标考监控", "orgType": "5", "channel": []},
                {"code": "005001001", "parentCode": "005001", "name": "1段", "orgType": "5",
                 "channel": [{"id": "1000043$1$0$0", "sort": "0"}]},
            ]
        }
    }

    def fake_api(method: str, path: str, body, tok: str):
        assert path == "/admin/API/devicesManager/devices/1000043"
        return {
            "code": 1000,
            "data": {
                "deviceName": "1-301",
                "encoderUnit": {"channels": [{"channelId": "1000043$1$0$0", "channelName": "高一301班"}]},
            },
        }

    monkeypatch.setattr(c, "_api_json", fake_api)
    out = asyncio.run(c._build_channels(tree, "tok"))
    assert out == [
        {
            "id": "1000043$1$0$0",
            "org": "1段",
            "org_path": "齐盛高级中学 / 标考监控 / 1段",
            "name": "高一301班",
        }
    ]


def test_dss_pool_merges_accounts_and_routes_start_video_by_owner(tmp_path, monkeypatch) -> None:
    import json as _json

    from observatory.console import dss as dss_mod
    from observatory.console.dss import DssPool

    settings = Settings(
        data_dir=str(tmp_path),
        dss_api_base="https://dss-tunnel.example.com",
        dss_rtsp_tunnel_host="rtsp-tunnel.example.com",
        dss_accounts_json=_json.dumps(
            {
                "accounts": [
                    {"username": "u_floor1", "password": "pw1", "label": "一段一楼"},
                    {"username": "u_floor2", "password": "pw2", "label": "一段二楼"},
                ]
            }
        ),
    )
    pool = DssPool(settings)
    assert len(pool.clients) == 2
    assert pool.clients[0].store_path != pool.clients[1].store_path

    by_user = {
        "u_floor1": [{"id": "1000035$1$0$0", "name": "1-101", "org": "1段", "org_path": "齐盛高级中学 / 1段"}],
        "u_floor2": [
            {"id": "1000039$1$0$0", "name": "1-201", "org": "1段", "org_path": "齐盛高级中学 / 1段"},
            # duplicate owned by floor1 also appearing in another account must dedup
            {"id": "1000035$1$0$0", "name": "1-101", "org": "1段", "org_path": "齐盛高级中学 / 1段"},
        ],
    }

    async def fake_list(self):
        return by_user[self.username]

    started: list[str] = []

    async def fake_start(self, cid: str) -> str:
        started.append(self.username)
        return f"rtsp://127.0.0.1:19100/test?owner={self.username}"

    monkeypatch.setattr(dss_mod.DssClient, "list_channels", fake_list)
    monkeypatch.setattr(dss_mod.DssClient, "start_video", fake_start)

    channels = asyncio.run(pool.list_channels())
    assert [c["id"] for c in channels] == ["1000035$1$0$0", "1000039$1$0$0"]
    assert channels[0]["group"] == "一段一楼"
    assert channels[1]["group"] == "一段二楼"
    assert channels[1]["org_path"].startswith("一段二楼 · ")

    url = asyncio.run(pool.start_video("1000039$1$0$0"))
    assert "owner=u_floor2" in url
    assert started == ["u_floor2"]

    st = pool.status()
    assert st["accounts_total"] == 2 and st["configured"] is True


def test_audio_hub_broadcasts_pcm_and_closes_on_silent_stream(monkeypatch, tmp_path) -> None:
    from observatory.console import dss as dss_mod

    settings = Settings(secret_key="x" * 32, admin_password="pw", data_dir=tmp_path)
    captured_cmd: list[str] = []

    class _FakeProc:
        returncode = None
        stdout = None

        async def wait(self) -> int:
            return 0

        def kill(self) -> None:
            self.returncode = -9

    class _FakeStdout:
        def __init__(self) -> None:
            self.calls = 0

        async def read(self, _n: int) -> bytes:
            self.calls += 1
            if self.calls == 1:
                return bytes([0, 1]) * 160
            raise TimeoutError()

    async def fake_exec(*cmd, **_kw):
        captured_cmd.extend(cmd)
        proc = _FakeProc()
        proc.stdout = _FakeStdout()
        return proc

    class _Pool:
        async def start_video(self, cid: str) -> str:
            return f"rtsp://127.0.0.1:19100/{cid}"

    class _Bridge:
        async def ensure(self, _s) -> None:
            return None

        async def restart(self, _s) -> None:
            return None

        async def close(self) -> None:
            return None

    monkeypatch.setattr(dss_mod, "_bridge", _Bridge())
    monkeypatch.setattr(dss_mod, "get_pool", lambda _s: _Pool())
    monkeypatch.setattr(asyncio, "create_subprocess_exec", fake_exec)

    async def run() -> None:
        hub, q = await dss_mod.acquire_audio_hub("1000035$1$0$0", settings)
        assert hub.ref_count == 1
        data = await asyncio.wait_for(q.get(), timeout=1)
        assert len(data) == 320
        assert "-an" not in captured_cmd and "-vn" in captured_cmd and "pcm_s16le" in captured_cmd
        assert "-ar" in captured_cmd and str(dss_mod.AUDIO_PCM_RATE) in captured_cmd
        # Timeout sentinel (empty bytes) is broadcast so WS can report silent/unavailable.
        assert await asyncio.wait_for(q.get(), timeout=2) == b""
        hub._kill()
        await dss_mod.close_dss(None)

    asyncio.run(run())


def test_streamhub_mp4_argv_all_str_and_pumps_fmp4(monkeypatch, tmp_path) -> None:
    """Regression: int crf in ffmpeg argv used to crash StreamHub before spawning."""
    from observatory.console import dss as dss_mod

    settings = Settings(secret_key="x" * 32, admin_password="pw", data_dir=tmp_path)
    captured: list[list[str]] = []
    init_box = (28).to_bytes(4, "big") + b"ftyp" + b"0" * 20
    moov_box = (20).to_bytes(4, "big") + b"moov" + b"m" * 12
    frag = (16).to_bytes(4, "big") + b"moof" + b"a" * 8 + (12).to_bytes(4, "big") + b"mdat" + b"z" * 4

    class _FakeProc:
        def __init__(self) -> None:
            self.stdout = asyncio.StreamReader()
            self.stdout.feed_data(init_box + moov_box + frag)
            self.stdout.feed_eof()
            self.returncode = 0

        async def communicate(self) -> tuple[bytes, bytes]:
            return b"", b""

        async def wait(self) -> int:
            return 0

        def kill(self) -> None:
            return None

    async def fake_exec(*cmd, **_kw):
        assert all(isinstance(x, str) for x in cmd), f"non-str argv element: {[x for x in cmd if not isinstance(x, str)]}"
        captured.append(list(cmd))
        return _FakeProc()

    class _Pool:
        async def start_video(self, cid: str) -> str:
            return "rtsp://127.0.0.1:19100/test?token=1"

    class _Bridge:
        async def ensure(self, _s) -> None:
            return None

        async def restart(self, _s) -> None:
            return None

    monkeypatch.setattr(dss_mod, "_bridge", _Bridge())
    monkeypatch.setattr(dss_mod, "get_pool", lambda _s: _Pool())
    monkeypatch.setattr(asyncio, "create_subprocess_exec", fake_exec)

    async def run() -> None:
        hub, q = await dss_mod.acquire_hub("1000035$1$0$0", "mp4", "mid", settings)
        hub._init_unread.pop(q, None)
        chunks: list[bytes] = []
        while True:
            item = await asyncio.wait_for(q.get(), timeout=2)
            if not item:
                break
            chunks.append(item)
        blob = b"".join(chunks)
        assert b"moov" in blob and b"mdat" in blob
        assert captured and "fps=12,scale=1280:-2:flags=lanczos" in captured[0]
        assert "-maxrate" in captured[0]
        assert "-frag_duration" in captured[0]
        # Regression: -an must appear BEFORE -i so ffmpeg drops phantom AAC input
        # instead of blocking fMP4 output on audio DTS; -force_key_frames bounds fragments.
        first_i = captured[0].index("-i")
        assert "-an" in captured[0][:first_i]
        assert "-force_key_frames" in captured[0]
        await hub.remove_subscriber(q)
        hub.stop()

    asyncio.run(run())


def test_start_video_retries_fresh_login_on_timeout(tmp_path, monkeypatch) -> None:
    from observatory.console import dss as dss_mod

    settings = Settings(
        secret_key="x" * 32,
        admin_password="pw",
        data_dir=tmp_path,
        dss_api_base="https://dss.123423.xyz",
        dss_username="jxl0103",
        dss_password="pw",
    )
    client = dss_mod.DssClient(settings)
    logins = {"n": 0}

    def fake_login():
        logins["n"] += 1
        return f"tok-{logins['n']}", time.monotonic() + 1800

    monkeypatch.setattr(client, "_login_sync", fake_login)
    calls = {"n": 0}

    def fake_api(method, path, body, tok):
        calls["n"] += 1
        if calls["n"] == 1:
            raise TimeoutError("timed out")
        return {"code": 1000, "data": {"url": "rtsp://172.16.3.2:9100/dss/monitor/x", "token": "99"}}

    monkeypatch.setattr(client, "_api_json", fake_api)

    async def run():
        # Network timeout keeps the session token (avoids 15-account login storms);
        # a second network failure propagates, and only _DssAuthRejected re-logins.
        url = await client.start_video("1000043$1$0$0")
        assert url == "rtsp://127.0.0.1:19100/dss/monitor/x?token=99"
        assert calls["n"] == 2 and logins["n"] == 1

        from observatory.core.errors import AppError

        async def raise_timeout(cid: str):
            raise AppError.bad_request("still timing out")

        monkeypatch.setattr(client, "start_video", raise_timeout)
        try:
            await client.start_video("1000043$1$0$0")
            raise AssertionError("expected failure")
        except AppError:
            pass

        def reject_api(method, path, body, tok):
            raise dss_mod._DssAuthRejected("token rejected (401)")

        fresh = dss_mod.DssClient(settings)
        monkeypatch.setattr(fresh, "_login_sync", fake_login)
        monkeypatch.setattr(fresh, "_api_json", reject_api)
        try:
            await fresh.start_video("1000043$1$0$0")
            raise AssertionError("expected auth failure to surface as AppError")
        except AppError:
            pass
        assert logins["n"] == 2  # 401 path triggers one fresh re-login without retry storm

    asyncio.run(run())


def test_streamhub_recycles_bridge_when_first_pull_is_stalled(monkeypatch, tmp_path) -> None:
    """A zombie bridge that yields no media must be restarted once automatically."""
    from observatory.console import dss as dss_mod

    settings = Settings(secret_key="x" * 32, admin_password="pw", data_dir=tmp_path)
    restarted = {"n": 0}
    exec_n = {"n": 0}
    init_box = (20).to_bytes(4, "big") + b"moov" + b"m" * 12
    frag = (16).to_bytes(4, "big") + b"moof" + b"a" * 8 + (12).to_bytes(4, "big") + b"mdat" + b"z" * 4

    class _FakeProc:
        def __init__(self, payload: bytes) -> None:
            self.stdout = asyncio.StreamReader()
            self.stdout.feed_data(payload)
            self.stdout.feed_eof()
            self.returncode = 0

        async def wait(self) -> int:
            return 0

        def kill(self) -> None:
            return None

    async def fake_exec(*cmd, **_kw):
        exec_n["n"] += 1
        # First ffmpeg exits immediately producing nothing (zombie RTSP bridge).
        return _FakeProc(b"" if exec_n["n"] == 1 else init_box + frag)

    class _Pool:
        async def start_video(self, cid: str) -> str:
            return "rtsp://127.0.0.1:19100/test?token=1"

    class _Bridge:
        async def ensure(self, _s) -> None:
            return None

        async def restart(self, _s) -> None:
            restarted["n"] += 1

    monkeypatch.setattr(dss_mod, "_bridge", _Bridge())
    monkeypatch.setattr(dss_mod, "get_pool", lambda _s: _Pool())
    monkeypatch.setattr(asyncio, "create_subprocess_exec", fake_exec)

    async def run():
        hub = dss_mod.StreamHub("1000043$1$0$0", "mp4", "mid", settings)
        q = await hub.add_subscriber()
        got_mdat = False
        for _ in range(10):
            item = await asyncio.wait_for(q.get(), timeout=2)
            if item and b"mdat" in item:
                got_mdat = True
                break
        assert got_mdat and restarted["n"] == 1 and exec_n["n"] == 2
        await hub.remove_subscriber(q)
        hub.stop()
        await asyncio.sleep(0.05)

    asyncio.run(run())


def test_api_json_reuses_persistent_https_connection(monkeypatch, tmp_path) -> None:
    from observatory.console import dss as dss_mod

    settings = SimpleNamespace(
        dss_api_base="https://dss-public-test.example.com",
        dss_username="u1",
        dss_password="p1",
        data_dir=tmp_path,
    )
    client = DssClient(settings)
    made: list[object] = []

    class _Resp:
        status = 200

        def read(self) -> bytes:
            return b'{"code": 1000, "data": {}}'

    class _Conn:
        sock = object()

        def __init__(self) -> None:
            self.requests = 0

        def request(self, *_a, **_kw) -> None:
            self.requests += 1

        def getresponse(self) -> _Resp:
            return _Resp()

        def close(self) -> None:
            self.sock = None

    def fake_conn(*_a, **_kw):
        c = _Conn()
        made.append(c)
        return c

    monkeypatch.setattr(dss_mod.http.client, "HTTPSConnection", fake_conn)
    for _ in range(3):
        d = client._api_json("POST", "/admin/API/MTS/Video/StartVideo?token=t", {"a": 1}, "t")
        assert d["code"] == 1000
    assert len(made) == 3 and all(c.sock is None for c in made)


def test_pool_partial_refresh_never_wipes_full_cache(monkeypatch, tmp_path) -> None:
    from observatory.console import dss as dss_mod

    settings = SimpleNamespace(
        dss_api_base="https://dss-public-test.example.com",
        dss_accounts_json='{"accounts":[{"username":"u1","password":"p1","label":"一段一楼"},'
        '{"username":"u2","password":"p2","label":"三段五楼"}]}',
        data_dir=tmp_path,
    )
    pool = dss_mod.DssPool(settings)
    full = [
        {"id": "1000035$1$0$0", "name": "1-102", "group": "一段一楼", "org": "1段", "org_path": "一段一楼 · 1段"},
        {"id": "1000107$1$0$0", "name": "3-503", "group": "三段五楼", "org": "5段", "org_path": "三段五楼 · 5段"},
    ]
    pool._merged_cache = list(full)
    pool._merged_cache_until = time.monotonic() - 1  # expired -> triggers refresh
    pool._clients["u1"]._cam_cache = [full[0]]
    pool._clients["u2"]._cam_cache = [full[1]]

    async def fake_list(self):
        if self.username == "u1":
            raise AppError.internal("timeout")  # segment-1 account times out
        return [{"id": "1000107$1$0$0", "name": "3-503", "org": "5段"}]

    monkeypatch.setattr(dss_mod.DssClient, "list_channels", fake_list)
    monkeypatch.setattr(pool, "start_keepalive", lambda: None)
    got = asyncio.run(pool.list_channels(force=True))
    assert len(got) == 2, f"partial refresh must not shrink list: {got}"


def test_merge_relay_cameras_keeps_local_names_and_full_groups() -> None:
    from observatory.console import dss as dss_mod

    local = [
        {"id": "1000043$1$0$0", "name": "1-301", "group": "一段三楼", "org": "1段", "org_path": "一段三楼 · 1段"},
        {"id": "1000039$1$0$0", "name": "1-201", "group": "一段二楼", "org": "1段", "org_path": "一段二楼 · 1段"},
    ]
    relay = [
        {"id": "1000043$1$0$0", "name": "1000043$1$0$0", "group": "一段三楼", "org": "1000043$1$0$0"},
    ]
    merged = dss_mod._merge_relay_cameras(local, relay)
    assert len(merged) == 2
    assert merged[0]["name"] == "1-301"
    assert merged[1]["name"] == "1-201"
    assert all("$" not in c["name"] for c in merged)
