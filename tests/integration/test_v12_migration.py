"""v12 迁移：Go 受控端并存字段（``devices.agent_impl`` / ``devices.host_uid``）。

迁移必须(a) 给 v11 老库补两列且默认值安全（既有行 = 现有 Python 受控端），
(b) 建好 host_uid 索引，(c) 幂等可重复执行，且不丢老设备数据。
"""

from __future__ import annotations

import asyncio
import sqlite3
from pathlib import Path

import pytest

pytestmark = pytest.mark.integration

_V11_SCHEMA = """
CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at_ms BIGINT NOT NULL);
INSERT INTO schema_version (version, applied_at_ms) VALUES (11, 1700000000000);

CREATE TABLE devices (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    uid VARCHAR(64) NOT NULL,
    token_hash VARCHAR(128) NOT NULL DEFAULT ''
);

INSERT INTO devices (uid) VALUES ('OBS-V12-EXISTING');
"""


def _columns(connection: sqlite3.Connection, table: str) -> set[str]:
    return {row[1] for row in connection.execute("SELECT * FROM pragma_table_info(?)", (table,))}


def _indexes(connection: sqlite3.Connection, table: str) -> set[str]:
    return {row[1] for row in connection.execute("SELECT * FROM pragma_index_list(?)", (table,))}


def test_v11_to_v12_adds_agent_impl_and_host_uid(tmp_dir: Path) -> None:
    from observatory.core.config import Settings
    from observatory.core.db import SCHEMA_VERSION, Database

    from tests.helpers import TEST_ADMIN_PASSWORD, TEST_SECRET_KEY

    database_path = tmp_dir / "observatory.db"
    connection = sqlite3.connect(database_path)
    try:
        connection.executescript(_V11_SCHEMA)
        connection.commit()
    finally:
        connection.close()

    settings = Settings(
        data_dir=tmp_dir,
        secret_key=TEST_SECRET_KEY,
        admin_password=TEST_ADMIN_PASSWORD,
    )
    database = Database(settings)

    async def run():
        report = await database.migrate()
        await database.engine.dispose()
        return report

    report = asyncio.run(run())
    assert report.from_version == 11
    assert report.to_version == SCHEMA_VERSION
    assert report.applied == tuple(range(12, SCHEMA_VERSION + 1))
    assert report.backup_path is not None and report.backup_path.exists(), "跨版本迁移必须先备份"

    connection = sqlite3.connect(database_path)
    try:
        columns = _columns(connection, "devices")
        assert {"agent_impl", "host_uid"} <= columns
        assert "ix_devices_host_uid" in _indexes(connection, "devices")
        row = connection.execute(
            "SELECT uid, agent_impl, host_uid FROM devices WHERE uid = 'OBS-V12-EXISTING'"
        ).fetchone()
        assert row == ("OBS-V12-EXISTING", "", ""), "既有 Python 设备应落到安全默认值"
        assert connection.execute("SELECT MAX(version) FROM schema_version").fetchone()[0] == SCHEMA_VERSION
    finally:
        connection.close()

    # 幂等：再跑一次完整迁移不会重复应用
    async def rerun():
        report = await database.migrate()
        await database.engine.dispose()
        return report

    assert asyncio.run(rerun()).applied == ()

    # 迁移函数本身的幂等：可重复执行
    async def apply_twice() -> None:
        from observatory.core.db import _migration_v12_agent_impl

        async with database.engine.begin() as conn:
            await _migration_v12_agent_impl(conn)
            await _migration_v12_agent_impl(conn)
        await database.engine.dispose()

    asyncio.run(apply_twice())