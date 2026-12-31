"""``/commands`` 的 ``wait_s`` 服务端同步等待，以及模板 ``obs.py`` 新增 CLI 参数契约。"""

from __future__ import annotations

import importlib.util
import sqlite3
import threading
import time
from pathlib import Path

import pytest

pytestmark = pytest.mark.integration

OBS_PY = (
    Path(__file__).resolve().parents[2]
    / "server"
    / "observatory"
    / "templates"
    / "agent-skill"
    / "scripts"
    / "obs.py"
)


@pytest.fixture(scope="module")
def client(tmp_path_factory):
    from tests.helpers import running_app  # noqa: PLC0415

    with running_app(tmp_path_factory.mktemp("command-wait")) as running:
        yield running


def _admin(client) -> dict[str, str]:
    from tests.helpers import TEST_ADMIN_PASSWORD  # noqa: PLC0415

    response = client.post("/api/v1/auth/login", json={"password": TEST_ADMIN_PASSWORD})
    assert response.status_code == 200, response.text
    return {"Authorization": f"Bearer {response.json()['data']['token']}"}


def _enrol(client, uid: str) -> str:
    response = client.post(
        "/api/v1/agent/enroll",
        json={"uid": uid, "hostname": uid.lower(), "os_name": "Windows", "agent_version": "0.3.18"},
    )
    assert response.status_code == 200, response.text
    return response.json()["token"]


def _send_result(client, token: str, command_id: str, stdout: str = "hello-wait") -> None:
    response = client.post(
        "/api/v1/agent/link",
        headers={"X-Device-Token": token},
        json={
            "v": 3,
            "last_ack_id": "",
            "items": [
                {
                    "v": 3,
                    "id": f"wait-{command_id}",
                    "t": "result",
                    "ts_ms": int(time.time() * 1000),
                    "body": {
                        "command_id": command_id,
                        "ok": True,
                        "result": {"exit_code": 0, "stdout": stdout, "stderr": "", "duration_ms": 5},
                        "elapsed_ms": 5,
                    },
                }
            ],
        },
    )
    assert response.status_code == 200, response.text


def _latest_pending_id(db_path: Path, uid: str) -> str:
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        conn = sqlite3.connect(db_path)
        try:
            row = conn.execute(
                "SELECT c.id FROM commands c JOIN devices d ON c.device_id=d.id "
                "WHERE d.uid=? AND c.status IN ('pending','dispatched') ORDER BY c.created_at_ms DESC LIMIT 1",
                (uid,),
            ).fetchone()
        finally:
            conn.close()
        if row:
            return str(row[0])
        time.sleep(0.05)
    raise AssertionError("未找到 pending 命令")


def test_wait_s_validation(client) -> None:
    headers = _admin(client)
    _enrol(client, "OBS-WAIT-VALID")
    for bad in (-1, 241, "10", True):
        r = client.post(
            "/api/v1/devices/OBS-WAIT-VALID/commands",
            json={"type": "exec", "payload": {"command": "whoami"}, "confirm": True, "wait_s": bad},
            headers=headers,
        )
        assert r.status_code == 422, (bad, r.text)
    assert client.get("/api/v1/devices/OBS-WAIT-VALID/commands/nonexistent?wait_s=5", headers=headers).status_code == 410
    assert client.get("/api/v1/devices/OBS-WAIT-VALID/commands/nonexistent?wait_s=-1", headers=headers).status_code == 422


def test_wait_s_returns_terminal_once_uplink_arrives(client) -> None:
    headers = _admin(client)
    token = _enrol(client, "OBS-WAIT-OK")
    db_path = Path(client.app.state.settings.data_dir) / "observatory.db"

    done = threading.Event()
    errors: list[Exception] = []

    def _device_report() -> None:
        try:
            cid = _latest_pending_id(db_path, "OBS-WAIT-OK")
            time.sleep(0.4)
            _send_result(client, token, cid, stdout="uplink-arrived")
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)
        finally:
            done.set()

    t = threading.Thread(target=_device_report, daemon=True)
    t.start()
    start = time.monotonic()
    r = client.post(
        "/api/v1/devices/OBS-WAIT-OK/commands",
        json={"type": "exec", "payload": {"command": "whoami"}, "confirm": True, "wait_s": 8},
        headers=headers,
    )
    elapsed = time.monotonic() - start
    done.wait(timeout=10)
    assert not errors, errors
    assert r.status_code in (200, 201), r.text
    body = r.json()["data"]
    assert body["status"] == "ok", body
    assert "uplink-arrived" in str(body.get("result") or {})
    assert 0.3 <= elapsed < 6, f"应该在设备回执到达时立即返回，实际耗时 {elapsed:.2f}s"

    # 终态命令上再查 wait_s 应立即返回
    t0 = time.monotonic()
    g = client.get(f"/api/v1/devices/OBS-WAIT-OK/commands/{body['id']}?wait_s=30", headers=headers)
    assert g.status_code == 200 and g.json()["data"]["status"] == "ok"
    assert time.monotonic() - t0 < 2.0

    # 对长时间不回执的命令，wait_s 到期返回非终态且不报错
    r2 = client.post(
        "/api/v1/devices/OBS-WAIT-OK/commands",
        json={"type": "sysinfo", "payload": {}, "wait_s": 1.2},
        headers=headers,
    )
    assert r2.status_code in (200, 201), r2.text
    assert r2.json()["data"]["status"] not in {"ok", "error", "timeout"}


def _load_obs_module():
    spec = importlib.util.spec_from_file_location("obs_cli_template", OBS_PY)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def test_obs_py_cli_exec_modes_and_put_truncate(monkeypatch, tmp_path) -> None:
    mod = _load_obs_module()
    parser = mod.build_parser()
    ns = parser.parse_args(["exec", "OBS-1", "--ps", "Get-ChildItem 'C:\\中文目录'", "--dry-run"])
    assert ns.ps.startswith("Get-ChildItem")
    mod.cmd_exec(ns)  # dry-run 只打印不发送

    # 验证 EncodedCommand 解回 UTF-16LE 原文一致
    cmd = mod._encode_ps_command("Write-Output '中文 ok'")
    assert cmd.startswith("powershell -NoProfile -ExecutionPolicy Bypass -EncodedCommand ")
    import base64

    encoded = cmd.rsplit(" ", 1)[1]
    assert base64.b64decode(encoded).decode("utf-16-le") == "Write-Output '中文 ok'"

    # cmd_put 默认 truncate=true；--append 走远端已有大小续写
    puts: list[str] = []
    monkeypatch.setattr(mod, "BASE", "https://example.invalid")

    def fake_http(method, url, body=None, headers=None, timeout_s=None):
        if method == "PUT":
            puts.append(url)
            return 200, {}, b'{"code":"OK","data":{}}'
        return 200, {"x-file-size": "3"}, b"abc"

    monkeypatch.setattr(mod, "http_raw", fake_http)
    f = tmp_path / "a.txt"
    f.write_bytes(b"123456")
    mod.cmd_put(parser.parse_args(["put", "OBS-1", str(f), "C:\\a.txt"]))
    assert len(puts) == 1 and "truncate=true" in puts[0]

    puts.clear()
    mod.cmd_put(parser.parse_args(["put", "OBS-1", str(f), "C:\\a.txt", "--append"]))
    assert len(puts) == 1 and "offset=3" in puts[0] and "truncate=false" in puts[0]

    # run 子命令 dry-run 不上传
    dry = mod.build_parser().parse_args(["run", "OBS-1", str(f), "--dry-run"])
    mod.cmd_run(dry)
