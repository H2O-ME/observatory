"""Go companion row helpers (host identity + frame folding).

The Go companion is a separate device row (``agent_impl='go'``, uid suffix
``-G``) that belongs to the same physical host as the Python row. Console
responses keep both rows separate in the database, but queries that describe
"the host" (frames, latest frame, timeline, config projection) must see the
companion's data as part of the host card.
"""

from __future__ import annotations

from typing import Any

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from .. import presence
from ..core.models import Device

GO_UID_SUFFIX = "-G"


def go_host_uid(device: Any) -> str:
    """The host device uid a Go companion row belongs to (host_uid or -G suffix)."""

    host = str(getattr(device, "host_uid", "") or "").strip().upper()
    if host:
        return host
    uid = str(getattr(device, "uid", "") or "")
    if uid.upper().endswith(GO_UID_SUFFIX) and len(uid) > len(GO_UID_SUFFIX):
        return uid[: -len(GO_UID_SUFFIX)].upper()
    return ""


def is_companion_of(candidate: Any, host: Any) -> bool:
    if not presence.is_go_agent(getattr(candidate, "agent_impl", "")):
        return False
    if getattr(candidate, "uninstalled_at_ms", None):
        return False
    host_uid = str(getattr(host, "uid", "") or "").strip().upper()
    if not host_uid:
        return False
    # UID 必须是 <host_uid>-G：仅凭自报 host_uid 不能挂到任意主机上。
    cand_uid = str(getattr(candidate, "uid", "") or "").strip().upper()
    if cand_uid != host_uid + GO_UID_SUFFIX:
        return False
    return go_host_uid(candidate) == host_uid


async def companions_of(session: AsyncSession, host_device: Any) -> list[Device]:
    """All active Go companion rows attached to *host_device*."""

    if presence.is_go_agent(host_device):
        return []
    if not str(getattr(host_device, "uid", "") or "").strip():
        return []
    rows = list(
        (await session.execute(select(Device).where(Device.agent_impl == "go"))).scalars().all()
    )
    return [row for row in rows if is_companion_of(row, host_device)]


async def companion_ids(session: AsyncSession, device: Any) -> list[int]:
    """Device ids whose frames/timeline belong to *device*'s card."""

    ids = [int(getattr(device, "id", 0) or 0)]
    if presence.is_go_agent(device):
        return ids
    for row in await companions_of(session, device):
        ids.append(int(row.id))
    return ids


async def host_of_go(
    session: AsyncSession, go_device: Any, *, include_uninstalled: bool = False
) -> Device | None:
    """The Python host row a Go companion belongs to, if any.

    ``include_uninstalled=True`` also returns an uninstalled host row so a
    machine running Go alone keeps inheriting host settings (go_features etc.).
    """

    host_uid = go_host_uid(go_device)
    if not host_uid:
        return None
    go_uid = str(getattr(go_device, "uid", "") or "").strip().upper()
    if go_uid != host_uid + GO_UID_SUFFIX:
        return None
    statement = select(Device).where(Device.agent_impl != "go")
    rows = list((await session.execute(statement)).scalars().all())
    fallback = None
    for row in rows:
        if str(row.uid or "").strip().upper() != host_uid:
            continue
        if row.uninstalled_at_ms:
            if fallback is None:
                fallback = row
            continue
        return row
    return fallback if include_uninstalled else None


async def host_family_ids(session: AsyncSession, device: Any) -> set[int]:
    """Ids of every device row that is the same physical machine as *device*.

    A host row covers itself and its Go companions; a companion row covers
    itself and its Python host (a Go-only device is a family of one). Host-level
    state — the single control viewer lock above all — must key on this set, so
    a grant created through any row of the machine still excludes the others.
    """

    ids = set(await companion_ids(session, device))
    if presence.is_go_agent(device):
        host = await host_of_go(session, device)
        if host is not None:
            ids.update(await companion_ids(session, host))
    return ids


__all__ = [
    "GO_UID_SUFFIX",
    "companion_ids",
    "companions_of",
    "go_host_uid",
    "host_family_ids",
    "host_of_go",
    "is_companion_of",
]