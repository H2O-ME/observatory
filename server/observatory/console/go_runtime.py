"""Agent-facing runtime config with Go/Python capture handoff.

Why this layer exists
---------------------
``settings_spec.agent_view`` projects stored settings; it cannot know *which*
implementation currently owns a host feature. Periodic capture is a background
loop on both agents, so switching it by command routing alone would leave the
other implementation capturing too (two grabbers + duplicate frames = the exact
"two versions fighting" failure). The server is the single owner of
``go_features``, therefore it derives one effective ``capture_enabled`` per row:

* Python host row: ``capture_enabled`` is forced false while ``timeline`` is
  listed in the host's ``go_features``;
* Go companion row: ``capture_enabled`` is true only while the host lists
  ``timeline`` (and the host's own capture switch is on). It also inherits the
  host's per-device settings (exec/file/capture knobs) so Go executes features
  under the same policy as the host it represents;
* Go-only device (no Python host row): follows its own settings.

Clearing ``timeline`` from ``go_features`` flips the two rows back on the next
config push (PATCH device pushes to both rows): Python resumes, Go stops.
"""

from __future__ import annotations

from typing import Any

from sqlalchemy.ext.asyncio import AsyncSession

from .. import presence
from ..core.settings_spec import go_features
from .companions import host_of_go
from .dto import device_safe_config

#: The go_features entry that transfers periodic screen capture / timeline frames.
CAPTURE_OWNERSHIP_FEATURE = "timeline"


def owns_periodic_capture(values: dict[str, Any] | None) -> bool:
    return CAPTURE_OWNERSHIP_FEATURE in go_features((values or {}).get("go_features", ""))


async def runtime_agent_config(
    session: AsyncSession,
    device: Any,
    effective: dict[str, Any],
) -> dict[str, Any]:
    """Return the agent-safe config actually delivered to *device*."""

    from .deps import store

    safe = device_safe_config(effective)
    if presence.is_go_agent(device):
        host = await host_of_go(session, device, include_uninstalled=True)
        if host is not None:
            host_effective = await store().effective(session, host.settings or {})
            safe = device_safe_config(host_effective)
            # Pure-Go operation (host row uninstalled): Go is the only remaining
            # capturer, so it follows host capture_enabled directly.
            if host.uninstalled_at_ms:
                safe["capture_enabled"] = bool(host_effective.get("capture_enabled", True))
            else:
                owns = owns_periodic_capture(host_effective)
                safe["capture_enabled"] = bool(host_effective.get("capture_enabled", True)) and owns
        else:
            safe["capture_enabled"] = bool(effective.get("capture_enabled", True))
        _apply_capture_runtime_knobs(safe)
        return safe
    owns = not owns_periodic_capture(effective)
    safe["capture_enabled"] = bool(effective.get("capture_enabled", True)) and owns
    _apply_capture_runtime_knobs(safe)
    return safe


def _apply_capture_runtime_knobs(safe: dict[str, Any]) -> None:
    """保证下发给受控端的采集/线路键取值在受支持范围内（Python 端忽略未知键）。"""

    backend = str(safe.get("capture_backend") or "auto").strip().lower()
    safe["capture_backend"] = backend if backend in ("auto", "dxgi", "gdi") else "auto"
    safe["lockscreen_capture_enabled"] = bool(safe.get("lockscreen_capture_enabled", True))
    safe["auto_unlock_enabled"] = bool(safe.get("auto_unlock_enabled", True))
    # 线路分流键仅在值已存在于下发配置中时规范化，不注入额外键（默认由 settings_spec 提供）。
    if "route_upload_cf_enabled" in safe:
        safe["route_upload_cf_enabled"] = bool(safe["route_upload_cf_enabled"])
    if "route_cf_preferred_domains" in safe:
        safe["route_cf_preferred_domains"] = str(safe["route_cf_preferred_domains"] or "").strip()
    if "route_doh_urls" in safe:
        safe["route_doh_urls"] = str(safe["route_doh_urls"] or "").strip()
    if "route_cf_base_url" in safe:
        safe["route_cf_base_url"] = str(safe["route_cf_base_url"] or "").strip()
    if "route_ech_mode" in safe:
        ech_mode = str(safe["route_ech_mode"] or "auto").strip().lower()
        safe["route_ech_mode"] = ech_mode if ech_mode in ("auto", "off", "require") else "auto"


__all__ = [
    "CAPTURE_OWNERSHIP_FEATURE",
    "owns_periodic_capture",
    "runtime_agent_config",
]