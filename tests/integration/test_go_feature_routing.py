"""Go/Python 功能归属切换（防打架）：每主机每功能唯一执行者。

锁定三条硬规则：
1. 默认 ``go_features`` 为空 → 所有命令留在 Python 主机行；
2. 显式切换且 Go 伴生在线、能力位声明支持 → 命令只落 Go 伴生行、只下发一次；
3. 预下发回退：Go 离线或能力位为 false（如阶段 1 的 files）→ 留在 Python；
   救回：清空 ``go_features`` 后后续请求立即回 Python。
"""

from __future__ import annotations

import hashlib
import io
import sqlite3
import time
import zipfile
from pathlib import Path

import pytest

pytestmark = pytest.mark.integration


@pytest.fixture(scope="module")
def client(tmp_path_factory):
    from tests.helpers import running_app

    with running_app(tmp_path_factory.mktemp("go-route")) as running:
        yield running


def _dir_of(client) -> Path:
    return Path(client.app.state.settings.data_dir)


def _sql(client, statement: str, params: tuple = ()):
    connection = sqlite3.connect(_dir_of(client) / "observatory.db")
    try:
        rows = connection.execute(statement, params).fetchall()
        connection.commit()
        return rows
    finally:
        connection.close()


def _admin(client) -> dict[str, str]:
    from tests.helpers import TEST_ADMIN_PASSWORD

    response = client.post("/api/v1/auth/login", json={"password": TEST_ADMIN_PASSWORD})
    assert response.status_code == 200, response.text
    return {"Authorization": f"Bearer {response.json()['data']['token']}"}


def _enroll(client, uid: str, *, extra: dict | None = None, version: str = "0.3.30") -> str:
    payload: dict = {
        "uid": uid,
        "hostname": "route-host",
        "os_name": "Windows",
        "os_version": "11",
        "arch": "AMD64",
        "agent_version": version,
    }
    payload.update(extra or {})
    response = client.post("/api/v1/agent/enroll", json=payload)
    assert response.status_code == 200, response.text
    return str(response.json()["token"])


def _link_probe(client, token: str):
    """带一条 event 上行，避免空批次长轮询挂起；响应 items 带回下行信封。"""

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


def _exec(client, uid: str, command: str) -> dict:
    response = client.post(
        f"/api/v1/devices/{uid}/commands",
        json={"type": "exec", "confirm": True, "payload": {"command": command, "timeout_s": 30}},
        headers=_admin(client),
    )
    assert response.status_code == 200, response.text
    return dict(response.json()["data"])


def _exactly_one_device(client, command_id: str) -> str:
    rows = _sql(client, "SELECT device_uid FROM commands WHERE id = ?", (command_id,))
    assert len(rows) == 1, f"同一命令必须只有一个归属行，实际 {rows}"
    return str(rows[0][0])


def test_exec_switch_to_go_and_rescue_back_to_python(client) -> None:
    host = "OBS-ROUTE-EXEC"
    go = host + "-G"
    host_token = _enroll(client, host)
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host})
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200

    # 默认（未切换）：exec 留在 Python 主机行。
    default_cmd = _exec(client, host, "echo python")
    assert _exactly_one_device(client, default_cmd["id"]) == host

    # 灰度切换 exec 到 Go 伴生。
    _patch_settings(client, host, {"go_features": "exec"})
    assert _link_probe(client, go_token).status_code == 200
    go_cmd = _exec(client, host, "echo go")
    assert _exactly_one_device(client, go_cmd["id"]) == go, "切换后命令必须只落 Go 伴生行"

    # 下行信封只出现在 Go 会话；Python 会话收不到副本（不双发）。
    go_items = _link_probe(client, go_token).json().get("items") or []
    assert any(
        item.get("t") == "command" and (item.get("body") or {}).get("command_id") == go_cmd["id"]
        for item in go_items
    ), "命令必须下发给 Go 会话"
    host_items = _link_probe(client, host_token).json().get("items") or []
    assert all(
        (item.get("body") or {}).get("command_id") != go_cmd["id"] for item in host_items
    ), "Python 会话不得收到同一命令"

    # 主机 uid 的命令详情/列表依然能查到这个 Go 执行的命令。
    detail = client.get(f"/api/v1/devices/{host}/commands/{go_cmd['id']}", headers=_admin(client))
    assert detail.status_code == 200, detail.text
    assert detail.json()["data"]["id"] == go_cmd["id"]
    listing = client.get(f"/api/v1/devices/{host}/commands", headers=_admin(client))
    assert listing.status_code == 200, listing.text
    ids = {item["id"] for item in listing.json()["data"]["commands"]}
    assert {default_cmd["id"], go_cmd["id"]} <= ids

    # 一键救回：清空 go_features，后续命令立即回 Python。
    _patch_settings(client, host, {"go_features": ""})
    assert _link_probe(client, host_token).status_code == 200
    rescue_cmd = _exec(client, host, "echo rescue")
    assert _exactly_one_device(client, rescue_cmd["id"]) == host


def test_go_install_exec_is_executed_by_go_without_python_host(client) -> None:
    """exec 已切给 Go 时，Go 安装脚本同样由 Go 执行（未来全面 Go 不依赖 Python 行）。

    安全性由 install.ps1 的两段式自升级保证：stage1 返回回执，stage2 由 WMI
    独立进程在回执落盘后再停服替换，不会触发 pending 命令重放死循环。
    """

    host = "OBS-ROUTE-INSTALL-GO"
    go = host + "-G"
    host_token = _enroll(client, host)
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host})
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200
    _patch_settings(client, host, {"go_features": "exec"})
    install = _exec(
        client,
        host,
        'powershell -NoProfile -ExecutionPolicy Bypass -Command "irm https://console.example/api/v1/public/go-agent/install.ps1 | iex"',
    )
    assert _exactly_one_device(client, install["id"]) == go


def test_go_offline_and_capability_gate_fall_back_to_python(client) -> None:
    host = "OBS-ROUTE-FALLBACK"
    go = host + "-G"
    host_token = _enroll(client, host)
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host})
    assert _link_probe(client, host_token).status_code == 200
    _patch_settings(client, host, {"go_features": "exec,files"})

    # Go 尚未上线（无会话/离线）：预下发回退 Python，不会投进黑洞。
    offline_cmd = _exec(client, host, "echo offline")
    assert _exactly_one_device(client, offline_cmd["id"]) == host

    # Go 在线但阶段 1 files 能力位为 false：files 仍留在 Python。
    assert _link_probe(client, go_token).status_code == 200
    files_resp = client.post(
        f"/api/v1/devices/{host}/commands",
        json={"type": "files", "payload": {"op": "list", "path": "C:\\"}},
        headers=_admin(client),
    )
    assert files_resp.status_code == 200, files_resp.text
    files_id = files_resp.json()["data"]["id"]
    assert _exactly_one_device(client, files_id) == host

    # 同一列表里已具备能力的 exec 独立走 Go —— 按功能逐项判定，互不影响。
    assert _link_probe(client, go_token).status_code == 200
    go_cmd = _exec(client, host, "echo go")
    assert _exactly_one_device(client, go_cmd["id"]) == go


def test_files_capability_and_routing_require_go_0_3_31(client) -> None:
    """Go ≥0.3.31 才声明 files 能力并可接管；旧版 Go 即使勾选也不路由。"""

    host = "OBS-ROUTE-FILES31"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.31")
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host}, version="0.3.31")
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200

    detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client))
    assert detail.status_code == 200, detail.text
    capabilities = detail.json()["data"]["device"]["presence"]["capabilities"]
    assert capabilities["files"] is True, "Go 0.3.31 应声明 files 能力"

    _patch_settings(client, host, {"go_features": "files"})
    resp = client.post(
        f"/api/v1/devices/{host}/commands",
        json={"type": "files", "payload": {"op": "list", "path": "C:\\"}},
        headers=_admin(client),
    )
    assert resp.status_code == 200, resp.text
    assert _exactly_one_device(client, resp.json()["data"]["id"]) == go

    # 旧版 Go（0.3.29）即使勾选 exec 也不得路由（不消费服务端配置会直接 UNSUPPORTED）。
    old_host = "OBS-ROUTE-OLD29"
    old_go = old_host + "-G"
    old_host_token = _enroll(client, old_host, version="0.3.29")
    old_go_token = _enroll(client, old_go, extra={"agent_impl": "go", "host_uid": old_host}, version="0.3.29")
    assert _link_probe(client, old_host_token).status_code == 200
    assert _link_probe(client, old_go_token).status_code == 200
    _patch_settings(client, old_host, {"go_features": "exec"})
    old_cmd = _exec(client, old_host, "echo old")
    assert _exactly_one_device(client, old_cmd["id"]) == old_host

def _device_id(client, uid: str) -> int:
    rows = _sql(client, "SELECT id FROM devices WHERE uid = ?", (uid,))
    assert len(rows) == 1, f"设备行缺失: {uid}"
    return int(rows[0][0])


def _session_config(client, uid: str) -> dict:
    session = client.app.state.links.get(_device_id(client, uid))
    assert session is not None, f"设备没有活会话: {uid}"
    return dict(session.agent_config)


def _jpeg_bytes() -> bytes:
    from io import BytesIO  # noqa: PLC0415

    from PIL import Image  # noqa: PLC0415

    buffer = BytesIO()
    Image.new("RGB", (32, 24), (12, 34, 56)).save(buffer, format="JPEG", quality=80)
    return buffer.getvalue()


def test_go_screenshot_timeline_capability_and_routing_require_0_3_32(client) -> None:
    host = "OBS-ROUTE-SHOT32"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.32")
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host}, version="0.3.32")
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200

    detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client))
    assert detail.status_code == 200, detail.text
    capabilities = detail.json()["data"]["device"]["presence"]["capabilities"]
    assert capabilities["screenshot"] is True
    assert capabilities["timeline"] is True

    _patch_settings(client, host, {"go_features": "screenshot"})
    resp = client.post(
        f"/api/v1/devices/{host}/commands",
        json={"type": "screenshot", "payload": {}},
        headers=_admin(client),
    )
    assert resp.status_code == 200, resp.text
    assert _exactly_one_device(client, resp.json()["data"]["id"]) == go

    # 旧版 Go 0.3.31 不声明 screenshot/timeline，也不得被路由。
    old_host = "OBS-ROUTE-SHOT31"
    old_go = old_host + "-G"
    old_host_token = _enroll(client, old_host, version="0.3.31")
    old_go_token = _enroll(client, old_go, extra={"agent_impl": "go", "host_uid": old_host}, version="0.3.31")
    assert _link_probe(client, old_host_token).status_code == 200
    assert _link_probe(client, old_go_token).status_code == 200
    old_detail = client.get(f"/api/v1/devices/{old_go}", headers=_admin(client))
    old_caps = old_detail.json()["data"]["device"]["presence"]["capabilities"]
    assert old_caps["screenshot"] is False
    assert old_caps["timeline"] is False
    _patch_settings(client, old_host, {"go_features": "screenshot,timeline"})
    old_resp = client.post(
        f"/api/v1/devices/{old_host}/commands",
        json={"type": "screenshot", "payload": {}},
        headers=_admin(client),
    )
    assert old_resp.status_code == 200, old_resp.text
    assert _exactly_one_device(client, old_resp.json()["data"]["id"]) == old_host


def _upload_package(client, filename: str, *, exe_bytes: bytes, version: str) -> str:
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w") as archive:
        archive.writestr("observatory-agent.exe", exe_bytes)
        archive.writestr("VERSION", version)
    data = buffer.getvalue()
    response = client.post(
        "/api/v1/updates/agent",
        files={"file": (filename, data, "application/zip")},
        headers=_admin(client),
    )
    assert response.status_code == 200, response.text
    return hashlib.sha256(data).hexdigest()


def test_go_update_and_uninstall_capabilities_and_routing_require_0_3_37(client) -> None:
    """Go 0.3.37 起 update/uninstall 可归属；旧版 Go 0.3.36 能力位仍为 false。"""

    go_sha = _upload_package(
        client, "observatory-goagent-0.3.38.zip", exe_bytes=b"go-agent-0.3.38", version="0.3.38"
    )
    py_sha = _upload_package(
        client, "observatory-agent-0.3.38.zip", exe_bytes=b"py-agent-0.3.38", version="0.3.38"
    )

    host = "OBS-ROUTE-UPD37"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.37")
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host}, version="0.3.37")
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200

    # 灰度名单按主机 uid 配置（生产形态）：Go 伴生 uid 带 -G，能力位与路由
    # 必须跟同机主机行一起被放行，不能因后缀不在名单里回退到 Python。
    rollout = client.patch(
        "/api/v1/settings",
        json={"values": {"update_rollout_uids": host}},
        headers=_admin(client),
    )
    assert rollout.status_code == 200, rollout.text

    go_detail = client.get(f"/api/v1/devices/{go}", headers=_admin(client)).json()["data"]["device"]
    go_caps = go_detail["presence"]["capabilities"]
    assert go_caps["update"] is True, "Go 0.3.37 + 新 Go 包应声明 update 能力"
    assert go_caps["uninstall"] is True

    _patch_settings(client, host, {"go_features": "update,uninstall"})
    host_detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
    go_summary = host_detail["go"]
    assert go_summary["owned"] == ["uninstall", "update"]
    assert go_summary["features"]["update"] is True
    assert go_summary["features"]["uninstall"] is True
    # 主机卡片折叠显示 Go 的 update 能力（执行者是 Go）；Python 行自己的能力
    # 由 presence 单元用例与 offer 用例锁定为 false。
    assert host_detail["presence"]["capabilities"]["update"] is True

    # update 命令归属 Go 行，并匹配 Go 包线：用 Python 包的 sha 会被拒绝。
    update_body = {
        "type": "update",
        "payload": {"version": "0.3.38", "sha256": go_sha},
    }
    resp = client.post(f"/api/v1/devices/{host}/commands", json=update_body, headers=_admin(client))
    assert resp.status_code == 200, resp.text
    assert _exactly_one_device(client, resp.json()["data"]["id"]) == go

    wrong = client.post(
        f"/api/v1/devices/{host}/commands",
        json={"type": "update", "payload": {"version": "0.3.38", "sha256": py_sha}},
        headers=_admin(client),
    )
    assert wrong.status_code == 422, wrong.text

    # uninstall 端点同样按归属路由到 Go 伴生行。
    uninstall = client.post(
        f"/api/v1/devices/{host}/uninstall",
        json={"confirm": True},
        headers=_admin(client),
    )
    assert uninstall.status_code == 200, uninstall.text
    command_id = uninstall.json()["data"]["command_id"]
    assert _exactly_one_device(client, command_id) == go

    # 清空灰度名单，避免影响同模块后续用例。
    cleared = client.patch(
        "/api/v1/settings",
        json={"values": {"update_rollout_uids": ""}},
        headers=_admin(client),
    )
    assert cleared.status_code == 200, cleared.text

    # 旧 Go 0.3.36：能力位 false，归属面板 readiness 为 false，不路由。
    old_host = "OBS-ROUTE-UPD36"
    old_go = old_host + "-G"
    old_host_token = _enroll(client, old_host, version="0.3.36")
    old_go_token = _enroll(
        client, old_go, extra={"agent_impl": "go", "host_uid": old_host}, version="0.3.36"
    )
    assert _link_probe(client, old_host_token).status_code == 200
    assert _link_probe(client, old_go_token).status_code == 200
    old_detail = client.get(f"/api/v1/devices/{old_go}", headers=_admin(client)).json()["data"]["device"]
    assert old_detail["presence"]["capabilities"]["update"] is False
    assert old_detail["presence"]["capabilities"]["uninstall"] is False
    _patch_settings(client, old_host, {"go_features": "update,uninstall"})
    old_summary = client.get(f"/api/v1/devices/{old_host}", headers=_admin(client)).json()["data"]["device"]["go"]
    assert old_summary["features"]["update"] is False
    assert old_summary["features"]["uninstall"] is False


def test_capture_ownership_handoff_between_python_and_go(client) -> None:
    """timeline 归属 Go 时：Python 停采、Go 开采；清空立即反向救回。"""

    host = "OBS-ROUTE-CAPTURE"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.32")
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host}, version="0.3.32")
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200

    # 默认：周期采屏归 Python；Go 默认不采（避免两版同时抓屏）。
    assert _session_config(client, host)["capture_enabled"] is True
    assert _session_config(client, go)["capture_enabled"] is False

    _patch_settings(client, host, {"go_features": "timeline"})
    assert _session_config(client, host)["capture_enabled"] is False, "切换后 Python 必须停采"
    assert _session_config(client, go)["capture_enabled"] is True, "切换后 Go 必须开采"
    # 用户设置本身不被篡改（设备设置页仍显示用户开关原值）。
    payload = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
    assert payload["settings"]["capture_enabled"] is True
    assert payload["go"]["uid"] == go

    # 一键救回：清空 go_features → Python 恢复采集、Go 停止。
    _patch_settings(client, host, {"go_features": ""})
    assert _session_config(client, host)["capture_enabled"] is True
    assert _session_config(client, go)["capture_enabled"] is False


def test_capture_ownership_respects_user_capture_enabled_switch(client) -> None:
    host = "OBS-ROUTE-CAPOFF"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.32")
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host}, version="0.3.32")
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200
    _patch_settings(client, host, {"capture_enabled": False, "go_features": "timeline"})
    assert _session_config(client, host)["capture_enabled"] is False
    assert _session_config(client, go)["capture_enabled"] is False, "主机采集总开关关闭时 Go 也不得采"


def test_go_frames_fold_into_host_card(client) -> None:
    """Go 伴生上传的帧在主机卡片的 latest/frames/timeline/下载/清空里可见。"""

    host = "OBS-ROUTE-FRAMES"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.32")
    go_token = _enroll(client, go, extra={"agent_impl": "go", "host_uid": host}, version="0.3.32")
    assert _link_probe(client, host_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200
    _patch_settings(client, host, {"go_features": "timeline"})

    now_ms = int(time.time() * 1000)
    upload = client.post(
        "/api/v1/agent/frames",
        params={"device_ts_ms": now_ms, "kind": "screen"},
        headers={"X-Device-Token": go_token, "X-Frame-Id": "go-frame-fold-1"},
        content=_jpeg_bytes(),
    )
    assert upload.status_code == 200, upload.text
    frame_id = int(upload.json()["frame_id"])

    latest = client.get(f"/api/v1/devices/{host}/frames/latest", headers=_admin(client))
    assert latest.status_code == 200, latest.text
    assert latest.json()["data"]["frame"]["id"] == frame_id

    listing = client.get(f"/api/v1/devices/{host}/frames", headers=_admin(client))
    assert listing.status_code == 200, listing.text
    assert frame_id in {item["id"] for item in listing.json()["data"]["frames"]}

    timeline = client.get(
        f"/api/v1/devices/{host}/timeline",
        params={"from_ms": now_ms - 60_000, "to_ms": now_ms + 60_000},
        headers=_admin(client),
    )
    assert timeline.status_code == 200, timeline.text
    assert timeline.json()["data"]["total_frames"] == 1

    content = client.get(
        f"/api/v1/devices/{host}/frames/{frame_id}",
        params={"variant": "full"},
        headers=_admin(client),
    )
    assert content.status_code == 200, content.text

    # 设备列表的 latest_frame_id 也折叠到主机卡片。
    devices = client.get("/api/v1/devices", headers=_admin(client)).json()["data"]["devices"]
    row = next(item for item in devices if item["uid"] == host)
    assert row["latest_frame_id"] == frame_id

    # 主机清空画面时连伴生帧一起清掉，避免时间线"清了还在"。
    purged = client.delete(f"/api/v1/devices/{host}/frames", headers=_admin(client))
    assert purged.status_code == 200, purged.text
    assert purged.json()["data"]["deleted"] == 1
    empty = client.get(f"/api/v1/devices/{host}/frames/latest", headers=_admin(client))
    assert empty.json()["data"]["frame"] is None


def test_go_auto_failover_when_python_host_offline_or_uninstalled(client) -> None:
    """纯 Go 接管场景（Python 停服/卸载，Go 在线）：

    - 主机卡片仍只有一张、按 Go 显示在线且合并 capabilities/sysinfo/version；
    - files 能力折叠为 true（修「文件管理不可用」），sysinfo/log_tail/restart_agent 等
      生命周期命令自动路由到 Go；
    - 即使 go_features 为空，Python 离线时也自动回退到在线的 Go 执行；
    - 直接访问 -G 详情仍返回 Go 行自己的 identity。
    """

    host = "OBS-FAILOVER-HOST"
    go = host + "-G"
    host_token = _enroll(client, host, version="0.3.51")
    go_token = _enroll(
        client, go, version="0.3.53", extra={"agent_impl": "go", "host_uid": host}
    )
    assert _link_probe(client, host_token).status_code == 200

    # Python 链路断开且 DB last_seen 过期 → offline（_link_probe 在注册表里留有 HTTP 会话，
    # 仅改 DB 不会过期 session_last，必须显式 unregister），Go 建立 WS 在线会话。
    import time as _time

    async def _drop_python_session() -> None:
        await client.app.state.links.unregister(_device_id_for_uid(client, host))

    client.portal.call(_drop_python_session)
    _sql(client, "UPDATE devices SET last_seen_ms=? WHERE uid=?", (1, host))
    go_id = _device_id_for_uid(client, go)
    host_id = _device_id_for_uid(client, host)

    with client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": go_token}) as go_ws:
        go_ws.send_json(
            {
                "v": 3,
                "id": f"hello-{go}",
                "t": "hello",
                "ts_ms": int(_time.time() * 1000),
                "body": {
                    "agent_version": "0.3.53",
                    "protocol": 3,
                    "boot_id": "boot-go-failover",
                    "device_uid": go,
                    "host_uid": host,
                    "agent_impl": "go",
                    "last_ack_id": "",
                    "device_time_ms": int(_time.time() * 1000),
                    "sysinfo": {"cpu_percent": 7.0, "mem_percent": 41.0, "cpu_model": "GoCPU"},
                },
            }
        )
        assert go_ws.receive_json()["t"] == "welcome"

        detail = client.get(f"/api/v1/devices/{host}", headers=_admin(client)).json()["data"]["device"]
        assert detail["presence"]["state"] == "online", detail["presence"]
        assert detail["presence"]["python_offline"] is True
        assert detail["agent_version"] == "0.3.53"
        caps = detail["presence"]["capabilities"]
        for key in ("files", "screenshot", "control", "uninstall"):
            assert caps[key] is True, f"Go 在线接管时 {key} 必须为 true: {caps}"
        assert detail["sysinfo"]["cpu_model"] == "GoCPU"
        assert float(detail["sysinfo"]["cpu_percent"]) == 7.0

        # 归属为空也自动 failover 到 Go（生命周期命令同样走 Go）。
        for ctype, payload in (
            ("exec", {"command": "whoami", "timeout_s": 15}),
            ("sysinfo", {}),
            ("log_tail", {"lines": 20}),
            ("restart_agent", {}),
        ):
            r = client.post(
                f"/api/v1/devices/{host}/commands",
                json={"type": ctype, "confirm": True, "payload": payload},
                headers=_admin(client),
            )
            assert r.status_code == 200, f"{ctype}: {r.text}"
            cid = r.json()["data"]["id"]
            assert _exactly_one_device(client, cid) == go, f"{ctype} 应路由到 Go"

        # 文件管理 API 可达性闸门通过并路由到 Go 会话。
        files_resp = client.post(
            f"/api/v1/devices/{host}/files/op",
            json={"op": "drives"},
            headers=_admin(client),
        )
        # WS 会话非真机，命令在 outbox 内等待回执导致 timeout；只要不是「能力位 false / 无活动链路」即通过路由验证。
        assert files_resp.status_code in (200, 504), files_resp.text
        assert "设备当前没有活动链路" not in files_resp.text
        assert "不可操作" not in files_resp.text

        # 列表页仍只保留一张主机卡，Go 行不单独冒出来。
        listed = client.get("/api/v1/devices", headers=_admin(client)).json()["data"]["devices"]
        uids = [d["uid"] for d in listed if d["uid"] in (host, go)]
        assert uids == [host]
        card = next(d for d in listed if d["uid"] == host)
        assert card["presence"]["state"] == "online"
        assert card["presence"]["capabilities"]["files"] is True

        # 直接访问 -G 仍返回它自己的 agent_impl=go 详情。
        go_direct = client.get(f"/api/v1/devices/{go}", headers=_admin(client)).json()["data"]["device"]
        assert go_direct["agent_impl"] == "go"
        assert go_direct["uid"] == go

    assert go_id != host_id


def _device_id_for_uid(client, uid: str) -> int:
    rows = _sql(client, "SELECT id FROM devices WHERE uid=?", (uid,))
    assert rows, f"device {uid} missing"
    return int(rows[0][0])
