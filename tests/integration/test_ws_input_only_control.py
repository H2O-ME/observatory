"""0.3.29 触控板模式（video=false）：能力门槛与下行 start 标志。

判据：
* 受控端 < 0.3.29 时必须拒绝——旧版会忽略 video 继续采屏上行，等于没省流量；
* 0.3.29+ 允许授权，且 ``start`` 信封必须带 ``video: false``，受控端据此跳过采集；
* 非布尔 ``video`` 直接拒绝，避免 ``"false"`` 这类字符串被当真值。
"""

from __future__ import annotations

import pytest

pytestmark = pytest.mark.integration

DEVICE_UID = "OBS-PAD"
DEVICE_TOKEN = "pad-token"


def _hello(msg_id: str, version: str) -> dict:
    return {
        "v": 3,
        "id": msg_id,
        "ts_ms": 1_730_000_000_000,
        "t": "hello",
        "body": {
            "agent_version": version,
            "protocol": 3,
            "boot_id": "boot-pad",
            "device_uid": DEVICE_UID,
            "last_ack_id": "",
            "device_time_ms": 1_730_000_000_000,
        },
    }


def _connect(client):
    from tests.helpers import TEST_ADMIN_PASSWORD, seed_device

    seed_device(client, uid=DEVICE_UID, token=DEVICE_TOKEN)
    login = client.post("/api/v1/auth/login", json={"password": TEST_ADMIN_PASSWORD})
    assert login.status_code == 200, login.text
    return client.websocket_connect("/api/v1/agent/link", headers={"X-Device-Token": DEVICE_TOKEN})


def test_old_agent_cannot_grant_input_only(tmp_dir) -> None:
    from tests.helpers import running_app

    with running_app(tmp_dir) as client:
        with _connect(client) as agent_ws:
            agent_ws.send_json(_hello("pad-old", "0.3.28"))
            assert agent_ws.receive_json()["t"] == "welcome"

            rejected = client.post(
                f"/api/v1/devices/{DEVICE_UID}/control",
                json={"confirm": True, "ttl_s": 60, "video": False},
            )
            assert rejected.status_code == 422, rejected.text
            assert "0.3.29" in rejected.json()["message"]

            bad_type = client.post(
                f"/api/v1/devices/{DEVICE_UID}/control",
                json={"confirm": True, "ttl_s": 60, "video": "false"},
            )
            assert bad_type.status_code == 422, bad_type.text


def test_new_agent_receives_video_false_on_start(tmp_dir) -> None:
    from tests.helpers import running_app

    with running_app(tmp_dir) as client:
        with _connect(client) as agent_ws:
            agent_ws.send_json(_hello("pad-new", "0.3.29"))
            assert agent_ws.receive_json()["t"] == "welcome"

            granted = client.post(
                f"/api/v1/devices/{DEVICE_UID}/control",
                json={"confirm": True, "ttl_s": 60, "video": False},
            )
            assert granted.status_code == 200, granted.text
            data = granted.json()["data"]
            assert data["video"] is False
            token = data["token"]

            with client.websocket_connect(f"/api/v1/devices/{DEVICE_UID}/control?token={token}") as viewer:
                assert viewer.receive_json()["type"] == "ready"
                message = {}
                for _ in range(10):
                    message = agent_ws.receive_json()
                    if message.get("t") == "control":
                        break
                assert message["t"] == "control", message
                assert message["body"]["action"] == "start", message
                assert message["body"]["video"] is False
                assert message["body"]["session"] == token
