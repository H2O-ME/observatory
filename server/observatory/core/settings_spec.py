"""Runtime (database-backed) setting specs — the one validator table.

This is the new home of the settings contract. ``console.settings`` persists these
rows; the agent-facing projection must go through :func:`public_view` **and** an
agent-safe whitelist, never through a raw load (A4).
"""

from __future__ import annotations

import logging
import re
from dataclasses import dataclass
from typing import Any, Literal

from .config import default_agent_base_url

log = logging.getLogger(__name__)

Kind = Literal["bool", "int", "str", "choice", "optional_str"]


@dataclass(frozen=True)
class Spec:
    kind: Kind
    default: Any
    minimum: int | None = None
    maximum: int | None = None
    choices: tuple[str, ...] = ()
    per_device: bool = False
    secret: bool = False
    agent_visible: bool = True
    description: str = ""


#: Every writable runtime setting. A key that is not here cannot be stored, and
#: a key that is here must have a consumer (C8; asserted by tests in W3).
SPECS: dict[str, Spec] = {
    # ---- capture -----------------------------------------------------------
    "capture_enabled": Spec("bool", True, per_device=True, description="采集总开关"),
    "capture_interval_s": Spec("int", 30, 5, 3600, per_device=True, description="采集间隔（秒）"),
    "capture_on_change_only": Spec("bool", False, per_device=True, description="仅画面变化时保存"),
    "capture_change_threshold": Spec("int", 8, 1, 64, per_device=True, description="画面变化阈值"),
    "jpeg_quality": Spec("int", 72, 30, 95, per_device=True, description="中间图质量"),
    "max_width": Spec("int", 1600, 320, 3840, per_device=True, description="最长边像素"),
    "thumb_width": Spec("int", 320, 96, 640, per_device=True, description="缩略图宽度"),
    "capture_scope": Spec("choice", "session", choices=("session", "console"), per_device=True, description="采集目标会话"),
    # 锁屏/登录界面采集与后端选择（0.3.56 起，Go 受控端消费；Python 受控端按白名单忽略未知键）。
    # 默认开启锁屏画面采集（用户决策：锁屏/登录界面也能看画面并远程解锁）；关闭时仅停用锁屏采屏，
    # 仍保留仅输入（control_input）远程解锁与 exec/文件能力。
    "lockscreen_capture_enabled": Spec(
        "bool",
        True,
        per_device=True,
        description="锁屏/登录界面画面采集（关闭后锁屏时仍可仅输入远程解锁）",
    ),
    "capture_backend": Spec(
        "choice",
        "auto",
        choices=("auto", "dxgi", "gdi"),
        per_device=True,
        description="桌面采集后端（auto=DXGI 优先自动回退 GDI；锁屏/登录界面固定走安全桌面采集）",
    ),
    # 锁屏自动空密码解锁（0.3.58 起 Go 受控端消费）：默认开启，可全局/单设备关闭；
    # 关闭后仍可通过实时控制的触控板模式手动解锁（有密码输密码，无密码留空）。
    "auto_unlock_enabled": Spec(
        "bool",
        True,
        per_device=True,
        description="锁屏时自动发送空密码解锁（关闭后仍可手动解锁）",
    ),
    # ---- transport ---------------------------------------------------------
    "poll_interval_s": Spec("int", 5, 2, 120, per_device=True, description="轮询间隔（秒）"),
    "transport_reprobe_s": Spec("int", 120, 30, 3600, per_device=True, description="向上探测间隔（秒）"),
    # ---- 非低延迟线路分流（0.3.65 Go 消费；截图/时间线上传优先 CF DoH+ECH，实时控制/主链路仍走 ESA） ----
    "route_upload_cf_enabled": Spec(
        "bool",
        True,
        per_device=True,
        description="截图/时间线上传优先走 Cloudflare（DoH+ECH 优选线路），连不上回退 ESA",
    ),
    "route_cf_preferred_domains": Spec(
        "str",
        "cn.cf.findping.net,cn-all-v4.cf.findping.net",
        per_device=True,
        description="CF 优选 IP 来源域名（逗号分隔，远程下发给受控端解析 A 记录）",
    ),
    "route_doh_urls": Spec(
        "str",
        "https://dns.alidns.com/resolve",
        per_device=True,
        description="DoH 查询地址（逗号分隔，按序容错，须 https://）",
    ),
    "route_cf_base_url": Spec(
        "str",
        "",
        per_device=True,
        description="CF 上传基础 URL（留空时由服务端按当前线路配置填充；受控端未收到前禁用 CF 上传分流）",
    ),
    "route_ech_mode": Spec(
        "choice",
        "auto",
        choices=("auto", "off", "require"),
        per_device=True,
        description="CF 线路 ECH 模式（auto=默认开 ECH，失败回普通 TLS 再回 ESA；require=强制 ECH，失败直接回 ESA）",
    ),
    # ---- live control ------------------------------------------------------
    "control_enabled": Spec("bool", True, per_device=True, description="允许实时控制"),
    "control_fps": Spec("int", 8, 1, 15, per_device=True, description="实时画面帧率"),
    "control_quality": Spec("int", 40, 20, 85, per_device=True, description="实时画面质量"),
    "control_max_width": Spec("int", 1024, 320, 3840, per_device=True, description="实时画面最长边像素"),
    # ---- file manager ------------------------------------------------------
    "file_write_enabled": Spec("bool", True, per_device=True, description="允许写入文件"),
    "file_upload_max_mb": Spec("int", 512, 1, 8192, per_device=True, description="单文件上传上限（MB）"),
    # ---- remote exec (0.3.18) ----------------------------------------------
    # 0.3.19 起默认开启（用户决策：所有设备默认可被本地 agent 执行命令）；
    # 单台关闭用设备级设置覆盖 exec_enabled=false。agent 侧默认值仍保守
    # （DEFAULT_SETTINGS False），但命令只能经链路到达，离线设备不受影响。
    "exec_enabled": Spec("bool", True, per_device=True, description="允许远程命令执行（SYSTEM 身份）"),
    # ---- updates -----------------------------------------------------------
    "auto_update": Spec("bool", True, per_device=True, description="允许自动更新"),
    # Go 伴生受控端功能切换（0.3.31 起）：每台主机可逐个功能灰度切到同机 Go
    # 版执行（exec/files/control/screenshot/timeline/update/uninstall，逗号
    # 分隔）。留空 = 全部由现有 Python 受控端执行（默认）。服务端路由层保证
    # 同一功能任一时刻只有一个执行者，不下发两端、失败不自动重放。
    # timeline=周期采屏/时间线帧归属 Go：服务端同时把 Python 主机行
    # capture_enabled 派生为 false、Go 伴生行派生为 true，防止两端同时抓屏。
    "go_features": Spec(
        "str",
        "",
        per_device=True,
        agent_visible=False,
        description="由 Go 伴生受控端接管的功能（逗号分隔；timeline=周期采屏归属 Go；留空=全部由 Python 版执行）",
    ),
    # 灰度发布（Go 受控端并存 / 新版本分批）：非空时自动更新只推给名单内设备，
    # 先在灰度设备验证再清空名单全量。服务端门控，不下发给受控端。
    "update_rollout_uids": Spec(
        "str",
        "",
        agent_visible=False,
        description="灰度更新设备名单（设备 UID，逗号分隔；留空=全部设备）",
    ),
    # 校内推流器托管节点名单（仅 Go 受控端消费）：只有名单内的设备才下发推流器组件
    # 与配置，其余设备即使收到空配置也不运行推流器，避免非校内机器打 DSS 请求风暴。
    "dss_relay_uids": Spec(
        "str",
        "",
        agent_visible=False,
        description="校内推流器托管节点设备 UID 名单（逗号分隔；仅名单内 Go 受控端运行推流器，留空=不启用）",
    ),
    # 推流器云端下发 DSS 账号白名单（逗号分隔用户名）：留空=下发全部已配置 DSS 账号；
    # 设白名单后云端 config 接口只返回名单内账号，推流器内存也只保留这些账号。
    "dss_relay_usernames": Spec(
        "str",
        "",
        agent_visible=False,
        description="推流器可用 DSS 账号白名单（逗号分隔，如 jxl0101,jxl0102；留空=全部账号）",
    ),
    # 校内推流器链路模式：auto=优先推流器，首帧/断流异常自动回退服务端直连；
    # direct=只用服务端本地 StreamHub/AudioHub 直连 RTSP。
    "dss_relay_mode": Spec(
        "choice",
        "auto",
        choices=("auto", "direct"),
        agent_visible=False,
        description="校内推流器链路模式（auto=优先推流器并自动回退直连；direct=仅服务端直连）",
    ),
    # ---- retention ---------------------------------------------------------
    "frame_retention_days": Spec("int", 14, 1, 365, description="画面保留天数"),
    "media_retention_interval_s": Spec("int", 300, 30, 86_400, description="媒体保留执行间隔（秒）"),
    "audit_retention_days": Spec("int", 180, 7, 3650, description="审计保留天数"),
    "command_retention_days": Spec("int", 30, 1, 365, description="命令保留天数"),
    "storage_quota_mb": Spec("int", 4096, 256, 1_048_576, description="数据卷配额（MB）"),
    "quota_target": Spec("int", 95, 50, 99, description="配额回收目标（百分比）"),
    # ---- archive -----------------------------------------------------------
    "archive_enabled": Spec("bool", False, description="归档到远端仓库"),
    "archive_repo": Spec("str", "", description="归档仓库 owner/name"),
    "archive_token": Spec("str", "", secret=True, agent_visible=False, description="归档仓库令牌"),
    "archive_branch": Spec("str", "main", description="归档分支"),
    "archive_path_prefix": Spec("str", "frames", description="归档路径前缀"),
    # ---- misc --------------------------------------------------------------
    "heartbeat_interval_s": Spec("int", 20, 5, 300, per_device=True, description="心跳间隔（秒）"),
    "install_script_note": Spec("str", "", description="安装页备注"),
    # 0.3.18：控制台长效 API 密钥（本地自动化用 Bearer 调用）。留空=禁用；
    # secret 不回显、绝不下发给受控端。
    "api_key": Spec("str", "", secret=True, agent_visible=False, description="控制台 API 密钥（留空禁用）"),
}

DEFAULT_SETTINGS: dict[str, Any] = {key: spec.default for key, spec in SPECS.items()}
WRITABLE: frozenset[str] = frozenset(SPECS)
PER_DEVICE_KEYS: frozenset[str] = frozenset(key for key, spec in SPECS.items() if spec.per_device)
SECRET_KEYS: frozenset[str] = frozenset(key for key, spec in SPECS.items() if spec.secret)
#: The only keys that may ever be sent to an agent (A4: no secrets, ever).
AGENT_VISIBLE_KEYS: frozenset[str] = frozenset(
    key for key, spec in SPECS.items() if spec.agent_visible and not spec.secret
)


class SettingsError(ValueError):
    """Raised when a caller submits a value outside the declared spec."""


def rollout_uids(raw: Any) -> set[str]:
    """Parse the update canary allowlist (comma/whitespace-separated UIDs)."""

    if isinstance(raw, (list, tuple, set)):
        parts = [str(item) for item in raw]
    else:
        text = str(raw or "")
        for separator in ("\n", ";", " ", "\t"):
            text = text.replace(separator, ",")
        parts = text.split(",")
    return {part.strip().upper() for part in parts if part.strip()}


def update_rollout_allows(values: dict[str, Any] | None, uid: str) -> bool:
    """Whether automatic updates may target *uid* (empty allowlist = everyone)."""

    allowed = rollout_uids((values or {}).get("update_rollout_uids", ""))
    return not allowed or str(uid or "").strip().upper() in allowed


def go_features(raw: Any) -> set[str]:
    """Parse the per-device Go-owned feature list (comma/whitespace-separated)."""

    if isinstance(raw, (list, tuple, set)):
        parts = [str(item) for item in raw]
    else:
        text = str(raw or "")
        for separator in ("\n", ";", " ", "\t"):
            text = text.replace(separator, ",")
        parts = text.split(",")
    return {part.strip().lower() for part in parts if part.strip()}


def normalize(key: str, value: Any) -> Any:
    """Coerce and range-check one setting value."""

    spec = SPECS.get(key)
    if spec is None:
        raise SettingsError(f"未知设置项: {key}")
    if value is None:
        raise SettingsError(f"{key} 不能为空")

    if spec.kind == "bool":
        if isinstance(value, bool):
            return value
        if isinstance(value, (int, float)):
            return bool(value)
        if isinstance(value, str):
            lowered = value.strip().lower()
            if lowered in {"1", "true", "yes", "on"}:
                return True
            if lowered in {"0", "false", "no", "off"}:
                return False
        raise SettingsError(f"{key} 需要布尔值")

    if spec.kind == "int":
        try:
            number = int(value)
        except (TypeError, ValueError) as exc:
            raise SettingsError(f"{key} 需要整数") from exc
        if spec.minimum is not None and number < spec.minimum:
            raise SettingsError(f"{key} 不能小于 {spec.minimum}")
        if spec.maximum is not None and number > spec.maximum:
            raise SettingsError(f"{key} 不能大于 {spec.maximum}")
        return number

    if spec.kind == "choice":
        text = str(value).strip()
        if text not in spec.choices:
            raise SettingsError(f"{key} 只能是 {'/'.join(spec.choices)}")
        return text

    if spec.kind == "optional_str":
        return str(value).strip()

    text = str(value).strip()
    if key == "route_cf_preferred_domains":
        parts = _split_csv(text)
        for part in parts:
            if not _DOMAIN_RE.match(part):
                raise SettingsError(f"{key} 含非法域名: {part}")
        return ",".join(parts)
    if key == "route_doh_urls":
        parts = _split_csv(text)
        for part in parts:
            if not part.lower().startswith("https://") or len(part) > 200 or " " in part:
                raise SettingsError(f"{key} 只接受 https:// 地址: {part}")
        return ",".join(parts)
    return text


_DOMAIN_RE = re.compile(r"^(?=.{1,253}$)[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$")


def _split_csv(text: str) -> list[str]:
    for sep in ("\n", ";", " ", "\t"):
        text = text.replace(sep, ",")
    return [part.strip() for part in text.split(",") if part.strip()]


def public_view(values: dict[str, Any]) -> dict[str, Any]:
    """Drop secrets before any value reaches a browser."""

    return {key: value for key, value in values.items() if key not in SECRET_KEYS}


def agent_view(values: dict[str, Any]) -> dict[str, Any]:
    """Project stored settings onto the agent-safe whitelist (A4)."""

    view = {key: value for key, value in values.items() if key in AGENT_VISIBLE_KEYS}
    if "route_cf_base_url" in view:
        value = str(view.get("route_cf_base_url") or "").strip()
        view["route_cf_base_url"] = value or default_agent_base_url()
    return view


def describe() -> dict[str, dict[str, Any]]:
    return {
        key: {
            "kind": spec.kind,
            "default": None if spec.secret else spec.default,
            "min": spec.minimum,
            "max": spec.maximum,
            "choices": list(spec.choices),
            "per_device": spec.per_device,
            "secret": spec.secret,
            "description": spec.description,
        }
        for key, spec in SPECS.items()
    }


__all__ = [
    "AGENT_VISIBLE_KEYS",
    "DEFAULT_SETTINGS",
    "PER_DEVICE_KEYS",
    "SECRET_KEYS",
    "SPECS",
    "WRITABLE",
    "SettingsError",
    "Spec",
    "agent_view",
    "describe",
    "go_features",
    "normalize",
    "public_view",
    "rollout_uids",
    "update_rollout_allows",
]