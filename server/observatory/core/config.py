"""Single source of runtime configuration and product version.

Every environment knob is read here (``OBS_`` prefix) and nowhere else. Keys
that used to exist but were never consumed (``frames_per_bucket``,
``max_upload_bytes``) were deleted instead of being kept as placebo (C8).

Domain defaults live in this module only (A23); any other module that needs a
hostname/URL reads it from :class:`Settings`.
"""

from __future__ import annotations

import os
import re
from functools import lru_cache
from pathlib import Path

from pydantic import Field, field_validator
from pydantic_settings import BaseSettings, SettingsConfigDict

PRODUCT = "Observatory"
FALLBACK_VERSION = "0.3.68"
VERSION_RE = re.compile(r"^\d+\.\d+\.\d+$")

#: Lowest agent build that may replace itself through the v3 update path (A3/A18).
#: 0.3.0 is the first protocol-v3 build with sha256-verified, prechecked,
#: rollback-capable self-update; older updaters are reached only by reinstall.
MIN_SELF_UPDATE_VERSION = "0.3.0"

DEFAULT_CONSOLE_HOST = "control.tianhw.top"
DEFAULT_AGENT_HOSTS = "observatory.123423.xyz,control.tianhw.top"


def default_agent_base_url() -> str:
    """Default agent-facing origin derived from ``DEFAULT_AGENT_HOSTS``.

    Used to fill ``route_cf_base_url`` when the stored value is empty; keeping
    the hostname here (A23) means settings_spec/agent_config never hardcode it.
    """

    first = next((part.strip() for part in DEFAULT_AGENT_HOSTS.split(",") if part.strip()), "")
    return f"https://{first}" if first else ""


def _default_data_dir() -> Path:
    env = os.environ.get("OBS_DATA_DIR")
    if env:
        return Path(env)
    if Path("/data").exists():
        return Path("/data")
    return Path(__file__).resolve().parent.parent.parent / ".localdata"


class Settings(BaseSettings):
    """Environment-backed settings; instantiate through :func:`get_settings`."""

    model_config = SettingsConfigDict(
        env_prefix="OBS_",
        env_file=(".env", "server/.env"),
        env_file_encoding="utf-8",
        extra="ignore",
        case_sensitive=False,
    )

    # ---- identity / secrets -------------------------------------------------
    secret_key: str = "change-me-in-production"
    admin_password: str = "change-me-in-production"
    session_ttl_minutes: int = Field(default=720, ge=5, le=60 * 24 * 7)

    # ---- storage ------------------------------------------------------------
    data_dir: Path = Field(default_factory=_default_data_dir)
    db_filename: str = "observatory.db"
    max_frame_bytes: int = Field(default=6 * 1024 * 1024, ge=64 * 1024)

    # ---- Dahua DSS live video (credentials only via OBS_DSS_* env) -----------
    dss_api_base: str = ""
    dss_username: str = ""
    dss_password: str = ""
    dss_accounts_json: str = ""
    dss_rtsp_tunnel_host: str = ""
    dss_local_bridge_port: int = Field(default=19100, ge=1024, le=65535)
    dss_stream_fps: int = Field(default=2, ge=1, le=10)
    dss_stream_width: int = Field(default=640, ge=160, le=1920)

    # ---- domains (A11/A23) --------------------------------------------------
    console_host: str = DEFAULT_CONSOLE_HOST
    agent_hosts: str = DEFAULT_AGENT_HOSTS
    # F52: agent 域在首位——设备的 WS/长轮询/帧/包下载全走列表第一个可达地址，
    # console 域排前面会把设备流量全部压到控制台域，分域减压失效。
    public_base_urls: str = f"https://observatory.123423.xyz,https://{DEFAULT_CONSOLE_HOST}"
    trust_forwarded_for: bool = False
    allow_loopback_console: bool = True

    # ---- link / presence (spec §4.1) ---------------------------------------
    heartbeat_interval_s: int = Field(default=20, ge=5, le=300)
    poll_hold_s: int = Field(default=20, ge=1, le=20)
    agent_offline_after_s: int = Field(default=120, ge=20, le=3600)
    capture_stale_s: int = Field(default=180, ge=10, le=3600)
    outbox_max_messages: int = Field(default=256, ge=16, le=4096)
    seen_cache_ttl_s: int = Field(default=300, ge=30, le=3600)
    seen_cache_max: int = Field(default=10_000, ge=100, le=1_000_000)

    # ---- timeout budget (spec §5.4, written once) --------------------------
    max_command_deadline_ms: int = Field(default=25_000, ge=1_000, le=120_000)
    command_timeout_files_ms: int = Field(default=25_000, ge=1_000)
    command_timeout_update_ms: int = Field(default=60_000, ge=1_000)
    command_timeout_uninstall_ms: int = Field(default=60_000, ge=1_000)
    command_timeout_sysinfo_ms: int = Field(default=60_000, ge=1_000)
    #: 0.3.18：exec 的基础预算（真正预算在 create_command 里按 payload 的
    #: timeout_s 派生，这里只是 payload 异常时的下限兜底）。
    command_timeout_exec_ms: int = Field(default=110_000, ge=1_000)
    command_timeout_default_ms: int = Field(default=20_000, ge=1_000)

    # ---- security -----------------------------------------------------------
    login_rate_limit: int = Field(default=8, ge=1)
    login_rate_window_s: int = Field(default=300, ge=10)
    #: Legacy single bucket; still the window for the enrolment limiters below and
    #: the shared install-script limiter. Kept so existing ``.env`` files keep
    #: working (C8 does not require deleting a key that still has a consumer).
    enroll_rate_limit: int = Field(default=20, ge=1)
    enroll_rate_window_s: int = Field(default=300, ge=10)
    #: P1 (0.4.0) enrolment is a three-tier *sliding window* limiter. None of
    #: these is a ban: a bucket only counts recent requests and expires by itself.
    #:
    #: * per source IP — deliberately looser than the old 20/300 s because one NAT
    #:   can install a whole fleet in a single maintenance window;
    #: * per UID — stops rotation storms and runaway re-registration loops;
    #: * global — a backstop against distributed scanning, sized for a fleet-wide
    #:   reinstall with headroom.
    enroll_ip_rate_limit: int = Field(default=120, ge=1)
    enroll_uid_rate_limit: int = Field(default=6, ge=1)
    enroll_global_rate_limit: int = Field(default=600, ge=1)
    #: How long a *superseded* device token stays accepted (0 disables it). The
    #: window exists so an enrolment whose response was lost can be retried with
    #: the old token instead of locking the device out; it is not a ban either.
    #: Must comfortably exceed the agent's re-auth backoff ceiling (~1h): if the
    #: server is unreachable for a publish window right after a rotation, a 600s
    #: grace locked rotated devices out permanently (proof_required death loop).
    token_rotate_grace_s: int = Field(default=7200, ge=0, le=86_400)
    #: P2: how long an accepted uninstall command may stay unconfirmed. On expiry
    #: the command becomes ``unconfirmed`` ("outcome unknown") and the device
    #: record is kept — a silent network is not evidence that the purge ran.
    uninstall_ack_timeout_s: int = Field(default=600, ge=60, le=86_400)
    #: P3: remove the device's activity record once an uninstall is *confirmed*.
    #: Off keeps the old "mark as uninstalled and wait for an operator" behaviour.
    uninstall_auto_purge_device: bool = True
    #: Optional deployment-level admission key (empty = open enrolment, the
    #: default). It only gates *creating a brand-new device row*; credential
    #: rotation/recovery of an already-known device never requires it, so key
    #: rotation cannot knock a running fleet offline. It is not a device token.
    enroll_key: str = ""
    link_rate_limit: int = Field(default=240, ge=1)
    link_rate_window_s: int = Field(default=60, ge=1)
    #: Per-IP backstop: rotating tokens cannot escape one address's bucket.
    link_ip_rate_limit: int = Field(default=1200, ge=1)

    # ---- behaviour ----------------------------------------------------------
    log_level: str = "INFO"
    housekeeping_interval_s: int = Field(default=20, ge=5, le=3600)
    #: 0.3.22：下行投递停滞看门狗（秒）。会话 outbox 里最老的未确认下行超过该
    #: 时长 → 判定这条会话投递停滞（僵尸 WS/设备消费停摆），断开逼设备重连、
    #: 新会话 replay_pending 重投。阈值必须高于最长的正常命令预算（exec 最长
    #: 600s + 回执 transit），否则长命令执行期间会被误断；0 = 关闭。
    downlink_stall_close_s: int = Field(default=900, ge=0, le=86400)

    @field_validator("data_dir", mode="before")
    @classmethod
    def _expand_data_dir(cls, value: object) -> object:
        if isinstance(value, str):
            return Path(os.path.expandvars(os.path.expanduser(value)))
        return value

    # -- derived: domains -----------------------------------------------------
    @property
    def console_hosts(self) -> list[str]:
        return _split(self.console_host)

    @property
    def agent_host_list(self) -> list[str]:
        hosts = _split(self.agent_hosts)
        for host in self.console_hosts:
            if host not in hosts:
                hosts.append(host)
        return hosts

    @property
    def base_urls(self) -> list[str]:
        urls = [url.rstrip("/") for url in _split(self.public_base_urls) if url.strip()]
        if not urls:
            urls = [f"https://{host}" for host in self.agent_host_list]
        return urls

    # -- derived: thresholds (presence must not hardcode these) --------------
    @property
    def ws_stale_ms(self) -> int:
        return 3 * self.heartbeat_interval_s * 1000

    @property
    def poll_stale_ms(self) -> int:
        return self.poll_hold_s * 1000 + 60_000

    @property
    def offline_after_ms(self) -> int:
        return self.agent_offline_after_s * 1000

    @property
    def capture_stale_ms(self) -> int:
        return self.capture_stale_s * 1000

    def command_timeout_ms(self, kind: str) -> int:
        """Raw per-type cap from §5.4, before the global deadline ceiling."""

        return {
            "files": self.command_timeout_files_ms,
            "update": self.command_timeout_update_ms,
            "uninstall": self.command_timeout_uninstall_ms,
            "sysinfo": self.command_timeout_sysinfo_ms,
            "exec": self.command_timeout_exec_ms,
        }.get(kind, self.command_timeout_default_ms)

    # -- storage layout -------------------------------------------------------
    @property
    def db_path(self) -> Path:
        return self.data_dir / self.db_filename

    @property
    def frames_dir(self) -> Path:
        return self.data_dir / "frames"

    @property
    def thumbs_dir(self) -> Path:
        return self.data_dir / "thumbs"

    @property
    def packages_dir(self) -> Path:
        return self.data_dir / "packages"

    @property
    def staging_dir(self) -> Path:
        return self.data_dir / "staging"

    @property
    def tmp_dir(self) -> Path:
        return self.data_dir / "tmp"

    @property
    def transfers_dir(self) -> Path:
        """服务端暂存的设备文件取回（24h 保留，独立目录）。

        刻意不复用 ``tmp_dir``/``staging_dir``：那两处会被媒体保留策略的孤儿与
        ``.part`` 清扫扫到，取回文件必须有独立目录，清扫范围才能各管各的。
        """

        return self.data_dir / "transfers"

    @property
    def webui_dir(self) -> Path:
        return self.data_dir / "webui"

    @property
    def backups_dir(self) -> Path:
        return self.data_dir / "backups"

    def ensure_dirs(self) -> None:
        for path in (
            self.data_dir,
            self.frames_dir,
            self.thumbs_dir,
            self.packages_dir,
            self.staging_dir,
            self.tmp_dir,
            self.transfers_dir,
            self.backups_dir,
        ):
            path.mkdir(parents=True, exist_ok=True)


def _split(value: str) -> list[str]:
    seen: list[str] = []
    for item in (value or "").replace(";", ",").split(","):
        cleaned = item.strip().rstrip("/")
        if cleaned and cleaned not in seen:
            seen.append(cleaned)
    return seen


@lru_cache(maxsize=1)
def get_settings() -> Settings:
    settings = Settings()
    settings.ensure_dirs()
    return settings


def reset_settings_cache() -> None:
    """Testing helper: drop the cached settings object."""

    get_settings.cache_clear()


# ---------------------------------------------------------------- version -----
def _candidate_roots() -> list[Path]:
    here = Path(__file__).resolve()
    return [here.parent, here.parent.parent, here.parent.parent.parent, Path.cwd()]


def resolve_version() -> str:
    """Read ``VERSION`` walking up from this module; fall back to the constant."""

    for root in _candidate_roots():
        candidate = root / "VERSION"
        try:
            text = candidate.read_text(encoding="utf-8-sig").strip()
        except OSError:
            continue
        if VERSION_RE.match(text):
            return text
    return FALLBACK_VERSION


def parse_version(value: str) -> tuple[int, int, int]:
    text = (value or "").strip()
    if not VERSION_RE.match(text):
        raise ValueError(f"invalid version: {value!r}")
    major, minor, patch = text.split(".")
    return int(major), int(minor), int(patch)


def version_tuple(value: str | None = None) -> tuple[int, int, int]:
    return parse_version(value or resolve_version())


def is_newer(candidate: str, than: str | None = None) -> bool:
    try:
        other = parse_version(than) if than else version_tuple()
        return parse_version(candidate) > other
    except ValueError:
        return False


def can_self_update(current_version: str | None) -> bool:
    """True when *current_version* may apply a v3 update without bricking (A3).

    Unknown or malformed versions return ``False``: keeping an old agent running
    is always safer than offering an upgrade it cannot finish.
    """

    try:
        return parse_version(current_version or "0.0.0") >= parse_version(MIN_SELF_UPDATE_VERSION)
    except ValueError:
        return False


__all__ = [
    "DEFAULT_AGENT_HOSTS",
    "DEFAULT_CONSOLE_HOST",
    "FALLBACK_VERSION",
    "MIN_SELF_UPDATE_VERSION",
    "PRODUCT",
    "Settings",
    "VERSION_RE",
    "can_self_update",
    "default_agent_base_url",
    "get_settings",
    "is_newer",
    "parse_version",
    "reset_settings_cache",
    "resolve_version",
    "version_tuple",
]