"""Go 受控端（阶段 1）集成测试：真 uvicorn 服务端 + 真 Go exe 子进程。

覆盖（验收 A 清单的真机等价项）：
- 零凭据 enroll：无 token 的 Go agent 上线 → 服务端自动建设备记录
- exec 逐字段：exit_code/stdout/stderr/stdout_truncated/stderr_truncated/duration_ms/timed_out
- 生命周期命令：log_tail / reload_config 由 Go 自身执行并返回正确形状
- 401 轮换：服务端同 uid 重注册（令牌轮换）→ agent 旧 token 401 → 单飞重注册 → 新 token 落盘
- 410 终态：uninstall/ack 立墓碑 → agent 进程退出
- 重启恢复：pending 命令在 agent 重启后重执行、结果补发到服务端
"""

from __future__ import annotations

import base64
import json
import os
import socket
import subprocess
import threading
import time
from pathlib import Path
from typing import Any

import httpx
import pytest

from tests.helpers import TEST_ADMIN_PASSWORD, prepare_env

REPO_ROOT = Path(__file__).resolve().parent.parent.parent
GO_EXE = REPO_ROOT / "agent-go" / "dist" / "observatory-agent.exe"
GO_VERSION = (REPO_ROOT / "agent-go" / "VERSION").read_text().strip()

pytestmark = pytest.mark.windows_only

pytest.importorskip("uvicorn", reason="集成测试需要 uvicorn 起真服务端")

# 测试专用固定回环基址：所有请求都打到这里（唯一出口，主机写死）。
LOOPBACK_HOST = "127.0.0.1"
# 部署准入密钥：服务端与 agent 预置 config 必须一致（enroll 10b 自愈路径）。
TEST_ADMISSION_KEY = "go-agent-test-admission-key"


# --------------------------------------------------------------- 基础设施 ---

def _free_port() -> int:
    sock = socket.socket()
    sock.bind((LOOPBACK_HOST, 0))
    port = int(sock.getsockname()[1])
    sock.close()
    return port


class RealServer:
    """同进程起一个真 uvicorn（真端口，供 Go exe 访问）。

    HTTP 出口是唯一一个 httpx.Client，base_url 固定为回环地址；
    所有调用点只传相对路径字面量。
    """

    def __init__(self, tmp_dir: Path) -> None:
        prepare_env(tmp_dir)
        # 关键：enroll 响应会把服务端 public_base_urls 下发给 agent 并落盘。
        # 不指向回环的话，Go agent 拿到生产域名会去连生产服务器（真实事故）。
        self.port = _free_port()
        os.environ["OBS_PUBLIC_BASE_URLS"] = f"http://{LOOPBACK_HOST}:{self.port}"
        from observatory.main import create_app  # noqa: PLC0415

        self.app = create_app()
        # 令牌轮换宽限（默认 7200s）会让旧令牌在轮换后仍然有效，agent 收不到
        # 401 也就不会走重注册路径。测试归零：旧令牌即刻失效。
        self.app.state.settings.token_rotate_grace_s = 0
        # 部署准入密钥：401 后的无凭据重注册（enroll.py 步骤 10b readmit_key）
        # 是生产唯一的自愈路径，必须配置密钥才放行。
        self.app.state.settings.enroll_key = TEST_ADMISSION_KEY
        # 捕获服务端事件循环：registry 会话必须在其归属 loop 上关闭（跨线程
        # 直接 await uvicorn websocket 会静默失败）。create_app 已占用 lifespan，
        # on_startup 事件处理器不会触发——用 ASGI 包装在首个请求时捕获。
        import asyncio  # noqa: PLC0415

        import uvicorn  # noqa: PLC0415

        config = uvicorn.Config(self.app, host=LOOPBACK_HOST, port=self.port, log_level="warning")
        self.server = uvicorn.Server(config)
        self.thread = threading.Thread(target=self.server.run, daemon=True)
        self.thread.start()
        deadline = time.time() + 15
        while time.time() < deadline and not self.server.started:
            time.sleep(0.05)
        assert self.server.started, "uvicorn 15s 内未就绪"
        self.client = httpx.Client(base_url=f"http://{LOOPBACK_HOST}:{self.port}", timeout=10)
        self._admin_token = ""
        # 服务端事件循环：registry 会话必须在其归属 loop 上关闭（跨线程直接
        # await uvicorn websocket 会静默失败）。create_app 已占用 lifespan，
        # 挂不上 on_startup——借 register 钩子在首次会话注册时捕获。
        self.loop: asyncio.AbstractEventLoop | None = None
        links = self.app.state.links
        orig_register = links.register

        async def _register_capture_loop(device_id, session, **kw):  # type: ignore[no-untyped-def]
            if self.loop is None:
                self.loop = asyncio.get_running_loop()
            return await orig_register(device_id, session, **kw)

        links.register = _register_capture_loop  # type: ignore[method-assign]

    def admin(self) -> str:
        if not self._admin_token:
            response = self.client.post("/api/v1/auth/login", json={"password": TEST_ADMIN_PASSWORD})
            assert response.status_code == 200, response.text
            self._admin_token = str(response.json()["data"]["token"])
        return self._admin_token

    def console(self, method: str, path: str, json_body: dict | None = None) -> dict:
        response = self.client.request(
            method,
            path,
            json=json_body,
            headers={"Authorization": f"Bearer {self.admin()}"},
        )
        assert response.status_code == 200, f"{method} {path}: {response.text}"
        return dict(response.json())

    def stop(self) -> None:
        self.server.should_exit = True
        self.thread.join(timeout=10)
        self.client.close()


class GoAgent:
    """--console 模式的 Go 受控端子进程（临时数据目录）。"""

    def __init__(self, tmp_dir: Path, server: RealServer, *, pre_config: dict | None = None) -> None:
        self.data_dir = tmp_dir
        if pre_config is not None:
            (tmp_dir / "config.json").write_text(json.dumps(pre_config), encoding="utf-8")
        env = os.environ.copy()
        env["OBS_PROGRAM_DATA"] = str(tmp_dir)
        env["OBS_BASE_URLS"] = f"http://{LOOPBACK_HOST}:{server.port}"
        # 测试进程非提升，icacls 加固后连自己写的 config.json 都读不回；
        # 让 agent 跳过加固以便测试取证（生产链路绝不设置）。
        env["OBS_SKIP_ACL_HARDEN"] = "1"
        self.log_path = tmp_dir / "agent-stderr.log"
        self._log_handle = self.log_path.open("w", encoding="utf-8")
        self.proc = subprocess.Popen(  # noqa: S603 - 固定路径的测试受控端
            [str(GO_EXE), "--console"],
            env=env,
            stdout=self._log_handle,
            stderr=subprocess.STDOUT,
        )

    def tail_log(self, lines: int = 30) -> str:
        try:
            return "\n".join(self.log_path.read_text(encoding="utf-8", errors="replace").splitlines()[-lines:])
        except OSError:
            return "(no log)"

    def config(self) -> dict:
        path = self.data_dir / "config.json"
        for _ in range(50):
            if path.exists():
                try:
                    return json.loads(path.read_text(encoding="utf-8"))
                except json.JSONDecodeError:
                    pass
            time.sleep(0.1)
        raise AssertionError("Go agent 10s 内未写出 config.json")

    def state(self) -> dict:
        path = self.data_dir / "agent-state.json"
        if not path.exists():
            return {}
        return json.loads(path.read_text(encoding="utf-8"))

    def stop(self) -> None:
        self.proc.terminate()
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            self.proc.kill()
            self.proc.wait(timeout=5)
        self._log_handle.close()


def _wait(fn, *, timeout_s: float = 60, what: str = "条件"):  # type: ignore[no-untyped-def]
    deadline = time.time() + timeout_s
    last: Any = None
    while time.time() < deadline:
        try:
            last = fn()
            if last:
                return last
        except Exception as exc:  # noqa: BLE001 - 轮询里任何异常都记下来继续等
            last = exc
        time.sleep(0.5)
    raise AssertionError(f"{timeout_s}s 内未等到{what}，最后状态: {last!r}")


def _find_device(server: RealServer, uid: str) -> dict | None:
    body = server.console("GET", "/api/v1/devices?limit=200")
    data = body.get("data", body)
    items = data.get("devices", data.get("items", [])) if isinstance(data, dict) else data
    for item in items:
        if item.get("uid") == uid:
            return dict(item)
    return None


def _send(server: RealServer, uid: str, command_type: str, payload: dict, *, confirm: bool = False) -> dict:
    body: dict = {"type": command_type, "payload": payload}
    if confirm:
        body["confirm"] = True
    resp = server.console("POST", f"/api/v1/devices/{uid}/commands", body)
    data = resp.get("data", resp)
    assert data.get("id"), resp
    return data


def _command(server: RealServer, uid: str, command_id: str) -> dict:
    body = server.console("GET", f"/api/v1/devices/{uid}/commands/{command_id}")
    return body.get("data", body)


def _wait_command(server: RealServer, uid: str, command_id: str, *, timeout_s: float = 60) -> dict:
    def done() -> dict | None:
        record = _command(server, uid, command_id)
        if record.get("status") in ("ok", "error", "timeout"):
            return record
        return None

    return _wait(done, timeout_s=timeout_s, what=f"命令 {command_id} 终态")


@pytest.fixture(scope="module")
def server(tmp_path_factory):  # type: ignore[no-untyped-def]
    instance = RealServer(tmp_path_factory.mktemp("go-agent-server"))
    yield instance
    instance.stop()


@pytest.fixture(scope="module")
def go_agent(server, tmp_path_factory):  # type: ignore[no-untyped-def]
    if not GO_EXE.exists():
        pytest.skip("agent-go/dist/observatory-agent.exe 不存在（先跑 build.ps1）")
    # exec 门控默认关闭（安全默认）：测试预置开启；enroll_key 对齐服务端
    # 准入密钥（装机时写入 config 的生产语义）。
    instance = GoAgent(
        tmp_path_factory.mktemp("go-agent-data"),
        server,
        pre_config={"settings": {"exec_enabled": True}, "enroll_key": TEST_ADMISSION_KEY},
    )
    yield instance
    instance.stop()


def _device_uid(agent: GoAgent) -> str:
    # 预置 config 可能还没有 device_uid（enroll 成功后才落盘）——轮询等待。
    def uid_ready():  # type: ignore[no-untyped-def]
        try:
            uid = agent.config().get("device_uid")
        except AssertionError:
            return None
        return uid if uid else None

    uid = str(_wait(uid_ready, timeout_s=90, what="config 落盘 device_uid"))
    assert uid.startswith("OBS-"), uid
    # 并存形态：Go 受控端使用 OBS-<主机12位>-G 独立身份，不与 Python 版抢设备记录。
    assert uid.endswith("-G"), uid
    return uid


# ------------------------------------------------------------------- 用例 ---


def test_go_agent_enrolls_and_executes(server: RealServer, go_agent: GoAgent) -> None:
    uid = _device_uid(go_agent)
    # enroll：设备自动建档，版本来自 VERSION 文件。
    device = _wait(lambda: _find_device(server, uid), timeout_s=60, what="设备注册")
    assert device is not None
    assert device.get("agent_version") == GO_VERSION
    # 并存标记：agent_impl="go" + host_uid（主机身份）；0.3.37 起 update/
    # uninstall 已实现：uninstall 能力位在线即 true，update 需要服务端存在更新包。
    def control_ready():  # type: ignore[no-untyped-def]
        item = _find_device(server, uid)
        if not item:
            return None
        caps = (item.get("presence") or {}).get("capabilities") or {}
        return item if caps.get("control") else None

    device = _wait(control_ready, timeout_s=60, what="Go WS 链路与 control 能力就绪")
    assert device.get("agent_impl") == "go"
    assert device.get("host_uid") == uid[:-2]
    capabilities = device["presence"]["capabilities"]
    assert capabilities["screenshot"] is True
    assert capabilities["timeline"] is True
    assert capabilities["control"] is True
    assert capabilities["control_input"] is True
    assert capabilities["files"] is True
    assert capabilities["uninstall"] is True
    assert capabilities["update"] is False

    # exec 逐字段。
    record = _send(server, uid, "exec", {"command": "echo go-integration-ok", "timeout_s": 10}, confirm=True)
    result = _wait_command(server, uid, str(record["id"]))
    assert result["status"] == "ok", result
    payload = result.get("result") or {}
    assert payload.get("exit_code") == 0
    assert "go-integration-ok" in str(payload.get("stdout"))
    assert payload.get("stderr") == ""
    assert payload.get("stdout_truncated") is False
    assert payload.get("stderr_truncated") is False
    assert payload.get("timed_out") is False
    assert isinstance(payload.get("duration_ms"), int)

    # 0.3.38 生命周期命令：log_tail / reload_config 由 Go 自身执行。
    record = _send(server, uid, "log_tail", {"lines": 10})
    result = _wait_command(server, uid, str(record["id"]))
    assert result["status"] == "ok", result
    lines = (result.get("result") or {}).get("lines")
    assert isinstance(lines, list), result
    reload_record = _send(server, uid, "reload_config", {})
    reload_result = _wait_command(server, uid, str(reload_record["id"]))
    assert reload_result["status"] == "ok", reload_result
    assert isinstance((reload_result.get("result") or {}).get("config"), dict), reload_result


def test_go_agent_files_roundtrip(server: RealServer, go_agent: GoAgent, tmp_path: Path) -> None:
    """0.3.31 files：真 Go exe 走 write → read → list 闭环。"""

    uid = _device_uid(go_agent)
    target = tmp_path / "go-files-roundtrip.txt"
    body = "hello-go-files-0.3.31"
    encoded = base64.b64encode(body.encode("utf-8")).decode("ascii")

    write = _wait_command(
        server,
        uid,
        str(_send(server, uid, "files", {
            "op": "write", "path": str(target), "data": encoded, "truncate": True,
        })["id"]),
    )
    assert write["status"] == "ok", write
    inner = (write.get("result") or {}).get("data") or {}
    assert inner.get("written") == len(body) and inner.get("size") == len(body)

    read = _wait_command(
        server,
        uid,
        str(_send(server, uid, "files", {"op": "read", "path": str(target), "offset": 0, "length": 1024})["id"]),
    )
    assert read["status"] == "ok", read
    read_data = (read.get("result") or {}).get("data") or {}
    assert base64.b64decode(str(read_data.get("data") or "")).decode("utf-8") == body
    assert read_data.get("eof") is True

    listing = _wait_command(
        server,
        uid,
        str(_send(server, uid, "files", {"op": "list", "path": str(tmp_path)})["id"]),
    )
    assert listing["status"] == "ok", listing
    listed = (listing.get("result") or {}).get("data") or {}
    names = [entry.get("name") for entry in listed.get("entries") or []]
    assert target.name in names


def test_go_agent_screenshot_roundtrip(server: RealServer, go_agent: GoAgent) -> None:
    """0.3.32 screenshot：真 Go exe 抓屏回执 + 帧上传落库（无桌面时至少不得 UNSUPPORTED）。"""

    uid = _device_uid(go_agent)
    record = _send(server, uid, "screenshot", {})
    result = _wait_command(server, uid, str(record["id"]))
    assert result.get("error_code") != "UNSUPPORTED", result
    if result["status"] != "ok":
        # CI 会话 0 / 锁屏环境采不到桌面：只要求失败可观测（不是能力缺失）。
        assert "截图失败" in str(result.get("error")), result
        pytest.skip(f"当前会话无可采集桌面：{result.get('error')}")
    payload = result.get("result") or {}
    assert int(payload.get("width") or 0) > 0
    assert int(payload.get("height") or 0) > 0
    assert int(payload.get("bytes") or 0) > 0
    assert isinstance(payload.get("frame_ts"), int)

    def frame_uploaded():  # type: ignore[no-untyped-def]
        device = _find_device(server, uid)
        return device.get("latest_frame_id") if device else None

    frame_id = _wait(frame_uploaded, timeout_s=30, what="Go 截图上帧")
    latest = server.console("GET", f"/api/v1/devices/{uid}/frames/latest")
    data = latest.get("data") or latest
    # 后台周期采屏可能在读到 frame_id 后又上传了新帧：latest 应 >= frame_id，且目标帧图片可下载。
    latest_id = (data.get("frame") or {}).get("id")
    assert isinstance(latest_id, int) and latest_id >= int(frame_id)
    img_resp = server.client.get(f"/api/v1/devices/{uid}/frames/{frame_id}?variant=full")
    assert img_resp.status_code == 200 and len(img_resp.content) > 0


def test_go_agent_control_start_input_stop_pad(server: RealServer, go_agent: GoAgent) -> None:
    """0.3.33 control（触控板模式）：真 Go exe 收到 start→input→stop 并启停 helper。"""

    from websockets.sync.client import connect  # noqa: PLC0415

    uid = _device_uid(go_agent)
    def pad_ready():  # type: ignore[no-untyped-def]
        item = _find_device(server, uid)
        if not item:
            return None
        caps = (item.get("presence") or {}).get("capabilities") or {}
        return item if caps.get("control_input") else None

    _wait(pad_ready, timeout_s=60, what="Go control_input 能力就绪")
    grant = server.console(
        "POST", f"/api/v1/devices/{uid}/control", {"confirm": True, "ttl_s": 60, "video": False}
    )
    data = grant.get("data", grant)
    token = str(data["token"])
    ws_url = f"ws://{LOOPBACK_HOST}:{server.port}/api/v1/devices/{uid}/control?token={token}"
    with connect(ws_url, open_timeout=10) as viewer:
        ready = json.loads(viewer.recv(timeout=10))
        assert ready.get("type") == "ready", ready
        _wait(
            lambda: "实时控制流开始" in go_agent.tail_log(500) and "video=false" in go_agent.tail_log(500),
            timeout_s=20,
            what="Go 控制 helper 启动日志",
        )
        # 相对 0,0 移动：不真正移动鼠标，但完整走 control→manager→helper stdin→注入账本路径。
        viewer.send(json.dumps({"type": "input", "ev": {"kind": "mouse", "action": "move", "relative": True, "dx": 0, "dy": 0}}))
        time.sleep(0.3)
    _wait(
        lambda: "实时控制结束" in go_agent.tail_log(500),
        timeout_s=20,
        what="Go 控制 helper 停止并释放日志",
    )


def test_go_agent_control_video_frames(server: RealServer, go_agent: GoAgent) -> None:
    """0.3.33 control（画面模式）：真 Go exe 经 WS 二进制控制帧下发 JPEG。"""

    from websockets.sync.client import connect  # noqa: PLC0415

    uid = _device_uid(go_agent)
    def video_ready():  # type: ignore[no-untyped-def]
        item = _find_device(server, uid)
        if not item:
            return None
        caps = (item.get("presence") or {}).get("capabilities") or {}
        return item if caps.get("control") else None

    _wait(video_ready, timeout_s=60, what="Go control 能力就绪")
    grant = server.console(
        "POST", f"/api/v1/devices/{uid}/control", {"confirm": True, "ttl_s": 60, "video": True}
    )
    data = grant.get("data", grant)
    token = str(data["token"])
    ws_url = f"ws://{LOOPBACK_HOST}:{server.port}/api/v1/devices/{uid}/control?token={token}"
    with connect(ws_url, open_timeout=10) as viewer:
        ready = json.loads(viewer.recv(timeout=10))
        assert ready.get("type") == "ready", ready
        try:
            frame = viewer.recv(timeout=15)
        except TimeoutError:
            pytest.skip("当前测试会话无可采集桌面（helper 无法抓屏），已由 screenshot 用例覆盖能力位")
        assert isinstance(frame, (bytes, bytearray)), f"控制帧应为二进制 JPEG: {type(frame)}"
        assert bytes(frame[:2]) == b"\xff\xd8", "控制帧不是 JPEG"
        assert len(frame) > 1000
        assert "实时控制流开始" in go_agent.tail_log(500)


def _kick_session(server: RealServer, uid: str) -> None:
    """强关该设备的现役链路会话（registry 按 uid 匹配）。

    令牌轮换不踢现役会话（鉴权只发生在握手时）——必须关掉它，agent 重连
    握手才会用旧令牌吃 401，进而触发单飞重注册。会话归属 uvicorn 的事件
    循环，必须 run_coroutine_threadsafe 投回去，不能在测试线程直接 await。
    """

    import asyncio  # noqa: PLC0415

    assert server.loop is not None, "服务端事件循环未捕获（agent 尚未注册会话）"

    async def kick() -> tuple[int, str]:
        links = server.app.state.links
        kicked = 0
        diag = []
        for session in links.sessions():
            s_uid = str(getattr(session, "uid", ""))
            s_closed = bool(getattr(session, "closed", True))
            diag.append(f"uid={s_uid} closed={s_closed} carrier={getattr(session, 'carrier', '?')}")
            if s_uid == uid and not s_closed:
                await session.close(code=4000, reason="test: token rotated")
                kicked += 1
        return kicked, "; ".join(diag) or "(registry empty)"

    kicked, diag = asyncio.run_coroutine_threadsafe(kick(), server.loop).result(timeout=10)
    assert kicked >= 1, f"未找到该设备的现役会话（目标 uid={uid}）；registry: {diag}"


def test_go_agent_reauth_on_revoked_token(server: RealServer, go_agent: GoAgent) -> None:
    uid = _device_uid(go_agent)
    old_token = str(go_agent.config().get("token") or "")
    assert old_token, "agent 应已持有 token"

    # 持证明在线轮换：服务端覆写 token_hash；宽限=0 → 旧令牌即刻失效。
    status, body = _enroll(server, uid, token=old_token)
    assert status == 200, body

    # 强关现役会话 → agent 重连握手 401 → 单飞重注册（测试环境开放 enroll）
    # → 新 token 落盘。
    _kick_session(server, uid)

    def token_rotated() -> bool:
        cfg = go_agent.config()
        token = str(cfg.get("token") or "")
        return bool(token) and token != old_token

    _wait(token_rotated, timeout_s=90, what="token 轮换落盘")

    # 不携带 agent_impl/host_uid 的轮换不得清掉并存标记。
    def metadata_preserved() -> bool:
        device = _find_device(server, uid)
        return bool(device and device.get("agent_impl") == "go" and device.get("host_uid") == uid[:-2])

    _wait(metadata_preserved, timeout_s=30, what="轮换后 agent_impl/host_uid 保留")

    # 新 token 可用：命令继续能跑通。
    record = _send(server, uid, "exec", {"command": "echo after-reauth", "timeout_s": 10}, confirm=True)
    result = _wait_command(server, uid, str(record["id"]))
    assert result["status"] == "ok", result
    assert "after-reauth" in str((result.get("result") or {}).get("stdout"))


def _enroll(server: RealServer, uid: str, token: str = "") -> tuple[int, dict]:
    # 带当前设备令牌 = 所有权证明：服务端允许"在线轮换"（enroll.py 步骤 7+8）。
    # 不带证明的裸 enroll 会被 device_online 接管守卫拒绝。
    response = server.client.post(
        "/api/v1/agent/enroll",
        json={
            "uid": uid,
            "hostname": "go-agent-test",
            "os_name": "Windows",
            "os_version": "11",
            "arch": "AMD64",
            "agent_version": GO_VERSION,
        },
        headers={"X-Device-Token": token} if token else None,
    )
    return response.status_code, dict(response.json())


def test_go_agent_restart_replays_pending(server: RealServer, go_agent: GoAgent, tmp_path_factory) -> None:
    uid = _device_uid(go_agent)
    marker_dir = tmp_path_factory.mktemp("go-replay-marker")
    marker = str(marker_dir / "exec-marker.txt")
    # 非幂等 exec（先落一次标记再 sleep 25s）+ 立即杀掉 agent：pending 已落盘、结果未送达。
    record = _send(
        server,
        uid,
        "exec",
        {"command": f"echo started >> \"{marker}\" & powershell -NoProfile -Command \"Start-Sleep -Seconds 25\"", "timeout_s": 60},
        confirm=True,
    )
    command_id = str(record["id"])

    def marker_written_and_pending() -> bool:
        pending = go_agent.state().get("pending_commands") or []
        has_pending = any(str(p.get("id")) == command_id or p.get("command_id") == command_id for p in pending)
        return has_pending and Path(marker).exists() and len(Path(marker).read_text().splitlines()) == 1

    _wait(marker_written_and_pending, timeout_s=60, what="exec 首次执行标记写入且 pending 落盘")

    go_agent.stop()
    revived = GoAgent(go_agent.data_dir, server)
    try:
        result = _wait_command(server, uid, command_id, timeout_s=120)
        assert result["status"] == "ok", result
        payload = result.get("result") or {}
        # 新契约：进程重启后非幂等 exec 绝不重放，回执标记 skipped_replay，且 marker 行数保持 1。
        assert payload.get("skipped_replay") is True, json.dumps(payload, ensure_ascii=False)
        time.sleep(2)
        assert len(Path(marker).read_text().splitlines()) == 1, "重启后 exec 不得再次执行"
    finally:
        revived.stop()


def test_go_agent_exits_on_tombstone(server: RealServer, tmp_path_factory) -> None:
    tmp_dir = tmp_path_factory.mktemp("go-agent-tombstone")
    agent = GoAgent(tmp_dir, server, pre_config={"enroll_key": TEST_ADMISSION_KEY})
    try:
        uid = _device_uid(agent)
        _wait(lambda: _find_device(server, uid), timeout_s=60, what="设备注册")

        # 以设备身份调 uninstall/ack 立墓碑（服务端语义：确认即 uninstalled_at_ms）。
        # 注意：ack 只把会话移出 registry、不关 socket——现役 agent 自己 ack 后
        # 会自退，不依赖服务端踢线；410 终态的真实触发场景是墓碑后带死令牌重连。
        token = str(agent.config().get("token") or "")
        assert token, "agent 应已持有 token"
        response = server.client.post(
            "/api/v1/agent/uninstall/ack",
            json={"stage": "done"},
            headers={"X-Device-Token": token},
        )
        assert response.status_code == 200, response.text

        # 重启 agent：新进程带墓碑前颁发的死令牌握手 → 服务端 4410 → 终态退出。
        agent.stop()
        revived = GoAgent(agent.data_dir, server)
        try:
            def exited() -> bool:
                return revived.proc.poll() is not None

            _wait(exited, timeout_s=120, what="墓碑后 agent 进程退出")
        finally:
            if revived.proc.poll() is None:
                revived.stop()
    finally:
        if agent.proc.poll() is None:
            agent.stop()
