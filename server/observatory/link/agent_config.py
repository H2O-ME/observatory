"""Agent-safe configuration projection injected into ``welcome.config`` (A4).

``link`` must never import ``console`` (console imports link), so the carrier
receives the finished dict from a provider installed by the assembly. The
provider calls the *same* function as the console DTO chain:
``core.settings_spec.agent_view`` (console/dto.device_safe_config delegates to
it), so there is exactly one whitelist implementation.
"""

from __future__ import annotations

import logging
from collections.abc import Mapping
from typing import Any, Awaitable, Callable

from ..core.config import default_agent_base_url
from ..core.settings_spec import DEFAULT_SETTINGS, agent_view

log = logging.getLogger(__name__)

AgentConfigProvider = Callable[[Any, Any, dict[str, Any]], Awaitable[dict[str, Any]]]


def _with_default_route_cf_base_url(config: dict[str, Any]) -> dict[str, Any]:
    """Fill ``route_cf_base_url`` when empty so new clients get a usable upload base."""

    value = str(config.get("route_cf_base_url") or "").strip()
    config["route_cf_base_url"] = value or default_agent_base_url()
    return config


def fallback_agent_config() -> dict[str, Any]:
    """Safe projection of server defaults (no DB, no secrets)."""

    return _with_default_route_cf_base_url(agent_view(dict(DEFAULT_SETTINGS)))


async def build_agent_config(app: Any, identity_or_settings: Any) -> dict[str, Any]:
    """Resolve the agent-facing config through the injected provider.

    *identity_or_settings* is normally the :class:`ResolvedDevice` snapshot from
    the carrier (so the provider can apply Go/Python capture ownership by device
    row); a plain mapping is still accepted for older callers/tests.

    A provider/DB failure degrades to the *safe defaults* projection instead of
    blocking the link, and is always logged (never silently swallowed).
    """

    if isinstance(identity_or_settings, Mapping):
        device_id = None
        device_settings: Mapping[str, Any] | None = identity_or_settings
    else:
        device_id = getattr(identity_or_settings, "device_id", None)
        raw_settings = getattr(identity_or_settings, "settings", None)
        device_settings = raw_settings if isinstance(raw_settings, Mapping) else {}

    provider = getattr(app.state, "agent_config_provider", None)
    database = getattr(app.state, "db", None)
    if provider is None or database is None:
        return fallback_agent_config()
    try:
        async with database.sessionmaker() as session:
            config = await provider(session, device_id, dict(device_settings or {}))
    except Exception as exc:  # noqa: BLE001 - link must survive a settings read failure
        log.warning("agent config provider failed (%s); using safe defaults", exc)
        return fallback_agent_config()
    return _with_default_route_cf_base_url(dict(config or {}))


__all__ = ["AgentConfigProvider", "build_agent_config", "fallback_agent_config"]
