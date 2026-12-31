"""0.3.56 Python 受控端：跨重启非幂等命令防重放账本 + 假死 worker 强杀重拉。"""

from __future__ import annotations

import asyncio
import threading
import time
from typing import Any

import pytest

from observatory_agent.core import runtime as runtime_module
from observatory_agent.core.commands import CommandResult

pytestmark = pytest.mark.unit


class _FakeOutbox:
    def __init__(self, meta: dict[str, str] | None = None, pending: int = 0) -> None:
        self.meta: dict[str, str] = dict(meta or {})
        self.pending = pending

    def get_persistent_meta(self, key: str) -> str:
        return self.meta.get(key, "")

    def set_persistent_meta(self, key: str, value: str) -> None:
        self.meta[key] = value


class _FakeLink:
    def __init__(self, outbox: _FakeOutbox) -> None:
        self.outbox = outbox
        self.sent: list[tuple[str, dict[str, Any]]] = []

    async def send(self, kind: str, body: dict[str, Any]) -> str:
        self.sent.append((kind, body))
        self.outbox.pending = 0
        return f"env-{len(self.sent)}"

    def outbox_stats(self) -> dict[str, Any]:
        return {"pending": self.outbox.pending}


def _make_runtime(outbox: _FakeOutbox) -> tuple[Any, list[str], _FakeLink]:
    rt = runtime_module.ServiceRuntime(service_mode=False)
    link = _FakeLink(outbox)
    rt._link = link
    executed: list[str] = []

    def handler(command: Any) -> CommandResult:
        executed.append(command.id)
        return CommandResult(ok=True, result={"ran": command.id})

    rt._dispatcher.handlers["exec"] = handler
    return rt, executed, link


def test_exec_prior_boot_ledger_blocks_replay_after_restart(tmp_path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(runtime_module, "outbox_path", lambda: tmp_path / "outbox.sqlite3")
    from observatory_agent.core.outbox import Outbox, SqliteOutboxStore

    store = SqliteOutboxStore(tmp_path / "outbox.sqlite3")
    outbox = Outbox(store=store)
    rt1, executed1, _ = _make_runtime(outbox)
    rt1._link.outbox = outbox

    # 第一次启动执行 exec：记录进持久化账本，正常执行 1 次。
    asyncio.run(rt1._handle_command({"command_id": "c-stop", "type": "exec", "payload": {"command": "Stop-Service x"}}))
    assert executed1 == ["c-stop"]
    # 模拟进程在回执确认前死亡（清掉内存回执缓存）。
    rt1._dispatcher._receipts.clear()

    # 同一进程内重投（回执缓存已丢，但账本有记录）：注意——同进程内重投由 receipts/inflight 兜底；
    # 模拟全新进程（新 ServiceRuntime + 同一 sqlite outbox）收到服务端重投：
    rt2, executed2, link2 = _make_runtime(outbox)
    asyncio.run(rt2._handle_command({"command_id": "c-stop", "type": "exec", "payload": {"command": "Stop-Service x"}}))
    assert executed2 == [], "跨重启重投已执行过的 exec 绝不能再执行一次"
    result_bodies = [b for k, b in link2.sent if k == "result"]
    assert result_bodies and result_bodies[0]["result"].get("skipped_replay") is True
    store.close()


def test_worker_stall_and_pipe_disconnect_recovery(monkeypatch: pytest.MonkeyPatch) -> None:
    rt = runtime_module.ServiceRuntime(service_mode=False)
    pipe = _FakePipe(connected=True)
    rt._pipes[1] = pipe
    rt._processes[1] = 43210
    rt._process_started_mono[1] = time.monotonic()
    rt._worker_progress_ms[1] = 111
    # 采集进度 200s 未变化 → 触发强杀
    rt._worker_progress_at[1] = time.monotonic() - (runtime_module.WORKER_LOOP_STALL_S + 20)
    killed: list[tuple[int, Any]] = []
    monkeypatch.setattr(rt, "_kill_unresponsive_worker", lambda sid, p: killed.append((sid, p)))
    rt._ensure_worker(1)
    assert killed == [(1, pipe)]

    # 管道断开但进程仍活超过宽限期 → 强杀重拉
    killed.clear()
    pipe2 = _FakePipe(connected=False)
    rt._pipes[2] = pipe2
    rt._processes[2] = 43211
    rt._process_started_mono[2] = time.monotonic() - (runtime_module.WORKER_PIPE_DISCONNECT_GRACE_S + 5)
    monkeypatch.setattr(rt, "_process_alive", lambda pid: True)
    rt._ensure_worker(2)
    assert killed == [(2, pipe2)]


class _FakePipe:
    def __init__(self, connected: bool) -> None:
        self.connected = threading.Event()
        if connected:
            self.connected.set()
