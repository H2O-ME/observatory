"""Go/Python 功能归属切换（防打架）：每主机每功能唯一执行者。

锁定三条硬规则：
1. 默认 ``go_features`` 为空 → 所有命令留在 Python 主机行；
2. 显式切换且 Go 伴生在线、能力位声明支持 → 命令只落 Go 伴生行、只下发一次；
3. 预下发回退：Go 离线或能力位为 false（如阶段 1 的 files）→ 留在 Python；
   救回：清空 ``go_features`` 后后续请求立即回 Python。
"""

from __future__ import annotations

import sqlite3
import time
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