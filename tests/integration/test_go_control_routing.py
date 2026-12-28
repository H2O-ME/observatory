"""Go/Python 实时控制归属路由 + 主机级单 viewer 锁（0.3.33）。

锁定：
- 默认 control 授权落 Python 主机行；go_features=control 且 Go ≥0.3.33 WS
  在线能力位就绪时只落 Go 伴生行；
- 同一主机（主机行 + Go 伴生行）任一时刻只有一个控制 grant，新 grant 会
  向旧执行者发 ctrl_stop 并以 4410 关闭旧观看端；
- 切换 go_features 的控制归属会立即撤销旧执行者的活跃控制会话；
- Go 旧版（<0.3.33）或 HTTP 载体不声明 control 能力、不路由；
- 主机 control_enabled=false 时 Go 也不能接管。
"""

from __future__ import annotations

import sqlite3
import time
from pathlib import Path

import pytest
from fastapi import WebSocketDisconnect

pytestmark = pytest.mark.integration


@pytest.fixture(scope="module")
def client(tmp_path_factory):
    from tests.helpers import running_app

    with running_app(tmp_path_factory.mktemp("go-control-route")) as running:
        yield running


def _sql(client, statement: str, params: tuple = ()):
    path = Path(client.app.state.settings.data_dir) / "observatory.db"
    connection = sqlite3.connect(path)
    try:
        rows = connection.execute(statement, params).fetchall()
        connection.commit()
        return rows
    finally:
        connection.close()


def _device_id(client, uid: str) -> int:
    rows = _sql(client, "SELECT id FROM devices WHERE uid = ?", (uid,))
    assert len(rows) == 1, uid
    return int(rows[0][0])


def _admin(client) -> dict[str, str]:
    from tests.helpers import TEST_ADMIN_PASSWORD

    response = client.post("/api/v1/auth/login", json={"password": TEST_ADMIN_PASSWORD})
    assert response.status_code == 200, response.text
    return {"Authorization": f"Bearer {response.json()['data']['token']}"}


def _enroll(client, uid: str, *, version: str = "0.3.33", extra: dict | None = None) -> str:
    payload = {
        "uid": uid,
        "hostname": "control-host",
        "os_name": "Windows",
        "os_version": "11",
        "arch": "AMD64",
        "agent_version": version,
    }
    payload.update(extra or {})
    response = client.post("/api/v1/agent/enroll", json=payload)
    assert response.status_code == 200, response.text
    return str(response.json()["token"])


def _hello(uid: str, version: str = "0.3.33", capture: dict | None = None) -> dict:
    body: dict = {
        "agent_version": version,
        "protocol": 3,
        "boot_id": f"boot-{uid}",
        "device_uid": uid,
        "last_ack_id": "",
        "device_time_ms": int(time.time() * 1000),
    }
    if capture is not None:
        body["state"] = {"capture": capture}
    return {
        "v": 3,
        "id": f"hello-{uid}-{time.time_ns()}",
        "t": "hello",
        "ts_ms": int(time.time() * 1000),
        "body": body,
    }


def _link_probe(client, token: str):
    return client.post(
        "/api/v1/agent/link",
        headers={"X-Device-Token": token},
        json={
            "v": 3,
            "last_ack_id": "",
            "items": [
                {
                    "v": 3,
                    "id": f"probe-{time.time_ns()}",
                    "t": "event",
                    "ts_ms": int(time.time() * 1000),
                    "body": {"event": "probe", "data": {}},
                }
            ],
        },
    )


def _patch_settings(client, uid: str, settings: dict) -> None:
    response = client.patch(
        f"/api/v1/devices/{uid}",
        json={"settings": settings},
        headers=_admin(client),
    )
    assert response.status_code == 200, response.text


def _recv_config(ws) -> dict:
    while True:
        message = ws.receive_json()
        if message.get("t") == "config":
            return message["body"]["config"]


def _recv_control(ws, action: str, *, token: str | None = None, seen: set[str] | None = None) -> dict:
    while True:
        message = ws.receive_json()
        if message.get("t") != "control":
            continue
        body = message.get("body") or {}
        if body.get("action") != action:
            continue
        if token is not None and body.get("session") != token:
            continue
        if seen is not None:
            if message.get("id") in seen:
                continue
            seen.add(message.get("id"))
        return message


def test_control_go_routing_and_single_viewer_lock(client) -> None:
    host = "OBS-CTL-GO"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.33")
    go_token = _enroll(client, go, version="0.3.33", extra={"agent_impl": "go", "host_uid": host})
    host_id = _device_id(client, host)
    go_id = _device_id(client, go)

    with (
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws,
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws,
    ):
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        go_ws.send_json(_hello(go, version="0.3.33"))
        assert go_ws.receive_json()["t"] == "welcome"

        # 能力位：Go 0.3.33 在 WS 链路上声明 control/control_input；
        # 主机卡片按 go_features 归属折叠显示 Go 的能力。
        detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client)).json()["data"]["device"]
        go_caps = detail["presence"]["capabilities"]
        assert go_caps["control"] is True and go_caps["control_input"] is True

        _patch_settings(client, host, {"go_features": "control"})
        host_detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        assert host_detail["presence"]["capabilities"]["control"] is True
        # 主机卡片的归属面板数据：当前归属 + 每个功能此刻能否交给 Go（与下发判定同源）。
        # go_features 不下发也不进设置视图，浏览器只能从这里读到当前归属。
        go_summary = host_detail["go"]
        assert go_summary["owned"] == ["control"]
        assert go_summary["features"]["control"] is True
        assert go_summary["features"]["update"] is False
        listed = {
            row["uid"]: row for row in client.get("/api/v1/devices", headers=_admin(client)).json()["data"]["devices"]
        }
        assert listed[host]["go"]["owned"] == ["control"]
        assert listed[host]["go"]["features"]["files"] is True

        # 授权解析到 Go 伴生行。
        grant1 = client.post(
            f"/api/v1/devices/{host}/control",
            json={"confirm": True, "ttl_s": 60},
            headers=_admin(client),
        )
        assert grant1.status_code == 200, grant1.text
        token1 = grant1.json()["data"]["token"]
        from observatory.console.control import SESSIONS

        g1 = SESSIONS.get(token1)
        assert g1 is not None
        assert g1.device_id == host_id
        assert g1.agent_device_id == go_id, "control 应路由到 Go 伴生行"

        seen: set[str] = set()
        with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token1}") as viewer1:
            assert viewer1.receive_json()["type"] == "ready"
            start1 = _recv_control(go_ws, "start", token=token1, seen=seen)
            assert start1["body"]["session"] == token1

            # 第二个 grant 必须抢占同一主机的唯一 viewer：旧观看端 4410 关闭，
            # 停止信封发给旧执行者 Go 伴生行。
            grant2 = client.post(
                f"/api/v1/devices/{host}/control",
                json={"confirm": True, "ttl_s": 60},
                headers=_admin(client),
            )
            assert grant2.status_code == 200, grant2.text
            token2 = grant2.json()["data"]["token"]
            stop1 = _recv_control(go_ws, "stop", seen=seen)
            assert stop1["body"]["session"] == token1
            with pytest.raises(WebSocketDisconnect) as closed:
                while True:
                    viewer1.receive_json()
            assert closed.value.code == 4410

            with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token2}") as viewer2:
                assert viewer2.receive_json()["type"] == "ready"
                _recv_control(go_ws, "start", token=token2, seen=seen)

                # 切回归属（go_features 清空）：旧执行者（Go）收到 stop，
                # 旧观看端 4410 关闭；新 grant 回到 Python 主机行。
                _patch_settings(client, host, {"go_features": ""})
                stop2 = _recv_control(go_ws, "stop", token=token2, seen=seen)
                assert stop2["body"]["session"] == token2
                with pytest.raises(WebSocketDisconnect) as closed2:
                    while True:
                        viewer2.receive_json()
                assert closed2.value.code == 4410

                grant3 = client.post(
                    f"/api/v1/devices/{host}/control",
                    json={"confirm": True, "ttl_s": 60},
                    headers=_admin(client),
                )
                assert grant3.status_code == 200, grant3.text
                token3 = grant3.json()["data"]["token"]
                g3 = SESSIONS.get(token3)
                assert g3 is not None and g3.agent_device_id == host_id
                with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token3}") as viewer3:
                    assert viewer3.receive_json()["type"] == "ready"
                    # 新 start 只发 Python 主机会话；Go 会话不应收到 token3。
                    start3 = _recv_control(host_ws, "start", token=token3)
                    assert start3["body"]["session"] == token3


def test_go_companion_inherits_host_control_overrides(client) -> None:
    """Go 伴生的 runtime config 必须继承主机设备级控制覆盖（分辨率/帧率/画质）。

    生产回归：主机设了 control_max_width=800，Go 控制帧仍是 1024——服务端
    welcome/config 已带主机 effective，但 Go 的 applyServerConfig 白名单只遍历
    DefaultSettings()，缺 control_* 键时被直接丢弃。
    """

    host = "OBS-CTL-OVERRIDE"
    go = host + "-G"
    host_token = _enroll(client, host)
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host})
    _patch_settings(client, host, {"control_max_width": 800, "control_fps": 5, "control_quality": 30})
    with (
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws,
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws,
    ):
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        go_ws.send_json(_hello(go))
        welcome = go_ws.receive_json()
        assert welcome["t"] == "welcome"
        config = welcome["body"]["config"]
        assert config["control_max_width"] == 800
        assert config["control_fps"] == 5
        assert config["control_quality"] == 30

        # 之后在主机上改覆盖，PATCH 同步推送给同机 Go 伴生。
        _patch_settings(client, host, {"control_max_width": 640, "control_quality": 45})
        pushed = _recv_config(go_ws)
        assert pushed["control_max_width"] == 640
        assert pushed["control_quality"] == 45


def test_control_go_version_and_transport_gates(client) -> None:
    """Go 0.3.32 或 HTTP 载体都不声明 control，能力位 false，授权回退 Python。"""

    host = "OBS-CTL-OLD"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.32")
    go_token = _enroll(client, go, version="0.3.32", extra={"agent_impl": "go", "host_uid": host})

    with (
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws,
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws,
    ):
        host_ws.send_json(_hello(host, version="0.3.32"))
        assert host_ws.receive_json()["t"] == "welcome"
        go_ws.send_json(_hello(go, version="0.3.32"))
        assert go_ws.receive_json()["t"] == "welcome"

        detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client)).json()["data"]["device"]
        caps = detail["presence"]["capabilities"]
        assert caps["control"] is False and caps["control_input"] is False

        _patch_settings(client, host, {"go_features": "control"})
        grant = client.post(
            f"/api/v1/devices/{host}/control",
            json={"confirm": True, "ttl_s": 60},
            headers=_admin(client),
        )
        assert grant.status_code == 200, grant.text
        from observatory.console.control import SESSIONS

        resolved = SESSIONS.get(grant.json()["data"]["token"])
        assert resolved is not None and resolved.agent_device_id == _device_id(client, host)

    # HTTP 载体的 0.3.33 Go 也不具备 control 能力（二进制控制帧只能走 WS）。
    host2 = "OBS-CTL-HTTP"
    go2 = host2 + "-G"
    host2_token = _enroll(client, host2, version="0.3.33")
    go2_token = _enroll(client, go2, version="0.3.33", extra={"agent_impl": "go", "host_uid": host2})
    assert _link_probe(client, host2_token).status_code == 200
    assert _link_probe(client, go2_token).status_code == 200
    detail2 = client.get(f"/api/v1/devices/{go2}", headers=_admin(client)).json()["data"]["device"]
    assert detail2["presence"]["capabilities"]["control"] is False


def test_input_only_control_routes_to_go_when_capture_blocked(client) -> None:
    """锁屏/安全桌面采屏受阻：画面控制降级，但仅输入解锁仍可折叠并路由到 Go。

    回归：主机卡片折叠 Go 能力时把 control_input 绑定在 control 为真之下，
    导致采屏 blocked 时 UI/授权都以为触控板模式不可用；且授权解析只按
    control 能力找执行者，video=false 时也回退到已离线的 Python 主机行。
    """

    host = "OBS-CTL-BLOCKED"
    go = host + "-G"
    _enroll(client, host, version="0.3.57")
    go_token = _enroll(client, go, version="0.3.57", extra={"agent_impl": "go", "host_uid": host})
    go_id = _device_id(client, go)

    with client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws:
        go_ws.send_json(
            _hello(
                go,
                version="0.3.57",
                capture={
                    "state": "blocked",
                    "reason": "采屏失败：GDI BitBlt 失败（GetLastError=5）",
                    "sessions": 1,
                    "workers": ["2"],
                    "session_state": "SECURE_DESKTOP",
                    "desktop": "Winlogon",
                    "backend": "gdi",
                    "session_id": 2,
                    "error_kind": "secure_desktop",
                },
            )
        )
        assert go_ws.receive_json()["t"] == "welcome"

        go_detail = None
        for _ in range(40):
            go_detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client)).json()["data"]["device"]
            capture = go_detail["presence"].get("capture") or {}
            if capture.get("state") == "blocked":
                break
            time.sleep(0.05)
        assert go_detail is not None
        go_caps = go_detail["presence"]["capabilities"]
        assert go_caps["control"] is False
        assert go_caps["control_input"] is True, "采屏受阻不影响仅输入能力"

        host_detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        host_caps = host_detail["presence"]["capabilities"]
        assert host_caps["control"] is False
        assert host_caps["control_input"] is True, "主机卡片必须折叠 Go 的仅输入能力"

        video = client.post(
            f"/api/v1/devices/{host}/control",
            json={"confirm": True, "ttl_s": 60},
            headers=_admin(client),
        )
        assert video.status_code in (400, 422), video.text

        pad = client.post(
            f"/api/v1/devices/{host}/control",
            json={"confirm": True, "ttl_s": 60, "video": False},
            headers=_admin(client),
        )
        assert pad.status_code == 200, pad.text
        from observatory.console.control import SESSIONS

        grant = SESSIONS.get(pad.json()["data"]["token"])
        assert grant is not None
        assert grant.video is False
        assert grant.agent_device_id == go_id, "仅输入授权应路由到 Go 伴生行"


def test_control_respects_host_control_enabled_switch(client) -> None:
    host = "OBS-CTL-OFF"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.33")
    go_token = _enroll(client, go, version="0.3.33", extra={"agent_impl": "go", "host_uid": host})
    with (
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws,
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws,
    ):
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        go_ws.send_json(_hello(go))
        assert go_ws.receive_json()["t"] == "welcome"
        _patch_settings(client, host, {"go_features": "control", "control_enabled": False})
        response = client.post(
            f"/api/v1/devices/{host}/control",
            json={"confirm": True, "ttl_s": 60},
            headers=_admin(client),
        )
        assert response.status_code in (400, 422), response.text
        assert "实时控制已被禁用" in response.json().get("message", "")
        detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        assert detail["presence"]["capabilities"]["control"] is False


def _ws_event(kind: str, body: dict) -> dict:
    return {
        "v": 3,
        "id": f"ev-{kind}-{time.time_ns()}",
        "t": kind,
        "ts_ms": int(time.time() * 1000),
        "body": body,
    }


def _expect_close(viewer, code: int) -> None:
    with pytest.raises(WebSocketDisconnect) as closed:
        while True:
            viewer.receive_json()
    assert closed.value.code == code


def _grant(client, uid: str) -> str:
    response = client.post(
        f"/api/v1/devices/{uid}/control", json={"confirm": True, "ttl_s": 60}, headers=_admin(client)
    )
    assert response.status_code == 200, response.text
    return str(response.json()["data"]["token"])


def test_control_companion_direct_grant_shares_host_lock(client) -> None:
    """直接对 Go 伴生行发的 grant 同样受主机级单 viewer 锁约束。

    伴生行直连的 grant 以前只按自己的 device_id 匹配，主机行随后的 grant 抢占
    不到它——同一台桌面会出现两路画面、两个输入注入源。
    """

    host = "OBS-CTL-DIRECT"
    go = host + "-G"
    host_token = _enroll(client, host)
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host})
    host_id = _device_id(client, host)
    go_id = _device_id(client, go)
    from observatory.console.control import SESSIONS

    with (
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws,
        client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws,
    ):
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        go_ws.send_json(_hello(go))
        assert go_ws.receive_json()["t"] == "welcome"

        token_go = _grant(client, go)
        direct = SESSIONS.get(token_go)
        assert direct is not None and direct.device_id == go_id and direct.agent_device_id == go_id
        assert direct.lock_ids == {host_id, go_id}, "锁的锚点必须是整台主机（两行都在内）"

        seen: set[str] = set()
        with client.websocket_connect(f"/api/v1/devices/{go}/control?token={token_go}") as viewer_go:
            assert viewer_go.receive_json()["type"] == "ready"
            assert _recv_control(go_ws, "start", token=token_go, seen=seen)["body"]["session"] == token_go

            # 主机行的新 grant 必须抢占伴生行直连的旧会话。
            token_host = _grant(client, host)
            assert _recv_control(go_ws, "stop", token=token_go, seen=seen)["body"]["session"] == token_go
            _expect_close(viewer_go, 4410)
            assert SESSIONS.get(token_go) is None

            with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token_host}") as viewer_host:
                assert viewer_host.receive_json()["type"] == "ready"
                assert _recv_control(host_ws, "start", token=token_host)["body"]["session"] == token_host

                # 反向同理：经伴生行撤销也能命中主机行的 grant。
                _patch_settings(client, go, {"control_enabled": False})
                assert _recv_control(host_ws, "stop", token=token_host)["body"]["session"] == token_host
                _expect_close(viewer_host, 4410)


def test_control_disabled_ends_active_session(client) -> None:
    """管理员关闭实时控制：进行中的会话立即结束，而不是跑到 TTL。"""

    host = "OBS-CTL-DISABLE"
    host_token = _enroll(client, host)
    with client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws:
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        token = _grant(client, host)
        with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token}") as viewer:
            assert viewer.receive_json()["type"] == "ready"
            assert _recv_control(host_ws, "start", token=token)["body"]["session"] == token

            _patch_settings(client, host, {"control_enabled": False})
            assert _recv_control(host_ws, "stop", token=token)["body"]["session"] == token
            _expect_close(viewer, 4410)


def test_agent_reported_control_end_closes_viewer(client) -> None:
    """受控端自己上报控制结束（helper 退出/本地租约到期）：观看端立即收到 4411。"""

    host = "OBS-CTL-AGENTEND"
    host_token = _enroll(client, host)
    from observatory.console.control import SESSIONS

    with client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws:
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        token = _grant(client, host)
        with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token}") as viewer:
            assert viewer.receive_json()["type"] == "ready"
            assert _recv_control(host_ws, "start", token=token)["body"]["session"] == token

            host_ws.send_json(
                _ws_event("event", {"event": "control_ended", "data": {"reason": "helper_exited", "session": token}})
            )
            _expect_close(viewer, 4411)
            assert SESSIONS.get(token) is None

        # 别的设备/别的令牌不能借事件通道结束他人的控制会话。
        other_token = _grant(client, host)
        with client.websocket_connect(f"/api/v1/devices/{host}/control?token={other_token}") as viewer:
            assert viewer.receive_json()["type"] == "ready"
            assert _recv_control(host_ws, "start", token=other_token)["body"]["session"] == other_token
            host_ws.send_json(
                _ws_event("event", {"event": "control_ended", "data": {"reason": "x", "session": "not-a-session"}})
            )
            host_ws.send_json(_ws_event("pong", {"device_time_ms": int(time.time() * 1000)}))
            # 观看端仍然活着：下一条消息不是关闭帧。
            viewer.send_json({"type": "ping"})
            assert viewer.receive_json()["type"] == "pong"
            assert SESSIONS.get(other_token) is not None


def test_control_host_on_poll_go_on_ws(client) -> None:
    """主机 Python 链路降级为轮询、Go 伴生仍是 WS 且接管 control 的场景。

    主机卡片的 transport 必须如实保持 poll（设备墙"仅轮询"/徽标不能失真），
    控制可用性由 control_transport=ws 表达，grant 路由到 Go 伴生。
    """

    host = "OBS-CTL-POLLHOST"
    go = host + "-G"
    host_token = _enroll(client, host)
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host})
    go_id = _device_id(client, go)
    assert _link_probe(client, host_token).status_code == 200
    _patch_settings(client, host, {"go_features": "control"})

    with client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws:
        go_ws.send_json(_hello(go))
        assert go_ws.receive_json()["t"] == "welcome"

        detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        assert detail["presence"]["transport"] == "poll"
        assert detail["presence"]["control_transport"] == "ws"
        assert detail["presence"]["capabilities"]["control"] is True
        # Go 伴生自身不携带 control_transport（它就是执行者，transport 已足够）。
        go_detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client)).json()["data"]["device"]
        assert "control_transport" not in go_detail["presence"]

        token = _grant(client, host)
        from observatory.console.control import SESSIONS

        grant = SESSIONS.get(token)
        assert grant is not None and grant.agent_device_id == go_id
        with client.websocket_connect(f"/api/v1/devices/{host}/control?token={token}") as viewer:
            assert viewer.receive_json()["type"] == "ready"
            assert _recv_control(go_ws, "start", token=token)["body"]["session"] == token

        # Go 伴生掉线后不再折叠：control_transport 消失，控制能力回到主机自身的
        # 判定（轮询链路不可控制）。
        go_ws.close()
        time.sleep(0.2)
        detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        assert detail["presence"]["transport"] == "poll"
        assert detail["presence"].get("control_transport") not in ("ws",)
        assert detail["presence"]["capabilities"]["control"] is False


def test_old_go_companion_does_not_overwrite_host_control_transport(client) -> None:
    """go_features=control 但 Go 旧版不支持时，执行者仍是 Python：不能折叠 Go 载体。"""

    host = "OBS-CTL-OLDGO"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.33")
    go_token = _enroll(client, go, version="0.3.32", extra={"agent_impl": "go", "host_uid": host})
    assert _link_probe(client, go_token).status_code == 200  # Go 在线但为旧版（轮询载体）
    _patch_settings(client, host, {"go_features": "control"})

    with client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": host_token}) as host_ws:
        host_ws.send_json(_hello(host))
        assert host_ws.receive_json()["t"] == "welcome"
        detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        assert detail["presence"]["transport"] == "ws"
        assert detail["presence"]["capabilities"]["control"] is True
        # Go 0.3.32 不声明 control 能力，实际路由回退 Python 主机（WS）：
        # control_transport 不能折成 Go 的 poll，否则前端会误判实时控制不可用。
        assert "control_transport" not in detail["presence"]
