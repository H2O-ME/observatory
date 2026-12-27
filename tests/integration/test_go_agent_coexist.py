"""Go 受控端短期并存契约：独立设备记录 + 主机卡片 ``go`` 摘要 + 灰度更新门控。

锁定（用户 2026-12 需求：老版本与 Go 版并存、控制台卡片显示 go 标签、互不打架、
灰度发布不全量）：

* Go 版以 ``OBS-<机器12位>-G`` + ``host_uid`` 注册、``agent_impl="go"`` 落库；
  与同机 Python 设备记录各有独立令牌/链路会话，互不顶掉。
* 设备列表把 Go 记录折叠到主机 DTO 的 ``go`` 摘要；无主机记录时 Go 记录单独展示
  （``agent_impl="go"``，卡片同样带 go 标签）。
* Go 阶段 1 能力位全 false（无截图/控制/文件/时间线/更新/卸载），永不收 Python 包 offer。
* 灰度发布：``update_rollout_uids`` 非空时仅名单内设备有 update 能力 / offer / outdated。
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

    with running_app(tmp_path_factory.mktemp("go-coexist")) as running:
        yield running


# ------------------------------------------------------------------ helpers ---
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


def _enroll(client, uid: str, *, token: str = "", extra: dict | None = None, version: str = "0.3.29"):
    payload: dict = {
        "uid": uid,
        "hostname": "coexist-host",
        "os_name": "Windows",
        "os_version": "11",
        "arch": "AMD64",
        "agent_version": version,
    }
    payload.update(extra or {})
    headers = {"X-Device-Token": token} if token else {}
    return client.post("/api/v1/agent/enroll", json=payload, headers=headers)


def _link_probe(client, token: str):
    """带一条 event 上行，避免空批次长轮询挂起。"""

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


def _devices(client) -> dict:
    response = client.get("/api/v1/devices", headers=_admin(client))
    assert response.status_code == 200, response.text
    return response.json()["data"]


def _device_by_uid(client, uid: str) -> dict | None:
    for item in _devices(client)["devices"]:
        if item.get("uid") == uid:
            return item
    return None


# -------------------------------------------------------------------- 用例 ---
def test_go_companion_coexists_with_python_device(client) -> None:
    py_uid = "OBS-COEXIST-HOST"
    go_uid = py_uid + "-G"

    py = _enroll(client, py_uid)
    assert py.status_code == 200, py.text
    py_token = py.json()["token"]
    go = _enroll(client, go_uid, extra={"agent_impl": "go", "host_uid": py_uid})
    assert go.status_code == 200, go.text
    go_token = go.json()["token"]
    assert go_token != py_token, "并存对象必须是两条独立设备记录（各自令牌）"

    # 两枚令牌同时有效：各自独立会话，不会互相顶掉 / 触发轮换打架。
    assert _link_probe(client, py_token).status_code == 200
    assert _link_probe(client, go_token).status_code == 200

    rows = _sql(
        client,
        "SELECT uid, agent_impl, host_uid FROM devices WHERE uid IN (?, ?) ORDER BY uid",
        (go_uid, py_uid),
    )
    assert rows == [(py_uid, "", ""), (go_uid, "go", py_uid)]

    # 列表：主机一张卡；Go 记录折叠进主机的 go 摘要，不单独占卡片。
    payload = _devices(client)
    by_uid = {str(item["uid"]): item for item in payload["devices"]}
    assert py_uid in by_uid
    assert go_uid not in by_uid, "Go 伴生记录不应单独出现在设备墙"
    host = by_uid[py_uid]
    assert host["agent_impl"] == ""
    assert host["go"] is not None
    assert host["go"]["uid"] == go_uid
    assert host["go"]["agent_version"] == "0.3.29"
    assert host["go"]["state"] in ("online", "degraded")

    # Go 记录仍可单独访问（直接详情），阶段 1 能力位必须如实为 false。
    detail = client.get(f"/api/v1/devices/{go_uid}", headers=_admin(client))
    assert detail.status_code == 200, detail.text
    device = detail.json()["data"]["device"]
    assert device["agent_impl"] == "go"
    assert device["host_uid"] == py_uid
    assert device["presence"]["capabilities"] == {
        "control": False,
        "control_input": False,
        "files": False,
        "screenshot": False,
        "timeline": False,
        "update": False,
        "uninstall": False,
    }
    assert device["presence"]["self_update_blocked"]


def test_go_only_device_is_listed_with_impl(client) -> None:
    host_uid = "OBS-COEXIST-GOONLY"
    go_uid = host_uid + "-G"
    # 只有 Go 版（主机上没装 Python 版）→ Go 记录作为普通设备展示。
    assert _enroll(client, go_uid, extra={"agent_impl": "go", "host_uid": host_uid}).status_code == 200
    item = _device_by_uid(client, go_uid)
    assert item is not None
    assert item["agent_impl"] == "go"
    assert item["host_uid"] == host_uid
    assert item["go"] is None
    assert item["presence"]["capabilities"]["screenshot"] is False


def test_python_style_rotation_keeps_go_metadata(client) -> None:
    host_uid = "OBS-COEXIST-ROT"
    go_uid = host_uid + "-G"
    first = _enroll(client, go_uid, extra={"agent_impl": "go", "host_uid": host_uid})
    assert first.status_code == 200, first.text
    token = first.json()["token"]

    # 不带 agent_impl/host_uid 的所有权证明重注册（旧客户端轮换路径）不得清掉标记。
    rotated = _enroll(client, go_uid, token=token)
    assert rotated.status_code == 200, rotated.text
    rows = _sql(client, "SELECT agent_impl, host_uid FROM devices WHERE uid = ?", (go_uid,))
    assert rows == [("go", host_uid)]


def _upload_package(client, version: str) -> None:
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w") as archive:
        archive.writestr("observatory-agent.exe", b"fake-agent-binary")
    response = client.post(
        "/api/v1/updates/agent",
        files={"file": (f"observatory-agent-{version}.zip", buffer.getvalue(), "application/zip")},
        data={"notes": "coexist-canary"},
        headers=_admin(client),
    )
    assert response.status_code == 200, response.text


def _offer_for(client, uid: str):
    async def run():
        from sqlalchemy import select

        from observatory.console.updates import PackageService
        from observatory.core.models import Device

        async with client.app.state.db.sessionmaker() as session:
            device = (await session.execute(select(Device).where(Device.uid == uid))).scalars().first()
            return await PackageService(client.app.state.settings).update_offer(session, device)

    return client.portal.call(run)


def test_update_rollout_canary_and_go_exclusion(client) -> None:
    _upload_package(client, "9.9.9")
    canary_uid = "OBS-ROLLOUT-CANARY"
    other_uid = "OBS-ROLLOUT-OTHER"
    go_host = "OBS-ROLLOUT-GO"
    go_uid = go_host + "-G"

    canary = _enroll(client, canary_uid, version="0.3.0")
    other = _enroll(client, other_uid, version="0.3.0")
    go = _enroll(client, go_uid, version="0.3.26", extra={"agent_impl": "go", "host_uid": go_host})
    assert canary.status_code == other.status_code == go.status_code == 200

    # 名单为空 = 全量（既有行为）：两台 Python 设备都能拿到 offer，Go 永远没有。
    assert _offer_for(client, canary_uid)["version"] == "9.9.9"
    assert _offer_for(client, other_uid)["version"] == "9.9.9"
    assert _offer_for(client, go_uid) is None

    # 设置灰度名单：只有名单内设备拿到 offer。
    response = client.patch(
        "/api/v1/settings",
        json={"values": {"update_rollout_uids": f"{canary_uid}, obs-rollout-lower"}},
        headers=_admin(client),
    )
    assert response.status_code == 200, response.text
    assert _offer_for(client, canary_uid)["version"] == "9.9.9"
    assert _offer_for(client, other_uid) is None, "灰度期间名单外设备不得收到 offer"
    assert _offer_for(client, go_uid) is None

    # update 状态：outdated 只列名单内设备，Go 与名单外设备都不列。
    from tests.helpers import TEST_ADMIN_PASSWORD  # noqa: PLC0415

    status = client.get("/api/v1/updates", headers=_admin(client))
    assert status.status_code == 200, status.text
    data = status.json()["data"]
    assert data["rollout_active"] is True
    assert data["rollout_uids"] == sorted([canary_uid, "OBS-ROLLOUT-LOWER"])
    outdated_uids = {item["uid"] for item in data["outdated"]}
    assert canary_uid in outdated_uids
    assert other_uid not in outdated_uids
    assert go_uid not in outdated_uids

    # presence 能力位同样按灰度门控（在线设备才有 update 能力的前提）。
    assert _link_probe(client, str(canary.json()["token"])).status_code == 200
    assert _link_probe(client, str(other.json()["token"])).status_code == 200
    canary_view = _device_by_uid(client, canary_uid)
    other_view = _device_by_uid(client, other_uid)
    assert canary_view is not None and other_view is not None
    assert canary_view["presence"]["capabilities"]["update"] is True
    assert other_view["presence"]["capabilities"]["update"] is False
    assert canary_view["go"] is None

    # 清空名单 → 恢复全量。
    cleared = client.patch(
        "/api/v1/settings",
        json={"values": {"update_rollout_uids": ""}},
        headers={"Authorization": f"Bearer {client.post('/api/v1/auth/login', json={'password': TEST_ADMIN_PASSWORD}).json()['data']['token']}"},
    )
    assert cleared.status_code == 200, cleared.text
    assert _offer_for(client, other_uid)["version"] == "9.9.9"


def test_go_package_kind_is_manual_only(client) -> None:
    """Go 包走独立 kind/下载线：不进 Python 自动更新，只供 exec 手动部署。"""

    _upload_package(client, "9.9.10")
    py_uid = "OBS-GOPKG-PY"
    py = _enroll(client, py_uid, version="0.3.0")
    assert py.status_code == 200, py.text
    assert _offer_for(client, py_uid)["version"] == "9.9.10"

    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w") as archive:
        archive.writestr("observatory-agent.exe", b"fake-go-agent")
        archive.writestr("VERSION", "9.9.11")
    zip_bytes = buffer.getvalue()
    digest = hashlib.sha256(zip_bytes).hexdigest()
    uploaded = client.post(
        "/api/v1/updates/agent",
        files={"file": ("observatory-goagent-9.9.11.zip", zip_bytes, "application/zip")},
        data={"notes": "go coexist"},
        headers=_admin(client),
    )
    assert uploaded.status_code == 200, uploaded.text
    body = uploaded.json()["data"]
    assert body["kind"] == "goagent"
    assert body["download_url"] == "/api/v1/public/go-agent/9.9.11/package"
    assert body["latest"] is True

    # Python 最新版本线完全不受影响：Go 包版本号更高也不能成为 latest_agent_version。
    updates = client.get("/api/v1/updates", headers=_admin(client)).json()["data"]
    assert updates["latest_agent_version"] == "9.9.10"
    assert all(item["kind"] == "agent" for item in updates["packages"])
    go_info = updates["go_agent"]
    assert go_info["latest_version"] == "9.9.11"
    assert go_info["install_script_url"] == "/api/v1/public/go-agent/install.ps1"
    assert "go-agent/install.ps1" in go_info["install_command"]
    assert [item["version"] for item in go_info["packages"]] == ["9.9.11"]
    assert go_info["packages"][0]["download_url"] == "/api/v1/public/go-agent/9.9.11/package"

    # 下载端点：Go 包可下载、内容/摘要一致；Python 端点不认 Go 包。
    download = client.get("/api/v1/public/go-agent/9.9.11/package")
    assert download.status_code == 200, download.text
    assert download.content == zip_bytes
    assert download.headers.get("x-sha256") == digest
    assert client.get("/api/v1/public/agent/9.9.11/package").status_code == 410
    latest_go = client.get("/api/v1/public/go-agent/latest").json()
    assert latest_go["available"] is True
    assert latest_go["version"] == "9.9.11"
    assert latest_go["sha256"] == digest

    # 手动部署脚本：嵌入版本/sha/线路，只装 ObservatoryAgentGo，不碰 Python 安装器。
    script = client.get("/api/v1/public/go-agent/install.ps1")
    assert script.status_code == 200, script.text
    assert "9.9.11" in script.text
    assert digest in script.text
    assert "ObservatoryAgentGo" in script.text
    assert "ObservatoryGo" in script.text
    # 自升级安全：stage1 通过 WMI 独立进程拉起 stage2 后立即返回，避免 Go
    # 执行 install.ps1 时停掉自己导致 pending 命令重放死循环（不依赖 Python）。
    assert "param(" in script.text and "[switch]$Stage2" in script.text
    assert "Win32_Process" in script.text
    assert "-Stage2" in script.text
    # 无 Python 裸机独立安装：显式 -EnrollCode / OBS_ENROLL_KEY 作为准入密钥来源。
    assert "[string]$EnrollCode" in script.text
    assert "OBS_ENROLL_KEY" in script.text
    assert "-EnrollCode" in script.text
    # 准入密钥经 ACL 保护临时文件传给 WMI stage2，且安装子进程走环境变量，
    # 不再把密钥放进任何进程命令行。
    assert "EnrollKeyFile" in script.text
    assert "EnrollCodeB64" not in script.text
    assert "--enroll-code" not in script.text
    # 部署命令走 irm|iex，响应不能带 BOM（否则 PowerShell 首行报 `?#` 命令不存在）；
    # ?download=1 保存为 .ps1 文件时才需要 BOM 让 5.1 按 UTF-8 解码。
    assert not script.text.startswith("\ufeff")
    downloaded = client.get("/api/v1/public/go-agent/install.ps1?download=1")
    assert downloaded.status_code == 200
    assert downloaded.text.startswith("\ufeff")

    # 上传 Go 包不会改变任何 Python 设备的自动更新 offer。
    assert _offer_for(client, py_uid)["version"] == "9.9.10"

    # 删除 Go 包走独立端点，只影响 Go 版本线。
    deleted = client.delete("/api/v1/updates/go-agent/9.9.11", headers=_admin(client))
    assert deleted.status_code == 200, deleted.text
    after = client.get("/api/v1/updates", headers=_admin(client)).json()["data"]
    assert after["go_agent"]["latest_version"] is None
    assert after["latest_agent_version"] == "9.9.10"


def test_go_update_offer_gated_by_ownership_and_version_floor(client) -> None:
    """Go 0.3.37 自动更新 offer：默认归属 Python；切到 Go 后 Python 停止 offer。"""

    _upload_package(client, "9.9.30")
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w") as archive:
        archive.writestr("observatory-agent.exe", b"fake-go-agent-30")
        archive.writestr("VERSION", "9.9.30")
    uploaded = client.post(
        "/api/v1/updates/agent",
        files={"file": ("observatory-goagent-9.9.30.zip", buffer.getvalue(), "application/zip")},
        headers=_admin(client),
    )
    assert uploaded.status_code == 200, uploaded.text
    assert uploaded.json()["data"]["kind"] == "goagent"

    host_uid = "OBS-OFFER-GO-HOST"
    go_uid = host_uid + "-G"
    assert _enroll(client, host_uid, version="0.3.0").status_code == 200
    assert (
        _enroll(
            client, go_uid, version="0.3.37", extra={"agent_impl": "go", "host_uid": host_uid}
        ).status_code
        == 200
    )

    # 默认 go_features 为空：Python 主机拿 Python 包 offer，Go 伴生不拿。
    assert _offer_for(client, host_uid)["version"] == "9.9.30"
    assert _offer_for(client, go_uid) is None

    # 切到 Go 后：Python 主机不再被 offer，Go 伴生拿 Go 包 offer。
    response = client.patch(
        f"/api/v1/devices/{host_uid}",
        json={"settings": {"go_features": "update"}},
        headers=_admin(client),
    )
    assert response.status_code == 200, response.text
    assert _offer_for(client, host_uid) is None, "update 归属 Go 后 Python 不得被 offer"
    go_offer = _offer_for(client, go_uid)
    assert go_offer is not None and go_offer["version"] == "9.9.30"
    assert go_offer["url"] == "/api/v1/public/go-agent/9.9.30/package"

    # Go-only 设备（无 Python 主机行）无需归属开关即可自动更新。
    go_only = "OBS-OFFER-GO-ONLY"
    assert (
        _enroll(
            client, go_only, version="0.3.37", extra={"agent_impl": "go", "host_uid": "OBS-NO-HOST"}
        ).status_code
        == 200
    )
    assert _offer_for(client, go_only)["version"] == "9.9.30"

    # 灰度名单写主机 uid（OBS-xxxx）时，Go-only 设备（主机行已不存在）仍按
    # host_uid 放行 offer；名单外的 Go-only 设备继续被拦。
    other_go = "OBS-OFFER-GO-OTHER"
    assert (
        _enroll(
            client,
            other_go,
            version="0.3.37",
            extra={"agent_impl": "go", "host_uid": "OBS-NO-HOST-OTHER"},
        ).status_code
        == 200
    )
    rollout = client.patch(
        "/api/v1/settings",
        json={"values": {"update_rollout_uids": "OBS-NO-HOST"}},
        headers=_admin(client),
    )
    assert rollout.status_code == 200, rollout.text
    try:
        assert _offer_for(client, go_only)["version"] == "9.9.30"
        assert _offer_for(client, other_go) is None
    finally:
        cleared = client.patch(
            "/api/v1/settings",
            json={"values": {"update_rollout_uids": ""}},
            headers=_admin(client),
        )
        assert cleared.status_code == 200, cleared.text


def test_go_update_failover_and_soft_uninstalled_host_offer(client) -> None:
    """纯 Go 接管：update 进入自动故障接管；Python 软卸载后 Go 无需 go_features=update 也能拿 offer。"""

    from observatory.console.devices import feature_can_failover  # noqa: PLC0415

    assert feature_can_failover("update") is True

    # 上传 Go 包 9.9.50（本轮最新 Go 版本线）。
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w") as archive:
        archive.writestr("observatory-agent.exe", b"fake-go-agent-50")
        archive.writestr("VERSION", "9.9.50")
        archive.writestr("GOAGENT", "observatory-goagent\n")
    uploaded = client.post(
        "/api/v1/updates/agent",
        files={"file": ("observatory-goagent-9.9.50.zip", buffer.getvalue(), "application/zip")},
        headers=_admin(client),
    )
    assert uploaded.status_code == 200, uploaded.text

    host_uid = "OBS-FAILOVER-GO-HOST"
    go_uid = host_uid + "-G"
    assert _enroll(client, host_uid, version="0.3.54").status_code == 200
    assert (
        _enroll(
            client, go_uid, version="0.3.54", extra={"agent_impl": "go", "host_uid": host_uid}
        ).status_code
        == 200
    )
    # 主机行仍在线/未卸载且 go_features 为空：Go 不抢自动更新（并存默认归属 Python）。
    assert _offer_for(client, go_uid) is None

    # Python 软卸载后（主机行保留但 uninstalled_at_ms 置位），Go 成为唯一活跃执行者：
    # 无需人工写 go_features=update，也能收到 Go 包自动更新 offer。
    _sql(
        client,
        "UPDATE devices SET uninstalled_at_ms = ? WHERE uid = ?",
        (int(time.time() * 1000), host_uid),
    )
    offer = _offer_for(client, go_uid)
    assert offer is not None and offer["version"] == "9.9.50"
    assert offer["url"] == "/api/v1/public/go-agent/9.9.50/package"


def test_device_purge_inherits_host_settings_to_go_row(client) -> None:
    """删除 Python 主机行前，把设备级安全开关/采集参数继承给同机存活 Go 行。"""

    host_uid = "OBS-INHERIT-HOST"
    go_uid = host_uid + "-G"
    assert _enroll(client, host_uid, version="0.3.54").status_code == 200
    go = _enroll(client, go_uid, version="0.3.54", extra={"agent_impl": "go", "host_uid": host_uid})
    assert go.status_code == 200
    go_token = go.json()["token"]
    patched = client.patch(
        f"/api/v1/devices/{host_uid}",
        json={
            "settings": {
                "exec_enabled": False,
                "control_enabled": False,
                "capture_interval_s": 45,
                "go_features": "exec,files",
            }
        },
        headers=_admin(client),
    )
    assert patched.status_code == 200, patched.text
    # 让 Go 行有活跃会话（避免被当作离线 sibling 一并清理）；把主机行
    # last_seen 置旧使其显示离线（degraded 不允许删除，需真正离线）。
    assert _link_probe(client, go_token).status_code == 200
    _sql(client, "UPDATE devices SET last_seen_ms = 0 WHERE uid = ?", (host_uid,))
    deleted = client.delete(f"/api/v1/devices/{host_uid}?purge_remote=false", headers=_admin(client))
    assert deleted.status_code == 200, deleted.text

    rows = _sql(client, "SELECT settings FROM devices WHERE uid = ?", (go_uid,))
    assert rows, "Go 行应保留"
    import json  # noqa: PLC0415

    settings = json.loads(rows[0][0] or "{}")
    assert settings.get("exec_enabled") is False
    assert settings.get("control_enabled") is False
    assert settings.get("capture_interval_s") == 45
    assert "exec" in settings.get("go_features", "")