"""SQLAlchemy models — the single Python description of the persisted schema.

The authoritative column list lives in ``docs/0.3.0-重构规格.md`` §6bis. The
migration functions in :mod:`observatory.core.db` create the same shapes in raw
SQL; these models are what the rest of the server queries through the ORM.

Time semantics (A12): every ``*_ms`` column except ``device_ts_ms`` is a server
clock value. ``frames.device_ts_ms`` is the capture timestamp reported by the
device and is therefore the only field that may lag or lead the server clock.
"""

from __future__ import annotations

from typing import Any

from sqlalchemy import (
    BigInteger,
    ForeignKey,
    Index,
    Integer,
    JSON,
    String,
    Text,
    UniqueConstraint,
)
from sqlalchemy.orm import DeclarativeBase, Mapped, mapped_column

from .clock import now_ms


class Base(DeclarativeBase):
    """Declarative base shared by every ORM model and the migration tests."""


class Device(Base):
    __tablename__ = "devices"

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    uid: Mapped[str] = mapped_column(String(64), unique=True, index=True)
    name: Mapped[str] = mapped_column(String(128), default="")
    hostname: Mapped[str] = mapped_column(String(255), default="")
    os_name: Mapped[str] = mapped_column(String(64), default="")
    os_version: Mapped[str] = mapped_column(String(128), default="")
    arch: Mapped[str] = mapped_column(String(32), default="")
    agent_version: Mapped[str] = mapped_column(String(32), default="")
    #: 受控端实现类型（v12）：``""``/``"python"`` = 现有 PyInstaller 受控端，
    #: ``"go"`` = Go 阶段 1 受控端（与 Python 版并存，自带独立设备记录）。
    agent_impl: Mapped[str] = mapped_column(String(16), default="")
    #: Go 伴生记录的同机主机 uid（``OBS-<MachineGuid12>``）；Python 记录为空。
    host_uid: Mapped[str] = mapped_column(String(64), default="")
    token_hash: Mapped[str] = mapped_column(String(128), default="")

    enrolled_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)
    last_seen_ms: Mapped[int] = mapped_column(BigInteger, default=0, index=True)
    uninstalled_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    #: P3: set when a confirmed uninstall could not finish purging (media layer
    #: busy/missing). Housekeeping retries and the console shows "cleaning up"
    #: instead of claiming a clean delete that did not happen.
    purge_pending_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    #: S5 (v10): *why* that cleanup is queued and whether the remote archive is
    #: part of it. Without these the retry pass could only guess: a failed manual
    #: delete was indistinguishable from a post-uninstall purge, and
    #: ``purge_remote=False`` would have been silently upgraded to a remote wipe.
    purge_reason: Mapped[str | None] = mapped_column(String(32), nullable=True)
    purge_remote: Mapped[int | None] = mapped_column(Integer, nullable=True)
    last_result_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)

    #: Changes across an agent reboot; A2 uses it to prove a restart happened.
    boot_id: Mapped[str] = mapped_column(String(64), default="")
    #: 2 = 0.2.x legacy protocol, 3 = v3 link protocol.
    protocol: Mapped[int] = mapped_column(Integer, default=2)

    settings: Mapped[dict[str, Any]] = mapped_column(JSON, default=dict)
    sysinfo: Mapped[dict[str, Any]] = mapped_column(JSON, default=dict)
    note: Mapped[str] = mapped_column(String(255), default="")

    @property
    def display_name(self) -> str:
        return self.name or self.hostname or self.uid


class Frame(Base):
    __tablename__ = "frames"
    __table_args__ = (
        Index("ix_frames_device_ts", "device_id", "ts_ms"),
        Index("ix_frames_device_session", "device_id", "session"),
        UniqueConstraint("device_id", "frame_id", name="ux_frames_device_frame"),
    )

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    device_id: Mapped[int] = mapped_column(ForeignKey("devices.id", ondelete="CASCADE"), index=True)

    #: Server receive time (single clock source).
    ts_ms: Mapped[int] = mapped_column(BigInteger, index=True)
    #: Capture time reported by the device; NULL for rows migrated from 0.2.x.
    device_ts_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)

    session: Mapped[int] = mapped_column(Integer, default=0)
    kind: Mapped[str] = mapped_column(String(16), default="screen")

    #: Idempotency key supplied by the device (X-Frame-Id); NULL on legacy rows.
    frame_id: Mapped[str | None] = mapped_column(String(64), nullable=True)

    path: Mapped[str] = mapped_column(String(512))
    thumb_path: Mapped[str | None] = mapped_column(String(512), nullable=True)
    width: Mapped[int] = mapped_column(Integer, default=0)
    height: Mapped[int] = mapped_column(Integer, default=0)
    size_bytes: Mapped[int] = mapped_column(Integer, default=0)
    sha256: Mapped[str] = mapped_column(String(64), default="")

    #: Set once the remote archive confirmed the upload (A14/A21).
    archived_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)


class Command(Base):
    __tablename__ = "commands"
    __table_args__ = (Index("ix_commands_device_status", "device_id", "status"),)

    id: Mapped[str] = mapped_column(String(36), primary_key=True)
    #: Nullable since P3: a confirmed uninstall removes the device record, and the
    #: command (the evidence that the purge happened) must survive that delete.
    #: ``device_uid`` keeps the row attributable after ``device_id`` goes NULL.
    device_id: Mapped[int | None] = mapped_column(
        ForeignKey("devices.id", ondelete="SET NULL"), index=True, nullable=True
    )
    device_uid: Mapped[str] = mapped_column(String(64), default="", index=True)
    type: Mapped[str] = mapped_column(String(48))
    payload: Mapped[dict[str, Any]] = mapped_column(JSON, default=dict)
    status: Mapped[str] = mapped_column(String(16), default="pending", index=True)
    result: Mapped[dict[str, Any] | None] = mapped_column(JSON, nullable=True)
    error: Mapped[str | None] = mapped_column(Text, nullable=True)
    error_code: Mapped[str | None] = mapped_column(String(32), nullable=True)
    attempts: Mapped[int] = mapped_column(Integer, default=0)

    actor: Mapped[str] = mapped_column(String(64), default="console")
    created_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)
    dispatched_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    finished_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    expires_at_ms: Mapped[int] = mapped_column(BigInteger, default=0)
    #: Budget handed to the agent and used to derive the client timeout (§5.4).
    deadline_ms: Mapped[int | None] = mapped_column(Integer, nullable=True)


class AuditEntry(Base):
    __tablename__ = "audit"

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    ts_ms: Mapped[int] = mapped_column(BigInteger, index=True, default=now_ms)
    actor: Mapped[str] = mapped_column(String(64), default="console")
    action: Mapped[str] = mapped_column(String(64), index=True)
    device_uid: Mapped[str] = mapped_column(String(64), default="", index=True)
    device_name: Mapped[str] = mapped_column(String(128), default="")
    ip: Mapped[str] = mapped_column(String(64), default="")
    detail: Mapped[dict[str, Any]] = mapped_column(JSON, default=dict)


class Setting(Base):
    __tablename__ = "settings"

    key: Mapped[str] = mapped_column(String(64), primary_key=True)
    value: Mapped[Any] = mapped_column(JSON)
    updated_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)


class Package(Base):
    __tablename__ = "packages"
    __table_args__ = (UniqueConstraint("kind", "version", name="uq_packages_kind_version"),)

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    kind: Mapped[str] = mapped_column(String(16), default="agent")
    version: Mapped[str] = mapped_column(String(32), index=True)
    filename: Mapped[str] = mapped_column(String(255))
    size_bytes: Mapped[int] = mapped_column(Integer, default=0)
    sha256: Mapped[str] = mapped_column(String(64), default="")
    notes: Mapped[str] = mapped_column(String(255), default="")
    created_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)


class FrameArchive(Base):
    """Per-frame remote archive state machine (A14)."""

    __tablename__ = "frame_archives"
    __table_args__ = (
        Index("ix_frame_archives_device_frame", "device_id", "frame_id"),
        Index("ix_frame_archives_status_created", "status", "created_at_ms"),
    )

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    device_id: Mapped[int] = mapped_column(Integer, index=True)
    frame_id: Mapped[str | None] = mapped_column(String(64), nullable=True)
    day: Mapped[str] = mapped_column(String(16), default="")
    remote_path: Mapped[str] = mapped_column(String(512), default="")
    sha256: Mapped[str] = mapped_column(String(64), default="")
    size_bytes: Mapped[int] = mapped_column(Integer, default=0)
    #: 待上传 | 已上传 | 失败 | 已删除（§6bis 中文取值，与 media.archive 常量一致）
    status: Mapped[str] = mapped_column(String(16), default="待上传")
    attempts: Mapped[int] = mapped_column(Integer, default=0)
    created_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)
    #: 原始帧的采集时间（P1，2026-10 业务审查）：restore 重建 Frame 时用它，
    #: 没有它取回的帧会以"归档登记时刻"排在时间线上并被保留策略当作新帧。
    #: v5 之前的老行为以 created_at_ms 兜底。
    frame_ts_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    uploaded_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    error: Mapped[str | None] = mapped_column(Text, nullable=True)


class DeviceTokenHistory(Base):
    """A superseded device token, accepted for a short grace window (P1).

    Written on every credential rotation. It exists for one reason: an enrolment
    can commit on the server and still lose its response, and the agent then
    retries with the *old* token. Without a grace window that retry would be
    rejected as unknown and the device would be locked out of its own record.

    Rows cascade with the device, so deleting a device also forgets its old
    tokens: after a delete the previous token is simply unknown (401), which is
    the same answer any other unknown token gets. Nothing here can ban a device.
    """

    __tablename__ = "device_token_history"

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    device_id: Mapped[int] = mapped_column(
        ForeignKey("devices.id", ondelete="CASCADE"), index=True
    )
    token_hash: Mapped[str] = mapped_column(String(128), unique=True)
    superseded_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)


class FileTransfer(Base):
    """A server-side spool of one file pulled back from a device (v11).

    Why it exists: the console used to stream a device file straight into the
    browser, so closing the tab / leaving the page / switching devices killed the
    transfer and the operator had to start over. Retrieval is now a server-side
    background task: the bytes land in ``Settings.transfers_dir`` and are served
    to any browser for a fixed 24 h, independent of who is watching.

    ``storage_name`` is a uuid filename, never the device path: the remote path
    stays in ``remote_path`` for display only, so nothing the device reports can
    traverse our filesystem. While bytes are arriving the file has a ``.part``
    suffix; a completed transfer is ``os.replace``-d onto the final name, so a
    missing ``.part`` never means "partially ready".
    """

    __tablename__ = "file_transfers"
    __table_args__ = (Index("ix_file_transfers_status_expires", "status", "expires_at_ms"),)

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    device_uid: Mapped[str] = mapped_column(String(64), default="", index=True)
    #: Snapshot: the device may be renamed or deleted while the file is retained.
    device_name: Mapped[str] = mapped_column(String(255), default="")
    remote_path: Mapped[str] = mapped_column(String(1024), default="")
    filename: Mapped[str] = mapped_column(String(255), default="")
    expected_bytes: Mapped[int] = mapped_column(BigInteger, default=0)
    received_bytes: Mapped[int] = mapped_column(BigInteger, default=0)
    #: pending | running | ready | failed | cancelled | expired
    status: Mapped[str] = mapped_column(String(16), default="pending")
    error: Mapped[str | None] = mapped_column(Text, nullable=True)
    sha256: Mapped[str] = mapped_column(String(64), default="")
    storage_name: Mapped[str] = mapped_column(String(64), default="")
    actor: Mapped[str] = mapped_column(String(64), default="console")
    created_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)
    completed_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)
    #: Set when the transfer becomes ready (= completed + 24 h). NULL while the
    #: task is still running: an unfinished transfer has no retention clock yet.
    expires_at_ms: Mapped[int | None] = mapped_column(BigInteger, nullable=True)


class ConsoleUser(Base):
    """Secondary console user with per-feature read grants (v13).

    The primary administrator continues to authenticate against the password
    hash in ``settings`` (``sub='admin'``); rows here are additional accounts
    whose sessions carry ``sub='user:<id>'`` and a ``role='user'`` claim.
    """

    __tablename__ = "console_users"

    id: Mapped[int] = mapped_column(Integer, primary_key=True, autoincrement=True)
    username: Mapped[str] = mapped_column(String(64), unique=True, index=True)
    password_hash: Mapped[str] = mapped_column(String(128), default="")
    display_name: Mapped[str] = mapped_column(String(64), default="")
    enabled: Mapped[int] = mapped_column(Integer, default=1)
    #: JSON list of granted feature keys, e.g. ["dss", "wall"]. Empty = no pages.
    permissions: Mapped[list[str]] = mapped_column(JSON, default=list)
    #: Bumped on password reset / disable so outstanding JWTs stop working.
    token_version: Mapped[int] = mapped_column(Integer, default=1)
    created_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)
    updated_at_ms: Mapped[int] = mapped_column(BigInteger, default=now_ms)


__all__ = [
    "AuditEntry",
    "Base",
    "Command",
    "ConsoleUser",
    "Device",
    "DeviceTokenHistory",
    "FileTransfer",
    "Frame",
    "FrameArchive",
    "Package",
    "Setting",
]