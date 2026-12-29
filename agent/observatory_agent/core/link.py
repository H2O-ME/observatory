"""唯一链路：WebSocket 与 HTTP 长轮询只是同一份协议的**两个载体**。

0.2.10 的受控端有六条上行路径（WS 心跳 / WS 回执 / WS 事件 / HTTP 心跳 /
HTTP 轮询 / HTTP 回执）外加独立的 ``spool`` 重传；同样的事实有多份实现，
"修一个 bug 多一个 bug"。0.3.0 只保留这一条逻辑链路（规格 C1）：

    Link.send(kind, body)  ->  outbox  ->  载体（ws | http）  ->  服务端
    Link.recv()            <-  载体（ws | http）  <-  服务端下行信封
    Link.enqueue_frame()   ->  outbox  ->  POST /api/v1/agent/frames（唯一帧上传路径，C2）

两条载体的语义完全一致：同一套信封、同一个 outbox、同一套幂等 id。切换载体
（WS 掉线 → HTTP 长轮询；HTTP 稳定后指数探测 WS）只改变字节怎么走，不改变
任何行为，也不重放已确认消息。

设计要点：
- **载体选优**：WS 优先；WS 连不上/断开立刻降级到 HTTP；HTTP 稳定后按
  120s→1800s 指数探测 WS，成功后切回。
- **重连退避**：以 ``CarrierPolicy`` 这个**纯状态机**表达（时间由调用方传入），
  单测可直接断言 2,5,10,20,30,60,120 与 120,240,480,960,1800 两个序列。
- **心跳是信封类型**，不是独立端点循环：``Link`` 内部的心跳任务只是
  ``send("heartbeat", …)``，与回执/事件走完全相同的路径。
- **401 必须重新注册**（A17 受控端侧）：任何一次 AUTH 失败都会调用
  ``on_unauthorized`` 回调拿新令牌，然后回主链路；拿不到就退避重试。
- **GONE（410 / WS 4002）是终态**：设备已被服务端标记卸载，链路停下并通知
  调用方，不再重连。

IO/并发边界：``Link`` 自己持有 asyncio 任务（载体/帧上传/心跳）。除
``enqueue_frame`` 外所有公开方法都必须在该事件循环内调用；其它线程投递帧需要
``loop.call_soon_threadsafe``。纯逻辑（``CarrierPolicy``）与 IO 分离，便于测试。
"""

from __future__ import annotations

import asyncio
import logging
import os
import re
import ssl
import time
from collections import OrderedDict, deque
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, ClassVar, Final

import httpx

from .config import (
    DEFAULT_HEARTBEAT_INTERVAL_S,
    MAX_HEARTBEAT_INTERVAL_S,
    MIN_HEARTBEAT_INTERVAL_S,
    Clock,
    new_boot_id,
)
from .control_frame import merge_containers
from .envelope import (
    BATCH_MAX_ITEMS,
    Envelope,
    EnvelopeError,
    MAX_ENVELOPE_BYTES,
    build_uplink_batch,
    decode,
    decode_binary,
    encode_binary,
    is_known_type,
    parse_downlink_batch,
)
from .outbox import Outbox, OutboxEntry, OutboxFull, OutboxLimits

log = logging.getLogger(__name__)

DEVICE_TOKEN_HEADER: Final[str] = "X-Device-Token"

#: 协议端点（规格 §5.2）。
LINK_PATH: Final[str] = "/api/v1/agent/link"
FRAME_PATH: Final[str] = "/api/v1/agent/frames"
ENROLL_PATH: Final[str] = "/api/v1/agent/enroll"
WS_PATH: Final[str] = "/api/v1/agent/link"

#: 服务端 hold 20s，客户端超时 30s（规格 §5.3）。
HTTP_HOLD_S: Final[float] = 20.0
HTTP_TIMEOUT_S: Final[float] = 30.0
FRAME_TIMEOUT_S: Final[float] = 45.0
ENROLL_TIMEOUT_S: Final[float] = 30.0
CONNECT_TIMEOUT_S: Final[float] = 6.0

#: 安装包下载（0.3.26 还 0.3.17 的账）：全线路轮换失败后整体重试的轮数与退避
#: 基数（第 n 轮重试前退避 ``DOWNLOAD_BACKOFF_S * (n-1)`` 秒）。校园网差线路拉
#: 26.5MB 包时单轮全灭很常见（0.3.25 真机三楼两台同夜失败），不重试等于把更新
#: 成败押在一次传输上。
DOWNLOAD_ATTEMPTS: Final[int] = 6
DOWNLOAD_BACKOFF_S: Final[float] = 4.0
#: 单连接读空闲超时：30s 没有任何字节到达即判死断开，靠断点续传接力。旧实现
#: 整体 timeout=300s，线路中途停摆要干等 5 分钟才知道失败。
DOWNLOAD_READ_TIMEOUT_S: Final[float] = 30.0

WS_OPEN_TIMEOUT_S: Final[float] = 6.0
WS_MAX_MESSAGE_BYTES: Final[int] = 16 * 1024 * 1024

#: WS 关闭码（W1 服务端语义）：4401 令牌失效需重注册；4410 设备已卸载（终态，
#: 兼容旧服务端的 4002）；4429 被限流（可重连退避）。HTTP 对应 401/410/429。
WS_CLOSE_UNAUTHORIZED: Final[int] = 4401
WS_CLOSE_GONE: Final[int] = 4410
WS_CLOSE_GONE_LEGACY: Final[int] = 4002
WS_CLOSE_RATE_LIMITED: Final[int] = 4429

#: WS 失败后的重连退避序列；最后一项封顶重复使用。
RECONNECT_DELAYS_S: Final[tuple[float, ...]] = (2, 5, 10, 20, 30, 60, 120)
#: WS 断开后优先原地重试的短退避（0.3.27）：一次瞬时断链不应该让设备降级到
#: HTTP 干等 120s 才探测。三次都失败才落 HTTP；HTTP 阶段仍按原策略探测。
WS_FAST_RETRY_DELAYS_S: Final[tuple[float, ...]] = (1, 3, 5)
#: WS 稳定运行超过这么久，才认为"上一次断链已恢复"，重置快速重试计数。
WS_STABLE_S: Final[float] = 15.0
#: 单条控制帧的最长等待（0.3.16）：超过即视为拥塞丢帧，绝不拖住链路循环。
#: 注意：超时只放弃**等待**，绝不取消底层 ws.send——websockets 在写缓冲满时
#: 取消 send 会把整条连接弄坏（表现为 code=0 异常断开）。
CTRL_SEND_TIMEOUT_S: Final[float] = 8.0
#: ABR 发送耗时窗口：最近 8 次实际 ``ws.send`` 的毫秒均值（0.3.44）。
CTRL_SEND_SAMPLE_WINDOW: Final[int] = 8
#: 0.3.45：控制帧写缓冲水位闸（字节）。超过 24KB 先排空到 16KB 以下再写新帧，
#: 避免默认 64KB 高水位把 8~14 个小增量帧（2~3s 画面）藏在本地发送缓冲里。
CTRL_WRITE_HIGH_WATER_BYTES: Final[int] = 24 * 1024
CTRL_WRITE_LOW_WATER_BYTES: Final[int] = 16 * 1024
CTRL_WRITE_DRAIN_TIMEOUT_S: Final[float] = 1.5
#: HTTP 载体稳定后向上探测 WS 的间隔：120s 起 ×2，封顶 1800s。
PROBE_BASE_S: Final[float] = 120.0
PROBE_MAX_S: Final[float] = 1800.0
#: 帧上传失败的退避（帧走独立 HTTP 路径，不占用链路信封的退避）。
FRAME_RETRY_DELAYS_S: Final[tuple[float, ...]] = (1, 2, 5, 10, 30, 60)
#: HTTP 载体一轮若"秒回"，至少间隔这么久，避免空批把服务端打成短轮询。
MIN_HTTP_ROUND_S: Final[float] = 1.0
#: 下行信封队列容量：消费端（命令分发）卡住时给回压，不无限攒内存。
INBOX_MAX: Final[int] = 256
INBOX_PUT_TIMEOUT_S: Final[float] = 10.0
#: 401 后拿不到新令牌的首次等待时间（避免打爆注册端点）；F32 起作为指数退避
#: 的基数（15s→30s→…→3600s 封顶）。
REAUTH_RETRY_S: Final[float] = 15.0
#: F32：一次成功的重新注册结果在这么长时间内被并发的 401 直接复用，
#: 不再重复 enroll（三处载体同时 401 时只该打一次注册端点）。
REAUTH_RESULT_REUSE_S: Final[float] = 60.0
#: F32：重新注册连续失败的退避上限。
REAUTH_BACKOFF_MAX_S: Final[float] = 3600.0
#: 未知下行类型的日志上限：超过后每个类型只记一次，避免刷屏（仍可观测）。
UNKNOWN_TYPE_LOG_LIMIT: Final[int] = 32


# ------------------------------------------------------------------ 异常 ---
class LinkError(RuntimeError):
    """链路层错误的基类。``retryable`` 决定调用方是否应该重试。"""

    retryable: bool = True


class LinkUnavailable(LinkError):
    """载体/网络不可用（可重试）。"""


class LinkAuthError(LinkError):
    """令牌被拒（401/403）；需要重新注册（A17）。"""

    retryable = False


class LinkGoneError(LinkError):
    """设备已被服务端标记卸载（410 / WS 4002）：终态，不再重连。"""

    retryable = False


class LinkBadRequest(LinkError):
    """请求被服务端判定为非法（4xx，除 401/403/410/429）；重试无意义。"""

    retryable = False

    def __init__(self, message: str, *, msg_ids: tuple[str, ...] = ()) -> None:
        super().__init__(message)
        #: 触发这次拒绝的上行 id，便于调用方把它们从 outbox 里丢弃并记日志。
        self.msg_ids = msg_ids


class LinkRateLimited(LinkError):
    """被限流（429）；``retry_after_s`` 来自 ``Retry-After``。"""

    def __init__(self, message: str, *, retry_after_s: float = 5.0) -> None:
        super().__init__(message)
        self.retry_after_s = max(0.0, float(retry_after_s))


class LinkClosed(LinkError):
    """链路已关闭；承载任务的协程应正常退出。"""

    retryable = False


# ------------------------------------------------------- 纯退避状态机 ---
@dataclass
class CarrierPolicy:
    """载体升/降级的**纯**状态机：只存计数，不读时钟、不做 IO。

    调用方（``Link._carrier_loop`` / ``_run_http_phase``）在事件发生时喂给它
    "发生了一次失败/一次成功"，然后按返回的秒数安排下一次动作。这样退避逻辑
    独立于 asyncio，可直接单测。
    """

    reconnect_delays_s: tuple[float, ...] = RECONNECT_DELAYS_S
    ws_retry_delays_s: tuple[float, ...] = WS_FAST_RETRY_DELAYS_S
    probe_base_s: float = PROBE_BASE_S
    probe_max_s: float = PROBE_MAX_S
    _failure_index: int = field(default=0, init=False)
    _ws_retry_index: int = field(default=0, init=False)
    _probe_attempt: int = field(default=0, init=False)

    def next_reconnect_delay(self) -> float:
        """网络失败后的等待秒数：2,5,10,20,30,60,120,120,…"""

        if not self.reconnect_delays_s:
            return 0.0
        delay = self.reconnect_delays_s[min(self._failure_index, len(self.reconnect_delays_s) - 1)]
        self._failure_index += 1
        return delay

    def reset_after_connect(self) -> None:
        """通道成功工作一次后回到最短退避。"""

        self._failure_index = 0

    def next_ws_retry_delay(self) -> float | None:
        """WS 断开后原地重连的短退避；用尽后返回 ``None``（该落 HTTP 了）。"""

        if self._ws_retry_index >= len(self.ws_retry_delays_s):
            return None
        delay = self.ws_retry_delays_s[self._ws_retry_index]
        self._ws_retry_index += 1
        return delay

    def reset_ws_retry(self) -> None:
        """WS 已稳定运行或已切回 HTTP：下一次断链重新获得快速重试额度。"""

        self._ws_retry_index = 0

    def next_probe_delay(self) -> float:
        """下一次探测 WS 的间隔：base ×2 递增，封顶 ``probe_max_s``。"""

        delay = min(self.probe_base_s * (2.0**self._probe_attempt), self.probe_max_s)
        self._probe_attempt += 1
        return delay

    def reset_probe(self) -> None:
        self._probe_attempt = 0

    @property
    def probe_attempts(self) -> int:
        return self._probe_attempt


@dataclass(frozen=True, slots=True)
class CarrierChange:
    """载体切换事件（给服务层做状态上报用）。"""

    previous: str | None
    current: str | None
    reason: str
    at_ms: int

    def to_dict(self) -> dict[str, Any]:
        return {
            "previous": self.previous,
            "current": self.current,
            "reason": self.reason,
            "at_ms": self.at_ms,
        }


@dataclass(frozen=True, slots=True)
class _PendingControl:
    """尚未写出的控制帧（0.3.43：存 payload 以便增量容器按 seq/base 合并）。"""

    ts_ms: int
    payload: bytes


# ------------------------------------------------------ websockets 适配 ---
def _ws_connect_factory() -> tuple[Callable[..., Any], str]:
    """返回 ``(connect, 头参数名)``；兼容 websockets 13/14/15 三种 API。"""

    try:
        from websockets.asyncio.client import connect  # websockets >= 13

        return connect, "additional_headers"
    except ImportError:  # pragma: no cover - 旧版 websockets
        import websockets

        return websockets.connect, "extra_headers"


def _map_ws_error(exc: BaseException) -> LinkError:
    """把 websockets/OS 异常翻译成链路错误（401/410 是终态/鉴权，不做域名轮换）。"""

    try:
        from websockets.exceptions import ConnectionClosed, InvalidStatus, WebSocketException
    except ImportError:  # pragma: no cover - websockets 必定被 requirements 固定
        return LinkUnavailable(f"WS 错误: {exc}")

    if isinstance(exc, InvalidStatus):
        status = int(getattr(exc.response, "status_code", 0) or 0)
        if status in (401, 403):
            return LinkAuthError(f"WS 握手鉴权失败 HTTP {status}")
        if status == 410:
            return LinkGoneError("WS 握手被拒：设备已卸载（410）")
        return LinkUnavailable(f"WS 握手失败 HTTP {status}")
    if isinstance(exc, ConnectionClosed):
        code = 0
        received = getattr(exc, "rcvd", None)
        if received is not None:
            code = int(getattr(received, "code", 0) or 0)
        if code == WS_CLOSE_UNAUTHORIZED:
            return LinkAuthError("WS 被服务端以 4401 关闭：令牌失效")
        if code in (WS_CLOSE_GONE, WS_CLOSE_GONE_LEGACY):
            return LinkGoneError(f"WS 被服务端以 {code} 关闭：设备已卸载")
        if code == WS_CLOSE_RATE_LIMITED:
            return LinkRateLimited("WS 被服务端以 4429 关闭：触发限流", retry_after_s=5.0)
        return LinkUnavailable(f"WS 断开 code={code}")
    if isinstance(exc, (asyncio.TimeoutError, TimeoutError)):
        return LinkUnavailable("WS 连接超时")
    if isinstance(exc, OSError):
        return LinkUnavailable(f"WS 网络错误: {exc}")
    if isinstance(exc, WebSocketException):
        return LinkUnavailable(f"WS 协议错误: {exc}")
    return LinkUnavailable(f"WS 错误: {exc}")


def _tls_settings() -> tuple[bool | str, ssl.SSLContext | None]:
    """复用 0.2.10 的两个环境变量，保证现场自签证书机器升级后还能连。

    ``OBS_TLS_INSECURE=1`` 时 HTTP 与 WS 都跳过校验；``OBS_CA_BUNDLE`` 指定
    私有 CA。默认严格校验，不做静默降级。
    """

    if os.environ.get("OBS_TLS_INSECURE", "").strip().lower() in {"1", "true", "yes"}:
        context = ssl.create_default_context()
        context.check_hostname = False
        context.verify_mode = ssl.CERT_NONE
        return False, context
    bundle = os.environ.get("OBS_CA_BUNDLE", "").strip()
    if bundle:
        try:
            context = ssl.create_default_context(cafile=bundle)
        except (OSError, ssl.SSLError) as exc:
            log.warning("OBS_CA_BUNDLE 无法加载（%s），回退到系统 CA", exc)
            return bundle, None
        return bundle, context
    return True, None


# ------------------------------------------------------------------ Link ---
class Link:
    """唯一链路。所有上行/下行都必须经过它。"""

    def __init__(
        self,
        *,
        token: str = "",
        base_urls: list[str] | None = None,
        device_uid: str = "",
        agent_version: str = "",
        boot_id: str = "",
        clock: Clock | None = None,
        outbox: Outbox | None = None,
        outbox_limits: OutboxLimits | None = None,
        heartbeat_payload: Callable[[], Mapping[str, Any]] | None = None,
        on_carrier_change: Callable[[CarrierChange], None] | None = None,
        on_unauthorized: Callable[[], Awaitable[str | None]] | None = None,
        http_client: httpx.AsyncClient | None = None,
        ws_connector: Any | None = None,
        heartbeat_interval_s: int = DEFAULT_HEARTBEAT_INTERVAL_S,
        reconnect_delays_s: tuple[float, ...] | None = None,
        probe_base_s: float = PROBE_BASE_S,
        probe_max_s: float = PROBE_MAX_S,
        http_poll_interval_s: float = MIN_HTTP_ROUND_S,
    ) -> None:
        self._clock = clock or Clock()
        # 注意不能用 ``outbox or Outbox(...)``：Outbox 定义了 __len__，空队列是"假值"，
# 会把调用方注入的持久化 outbox 悄悄换成一份新的内存队列（W1 真机 e2e 踩到）。
        self._outbox = outbox if outbox is not None else Outbox(outbox_limits)
        self._token = str(token or "")
        self._base_urls = [url.rstrip("/") for url in (base_urls or []) if str(url).strip()]
        self._base_index = 0
        self._device_uid = str(device_uid or "")
        self._agent_version = str(agent_version or "")
        self._boot_id = str(boot_id or new_boot_id())
        self._heartbeat_interval_s = self._clamp_heartbeat(heartbeat_interval_s)
        self._heartbeat_payload = heartbeat_payload
        self._on_carrier_change = on_carrier_change
        self._on_unauthorized = on_unauthorized
        self._reconnect_delays_s = tuple(reconnect_delays_s or RECONNECT_DELAYS_S)
        self._probe_base_s = float(probe_base_s)
        self._probe_max_s = float(probe_max_s)
        #: A15 的 ``poll_interval_s``：HTTP 两轮之间的最小间隔（秒）。
        self._http_poll_interval_s = max(MIN_HTTP_ROUND_S, float(http_poll_interval_s))
        #: 测试注入点：``(url, **kwargs) -> awaitable connection``；默认用 websockets。
        self._ws_connector = ws_connector

        verify, ssl_context = _tls_settings()
        self._ssl_context = ssl_context
        self._owns_http = http_client is None
        self._http = http_client or httpx.AsyncClient(
            timeout=httpx.Timeout(HTTP_TIMEOUT_S, connect=CONNECT_TIMEOUT_S),
            verify=verify,
            # 不自动跟随重定向：httpx 不会剥离自定义 X-Device-Token 头，且可能
            # 把请求降到 http 明文；3xx 按普通 4xx 错误处理（线路不应重定向）。
            follow_redirects=False,
            limits=httpx.Limits(max_connections=8, max_keepalive_connections=4),
        )

        self._inbox: asyncio.Queue[Envelope | None] = asyncio.Queue(maxsize=INBOX_MAX)
        self._wake = asyncio.Event()
        self._wake_frame = asyncio.Event()
        self._carrier_event = asyncio.Event()
        self._tasks: list[asyncio.Task[Any]] = []
        self._closing = False
        self._closed = False
        self._carrier: str | None = None
        self._ws: Any = None
        # 线路徽标真实证据：只来自真实响应头/当前 socket，不按域名或配置猜测。
        self._ws_route: dict[str, Any] | None = None
        self._upload_route: dict[str, Any] | None = None
        #: 控制帧积压合并（0.3.16）：上行带宽小于帧率时，逐帧 ``await ws.send``
        #: 会把 keepalive pong 堵在 TCP 队列里 >20s，服务端按 ping 超时踢掉整条
        #: WS（真机 1011 keepalive ping timeout → 控制流断 + 降级轮询）。改为
        #: 每会话单槽最新帧 + 独立写任务：拥塞时丢旧帧保新帧，发送带超时上限。
        self._ctrl_pending: dict[str, _PendingControl] = {}
        self._ctrl_tasks: dict[str, asyncio.Task[Any]] = {}
        #: 每会话最多一帧在途（0.3.28）。写缓冲未排空前绝不再写下一帧；否则
        #: 超时后继续写会让帧在 socket 缓冲里无界堆积，keepalive ping 被挤在
        #: 队头，20s pong 超时后整条 WS 被判死。
        self._ctrl_inflight: dict[str, asyncio.Task[Any]] = {}
        self._ctrl_dropped = 0
        #: 0.3.45：每会话写缓冲排空等待耗时（ms）与是否排空超时，读后清零。
        self._ctrl_bp_ms: dict[str, tuple[float, bool]] = {}
        #: 0.3.44：ABR（自适应画质）信号——每会话最近若干次控制帧**实际发送**
        #: 毫秒数（8s 超时按上限计），以及自上次 ``control_health`` 查询以来的
        #: 新增丢帧数。服务进程用它判断上行带宽是否吃紧，动态升降 JPEG 质量。
        self._ctrl_send_ms: dict[str, deque[float]] = {}
        self._ctrl_drops_since: dict[str, int] = {}
        self._last_error = ""
        self._server_version = ""
        self._unknown_messages = 0
        self._unknown_types: set[str] = set()
        #: 已处理的最后一条**下行**信封 id。HTTP 批次请求的 ``last_ack_id`` 与
        #: WS 的 hello 都带它，服务端据此推进自己的下行 outbox（规格 §5.6）。
        #: 初值从 outbox 的持久化游标恢复，重启后不会让服务端重发已处理的下行。
        self._last_downlink_id = self._outbox.last_downlink_id
        #: 0.3.47：最近处理过的控制信封 id（防服务端可靠 outbox 重传导致重复 start）。
        self._seen_control_ids: OrderedDict[str, float] = OrderedDict()
        self._terminated = False
        #: F32：重新注册单飞（single-flight）。载体循环、帧循环、WS 探测三处
        #: 都会在 401 时并发调用 ``_reauth_or_wait``，没有互斥的话一次令牌失效
        #: 会变成三次并发注册，白白放大服务端与限流压力。
        self._reauth_lock = asyncio.Lock()
        #: 最近一次成功重新注册的失效时刻（``loop.time()`` 基准）；在此之前
        #: 并发的 401 直接复用结果。
        self._reauth_ok_until = 0.0
        #: 重新注册连续失败次数（驱动指数退避）。
        self._reauth_failures = 0

    # -- 只读状态 --------------------------------------------------------
    @property
    def carrier(self) -> str | None:
        return self._carrier

    @property
    def connected(self) -> bool:
        return self._carrier is not None

    @property
    def closed(self) -> bool:
        return self._closing

    def outbox_stats(self) -> dict[str, Any]:
        """上行队列统计（pending 数等）——卸载/更新前的"排空"等待用它。"""
        return dict(self._outbox.stats())

    @property
    def terminated(self) -> bool:
        """设备已被服务端标记卸载：调用方应停止服务并退出。"""

        return self._terminated

    @property
    def clock(self) -> Clock:
        return self._clock

    @property
    def outbox(self) -> Outbox:
        return self._outbox

    @property
    def last_error(self) -> str:
        return self._last_error

    @property
    def heartbeat_interval_s(self) -> int:
        return self._heartbeat_interval_s

    @property
    def pending_uplink(self) -> int:
        return self._outbox.pending_count

    @property
    def last_downlink_id(self) -> str:
        """已处理的最后一条下行信封 id（下行游标，与上行 outbox 的 ack 分离）。"""

        return self._last_downlink_id

    def set_token(self, token: str) -> None:
        self._token = str(token or "")

    def set_base_urls(self, urls: list[str]) -> None:
        cleaned = [str(url).rstrip("/") for url in urls if str(url).strip()]
        if cleaned:
            self._base_urls = cleaned
            self._base_index = 0

    def set_heartbeat_interval(self, seconds: int | float) -> int:
        self._heartbeat_interval_s = self._clamp_heartbeat(seconds)
        return self._heartbeat_interval_s

    @staticmethod
    def _clamp_heartbeat(seconds: int | float) -> int:
        try:
            value = int(seconds)
        except (TypeError, ValueError):
            return DEFAULT_HEARTBEAT_INTERVAL_S
        return max(MIN_HEARTBEAT_INTERVAL_S, min(MAX_HEARTBEAT_INTERVAL_S, value))

    def status(self) -> dict[str, Any]:
        return {
            "carrier": self._carrier,
            "connected": self.connected,
            "device_uid": self._device_uid,
            "agent_version": self._agent_version,
            "server_version": self._server_version,
            "heartbeat_interval_s": self._heartbeat_interval_s,
            "token_set": bool(self._token),
            "base_urls": list(self._base_urls),
            "outbox": self._outbox.stats(),
            "last_error": self._last_error,
            "unknown_messages": self._unknown_messages,
            "clock_offset_ms": self._clock.device_time_offset_ms,
        }

    # -- 生命周期 --------------------------------------------------------
    async def start(self) -> None:
        """启动载体/帧上传/心跳三个后台任务；重复调用无副作用。"""

        if self._tasks:
            return
        if self._closing:
            raise LinkClosed("链路已关闭，不能重新启动")
        # 0.3.49：清理历史 pong 风暴在 sqlite outbox 里留下的未确认积压，
        # 防止升级重启后先把几千条过期确认包回灌给服务端。
        purge = getattr(self._outbox, "purge_pong_backlog", None)
        if callable(purge):
            purge()
        loop = asyncio.get_running_loop()
        self._tasks = [
            loop.create_task(self._carrier_loop(), name="observatory-link-carrier"),
            loop.create_task(self._frame_loop(), name="observatory-link-frames"),
            loop.create_task(self._heartbeat_loop(), name="observatory-link-heartbeat"),
        ]

    async def close(self) -> None:
        """停止全部任务、关闭载体与 HTTP 客户端，并唤醒 ``recv()``。

        可重复调用；即使载体循环因 GONE 终态先退出，这里仍会释放 HTTP 连接等
        资源（``_terminate`` 只停止重连，不做 IO 清理）。
        """

        if self._closed:
            return
        self._closed = True
        self._closing = True
        self._wake.set()
        self._wake_frame.set()
        tasks = list(self._tasks)
        self._tasks.clear()
        for task in tasks:
            task.cancel()
        if tasks:
            await asyncio.gather(*tasks, return_exceptions=True)
        await self._close_ws()
        if self._owns_http:
            try:
                await self._http.aclose()
            except Exception as exc:  # noqa: BLE001 - 关闭失败无补救手段，但必须留痕
                log.warning("关闭 HTTP 客户端失败: %s", exc)
        self._set_carrier(None, "链路关闭")
        self._put_sentinel()

    def _put_sentinel(self) -> None:
        """给 ``recv()`` 投递关闭标记；队列满时清一条再放，不阻塞关闭流程。"""

        for _ in range(INBOX_MAX + 1):
            try:
                self._inbox.put_nowait(None)
                return
            except asyncio.QueueFull:
                try:
                    self._inbox.get_nowait()
                except asyncio.QueueEmpty:  # pragma: no cover - 竞态兜底
                    return

    # -- 收 --------------------------------------------------------------
    async def recv(self) -> Envelope:
        """阻塞取下一个下行信封；链路关闭时抛 ``LinkClosed``。

        协议级类型（``ping``/``pong``）在内部消化，不会交给调用方；未知类型
        记日志后丢弃（"忽略且可观测"）。
        """

        item = await self._inbox.get()
        if item is None:
            raise LinkClosed("链路已关闭")
        return item

    async def wait_carrier_change(self, timeout: float | None = None) -> str | None:
        """等待一次载体切换事件；返回切换后的载体名，超时返回 ``None``。"""

        self._carrier_event.clear()
        try:
            await asyncio.wait_for(self._carrier_event.wait(), timeout=timeout)
        except asyncio.TimeoutError:
            return None
        return self._carrier

    # -- 发 --------------------------------------------------------------
    async def send(
        self,
        kind: str,
        body: Mapping[str, Any] | None = None,
        *,
        ts_ms: int | None = None,
        msg_id: str | None = None,
    ) -> str:
        """把一条上行信封放进 outbox 并唤醒载体；返回信封 id（幂等键）。

        上行时间字段统一在这里补 ``device_time_ms``（C5），其余字段由调用方给。
        入队失败（outbox 满且策略为 reject）会抛 ``OutboxFull``：调用方必须记
        日志/上报，不允许悄悄吞掉。
        """

        if self._closing:
            raise LinkClosed("链路已关闭")
        now_ms = int(ts_ms) if ts_ms is not None else self._clock.device_now_ms()
        payload = dict(body or {})
        payload.setdefault("device_time_ms", now_ms)
        envelope = self._outbox.append_envelope(kind, payload, ts_ms=now_ms, msg_id=msg_id)
        self._wake.set()
        return envelope.id

    async def send_control_frame(
        self,
        session: str,
        payload: bytes,
        *,
        ts_ms: int | None = None,
    ) -> bool:
        """实时控制帧（二进制，仅 WS 载体）；HTTP 载体返回 ``False``。

        控制流是载体能力而不是协议语义：服务端在设备只有 HTTP 载体时不会下发
        ``control``，所以这里只记 debug 并拒绝，不排队、不改变链路状态。

        0.3.16：本方法**不再直接 ``await ws.send``**。真机事故——上行带宽低于
        帧率产出时，逐帧同步发送让 keepalive pong 排在帧数据后面 >20s，服务端
        以 ``1011 keepalive ping timeout`` 踢掉整条 WS，控制流随之中断、设备
        降级轮询。改为单槽最新帧 + 独立写任务：拥塞时丢旧帧保新帧（画面新鲜度
        优先于帧数），写任务带超时上限，绝不拖住链路循环。返回 ``True`` 表示
        "已接受入队"（拥塞丢弃计入计数）。
        """

        ws = self._ws
        if ws is None or self._carrier != "ws":
            log.debug("当前载体 %s 不支持二进制控制帧，丢弃 session=%s", self._carrier, session)
            return False
        now_ms = int(ts_ms) if ts_ms is not None else self._clock.device_now_ms()
        previous = self._ctrl_pending.get(session)
        if previous is not None:
            # 上一帧还在路上：用最新帧替换陈旧帧（画面只该看到最后一帧）。
            self._ctrl_dropped += 1
            self._ctrl_drops_since[session] = self._ctrl_drops_since.get(session, 0) + 1
            if self._ctrl_dropped % 40 == 1:
                log.warning("控制流拥塞，丢弃过期帧累计 %s（保最新帧）", self._ctrl_dropped)
            # 0.3.43：增量容器不能直接覆盖——把旧的未发补丁与新的合并成
            # 一条等价容器（同时最多只压缩到一格新基底+最新补丁）。
            merged = merge_containers(previous.payload, payload)
            if merged is not None:
                payload = merged
        self._ctrl_pending[session] = _PendingControl(ts_ms=now_ms, payload=payload)
        task = self._ctrl_tasks.get(session)
        if task is None or task.done():
            task = asyncio.create_task(self._ctrl_writer(session), name=f"observatory-ctrl-{session[:8]}")
            self._ctrl_tasks[session] = task
        return True

    async def _ctrl_writer(self, session: str) -> None:
        """会话控制帧写任务：串行发送最新帧，最多一帧在途。

        0.3.28：上一帧还卡在写缓冲里时**绝不写下一帧**。旧实现超时后放弃
        等待却继续写，慢上行下帧会在 socket 缓冲里无界堆积，keepalive ping
        被挤在队头 → 20s pong 超时 → 整条 WS 被本地判死（真机表现为控制
        结束十几秒后 code=0 闪断/降级）。
        """

        try:
            while True:
                inflight = self._ctrl_inflight.get(session)
                if inflight is not None and not inflight.done():
                    # 等待排空期间新帧只会替换 _ctrl_pending（单槽合并），
                    # 排空后循环重取，永远只发最新一帧。
                    await asyncio.wait({inflight})
                    continue
                pending = self._ctrl_pending.pop(session, None)
                if pending is None:
                    return
                ws = self._ws
                if ws is None or self._carrier != "ws":
                    self._ctrl_dropped += 1
                    return
                # 0.3.45：**写缓冲水位闸**。websockets 的 FlowControlMixin 默认
                # 高水位 64KB，增量小帧（4~10KB）要连塞 7~14 帧（2~3s 画面）才
                # 触发暂停——单槽合并与 ABR 全被架空。写新帧前先检查 transport
                # 未发出去的字节数：超过 24KB 先等它排到 16KB 以下（最多 1.5s），
                # 期间新帧只在 _ctrl_pending 合并，绝不继续往缓冲塞旧画面。
                bp_ms, bp_blocked = await self._wait_ctrl_write_buffer(ws)
                if bp_ms > 0 or bp_blocked:
                    self._ctrl_bp_ms[session] = (bp_ms, bp_blocked)
                # 等待排空期间若已切载体或连接被换，放弃这一帧。
                if self._ws is not ws or self._carrier != "ws":
                    self._ctrl_dropped += 1
                    self._ctrl_drops_since[session] = self._ctrl_drops_since.get(session, 0) + 1
                    return
                try:
                    blob = encode_binary(
                        {"t": "ctrl", "session": str(session), "ts_ms": pending.ts_ms},
                        pending.payload,
                    )
                    # 0.3.27：**绝不取消**底层 ws.send。websockets 在写缓冲已满
                    # 时被取消会把整条连接判死。超时只放弃等待，发送任务继续；
                    # 连接真死了由载体循环/keepalive 负责收尾。
                    send_task = asyncio.ensure_future(ws.send(blob))
                    self._ctrl_inflight[session] = send_task
                    send_task.add_done_callback(lambda task: self._forget_ctrl_send(session, task))
                    send_started = time.monotonic()
                    try:
                        await asyncio.wait_for(
                            asyncio.shield(send_task), timeout=CTRL_SEND_TIMEOUT_S
                        )
                        # 0.3.44：ABR 用的真实发送耗时（含排队在写缓冲的时间）。
                        self._record_ctrl_send(session, (time.monotonic() - send_started) * 1000.0)
                    except asyncio.TimeoutError:
                        self._ctrl_dropped += 1
                        self._ctrl_drops_since[session] = self._ctrl_drops_since.get(session, 0) + 1
                        # 超时按上限计入——这是最重的拥塞信号，ABR 会立刻降档。
                        self._record_ctrl_send(session, CTRL_SEND_TIMEOUT_S * 1000.0)
                        log.warning(
                            "控制帧发送超过 %.0fs 未完成，暂停后续帧直到排空 session=%s",
                            CTRL_SEND_TIMEOUT_S,
                            session,
                        )
                        return
                except asyncio.CancelledError:
                    raise
                except Exception as exc:  # noqa: BLE001 - 帧丢失只影响实时画面，链路会自愈
                    self._ctrl_dropped += 1
                    self._ctrl_drops_since[session] = self._ctrl_drops_since.get(session, 0) + 1
                    log.warning("控制帧发送失败 session=%s: %s", session, exc)
                    return
        finally:
            self._ctrl_tasks.pop(session, None)

    def _forget_ctrl_send(self, session: str, task: asyncio.Task[Any]) -> None:
        """在途帧结束：清槽并吞掉异常（连接真死了由载体循环观测）。"""

        if self._ctrl_inflight.get(session) is task:
            self._ctrl_inflight.pop(session, None)
        if not task.cancelled():
            task.exception()

    def _record_ctrl_send(self, session: str, elapsed_ms: float) -> None:
        """记录一次控制帧发送耗时（ABR 窗口，0.3.44）。"""

        samples = self._ctrl_send_ms.get(session)
        if samples is None:
            samples = deque(maxlen=CTRL_SEND_SAMPLE_WINDOW)
            self._ctrl_send_ms[session] = samples
        samples.append(max(0.0, elapsed_ms))

    async def _wait_ctrl_write_buffer(self, ws: Any) -> tuple[float, bool]:
        """写新控制帧前排空本地 socket 写缓冲（0.3.45 抗 bufferbloat）。

        返回 ``(等待毫秒数, 是否超时仍未排空)``；缓冲本就低于高水位时返回 ``(0, False)``。
        """

        transport = getattr(ws, "transport", None)
        get_size = getattr(transport, "get_write_buffer_size", None)
        if not callable(get_size):
            return 0.0, False
        try:
            size = int(get_size())
        except Exception:  # noqa: BLE001 - 假 ws / 关闭中的 transport
            return 0.0, False
        if size <= CTRL_WRITE_HIGH_WATER_BYTES:
            return 0.0, False
        started = time.monotonic()
        deadline = started + CTRL_WRITE_DRAIN_TIMEOUT_S
        while not self._closing and time.monotonic() < deadline:
            try:
                size = int(get_size())
            except Exception:  # noqa: BLE001
                break
            if size <= CTRL_WRITE_LOW_WATER_BYTES:
                break
            await asyncio.sleep(0.02)
        elapsed_ms = (time.monotonic() - started) * 1000.0
        try:
            still_high = int(get_size()) > CTRL_WRITE_HIGH_WATER_BYTES
        except Exception:  # noqa: BLE001
            still_high = False
        return elapsed_ms, still_high

    def control_health(self, session: str) -> tuple[float | None, int]:
        """该会话的 ABR 信号：``(最近发送/背压耗时的均值毫秒, 自上次查询以来的新增丢帧)``。

        没有任何样本时均值返回 ``None``；背压与丢帧读后清零。载体断开/租约
        结束时清空，重连后从新样本重新评估。
        """

        samples = self._ctrl_send_ms.get(session)
        combined = list(samples) if samples else []
        bp = self._ctrl_bp_ms.pop(session, None)
        drops = self._ctrl_drops_since.pop(session, 0)
        # 0.3.45：写缓冲排空等待是真实上行压力——把排空耗时计入均值；
        # 若等到 1.5s 都没排完，按一次丢帧让 ABR 立即降档。
        if bp is not None:
            bp_ms, bp_blocked = bp
            combined.append(bp_ms)
            if bp_blocked:
                drops += 1
        avg_ms: float | None = sum(combined) / len(combined) if combined else None
        return avg_ms, drops

    def drop_control_frames(self, session: str) -> None:
        """租约结束后丢弃尚未发出的控制帧（在途的那一帧无法撤回）。"""

        self._ctrl_pending.pop(session, None)
        self._ctrl_send_ms.pop(session, None)
        self._ctrl_drops_since.pop(session, None)
        self._ctrl_bp_ms.pop(session, None)

    def _reset_control_senders(self) -> None:
        """载体切换/断开时清掉在途控制帧与写任务（0.3.16）。"""

        self._ctrl_pending.clear()
        self._ctrl_inflight.clear()
        for task in list(self._ctrl_tasks.values()):
            task.cancel()
        self._ctrl_tasks.clear()
        self._ctrl_send_ms.clear()
        self._ctrl_drops_since.clear()
        self._ctrl_bp_ms.clear()

    def enqueue_frame(
        self,
        payload: bytes,
        *,
        device_ts_ms: int | None = None,
        session_id: int = 0,
        kind: str = "screen",
        frame_id: str | None = None,
        width: int = 0,
        height: int = 0,
        score: int = 0,
    ) -> str:
        """入队一帧（唯一的帧上传路径，C2）；返回 ``X-Frame-Id``。

        帧与链路载体无关：无论当前是 WS 还是 HTTP，帧都从 outbox 走
        ``POST /api/v1/agent/frames``。``device_ts_ms`` 是设备采集时刻（服务端
        另有接收时间 ``ts_ms``，见规格 §6bis）。
        """

        if self._closing:
            raise LinkClosed("链路已关闭")
        captured_ms = int(device_ts_ms) if device_ts_ms is not None else self._clock.device_now_ms()
        identifier = self._outbox.append_frame(
            payload,
            ts_ms=captured_ms,
            session_id=int(session_id),
            kind=str(kind),
            frame_id=frame_id,
            width=int(width),
            height=int(height),
            score=int(score),
        )
        self._wake_frame.set()
        return identifier

    # ---------------------------------------------------------- 更新包下载 ---
    async def download_package(self, version: str, destination: Path) -> Path:
        """下载指定版本的受控端安装包到 ``destination``（更新链路唯一的下载实现）。

        只负责**传输**：sha256 校验由 ``tasks/update.stage_update`` 在下载完成后做
        （A3 的唯一校验点），这里不重复实现一套校验逻辑（也因此传输层不需要边下
        边算摘要，截断/损坏都由最终 sha256 兜底）。

        0.3.26（0.3.17 遗留账）：单次 GET 裸拉 26.5MB 包在差线路上成败全凭运气
        （0.3.25 发布夜三楼两台设备同报"全部线路不可达"）。现在三层防护：

        * 每轮尝试内 ``_request`` 照旧做全线路轮换；全灭后退避进入下一轮，
          共 :data:`DOWNLOAD_ATTEMPTS` 轮；
        * 已下载字节持久在 ``.part`` 文件里，重试带 ``Range`` 头断点续传——
          服务端 206 从断点接着拉；回 200（不支持 Range / 偏移不符）则推倒重来；
        * 单连接读空闲 :data:`DOWNLOAD_READ_TIMEOUT_S` 秒即断开重试，不再死等
          300s。中途断流保留 ``.part``，只有 4xx/5xx 语义错误和写盘失败才立即失败。
        """

        if not version:
            raise LinkBadRequest("下载安装包缺少版本号")
        # 路径穿越防护（Mimosa）：version 来自服务端下行，进 URL 与本地文件名前
        # 必须过严格白名单（只认 x.y.z），畸形值直接拒绝而不是拼进路径。
        if not re.fullmatch(r"\d+\.\d+\.\d+", str(version)):
            raise LinkBadRequest(f"非法安装包版本号: {version!r}")
        target = Path(destination)
        if ".." in target.parts:
            raise LinkBadRequest("安装包目标路径非法（含 .. 段）")
        # 0.3.23 复查加固：目标路径本身也规范化，写盘与 os.replace 全部使用
        # 解析后的绝对路径，杜绝任何非规范形式参与 IO。
        target = target.resolve()
        base_dir = target.parent
        target.parent.mkdir(parents=True, exist_ok=True)
        temporary = target.with_suffix(target.suffix + ".part").resolve()
        if not (temporary.is_relative_to(base_dir) and target.is_relative_to(base_dir)):
            raise LinkBadRequest("安装包目标路径越出目标目录")
        offset = temporary.stat().st_size if temporary.is_file() else 0
        if offset:
            log.info("发现半截安装包 %s（%s 字节），尝试断点续传", temporary.name, offset)
        last_error = "无进展"
        for attempt in range(1, max(1, DOWNLOAD_ATTEMPTS) + 1):
            if attempt > 1:
                delay = DOWNLOAD_BACKOFF_S * (attempt - 1)
                log.warning(
                    "安装包下载第 %s/%s 轮失败（%s），%.0fs 后带 %s 字节续传重试",
                    attempt - 1,
                    DOWNLOAD_ATTEMPTS,
                    last_error,
                    delay,
                    offset,
                )
                await asyncio.sleep(delay)
            headers = {"Range": f"bytes={offset}-"} if offset > 0 else None
            response: httpx.Response | None = None
            try:
                response = await self._request(
                    "GET",
                    f"/api/v1/public/agent/{version}/package",
                    headers=headers,
                    # stream=True 才是真流式（见 _request 的 docstring）：读空闲
                    # 超时逐段生效，慢而不断的线路也能拉完，只有真停摆才快速失败。
                    stream=True,
                    timeout=httpx.Timeout(
                        connect=CONNECT_TIMEOUT_S,
                        read=DOWNLOAD_READ_TIMEOUT_S,
                        write=ENROLL_TIMEOUT_S,
                        pool=CONNECT_TIMEOUT_S,
                    ),
                )
                self._raise_for_status(response, what="package")
            except LinkUnavailable as exc:
                if response is not None:
                    try:
                        await response.aclose()
                    except Exception:  # noqa: BLE001 - 关闭失败不影响重试结论
                        log.debug("关闭未读完的下载响应失败", exc_info=True)
                last_error = str(exc) or "全部线路不可达"
                continue
            except LinkBadRequest:
                # 服务端 416（Range 越界，常见于 .part 残片大于新包/同版本重传
                # 变小）：丢弃半截包并从 0 重下一次，避免永久卡死。
                status = response.status_code if response is not None else None
                if response is not None:
                    try:
                        await response.aclose()
                    except Exception:  # noqa: BLE001
                        log.debug("关闭 416 响应失败", exc_info=True)
                if str(status) == "416" and offset > 0:
                    log.warning("安装包续传 Range 越界（416），丢弃 .part 从头下载")
                    temporary.unlink(missing_ok=True)
                    offset = 0
                    last_error = "续传 Range 越界，已重置"
                    continue
                raise
            except Exception:
                # 4xx 等语义错误不重试：响应体没读完也要先关连接再抛。
                if response is not None:
                    try:
                        await response.aclose()
                    except Exception:  # noqa: BLE001
                        log.debug("关闭失败的下载响应失败", exc_info=True)
                raise
            mode = "wb"
            if offset > 0:
                if response.status_code == 206:
                    start, total = _parse_content_range(response.headers.get("Content-Range", ""))
                    # Content-Range 解析不出或不匹配都按"不可信半截"处理：按整包
                    # 覆盖写（body 从它声明的 start 开始，不管 start 是几）。
                    if start == offset:
                        mode = "ab"
                        if total is not None and offset >= total:
                            try:
                                await response.aclose()
                            except Exception:  # noqa: BLE001
                                log.debug("关闭已完成续传的响应失败", exc_info=True)
                            break  # 半截文件其实已经拉完
                    else:
                        log.warning(
                            "续传偏移不符（已有 %s 字节，服务端从 %s 开始），按整包覆盖",
                            offset,
                            start,
                        )
                        offset = 0
                else:
                    log.info(
                        "服务端不支持断点续传（HTTP %s），按整包覆盖", response.status_code
                    )
                    offset = 0
            received = 0
            try:
                with open(temporary, mode) as handle:
                    async for chunk in response.aiter_bytes():
                        if not chunk:
                            continue
                        handle.write(chunk)
                        received += len(chunk)
            except OSError as exc:
                temporary.unlink(missing_ok=True)
                raise LinkUnavailable(f"写入安装包失败: {exc}") from exc
            except asyncio.CancelledError:
                temporary.unlink(missing_ok=True)
                raise
            except (httpx.TransportError, httpx.TimeoutException) as exc:
                # 中途断流：.part 里已写入的字节保留（缓冲随 with 关闭落盘），
                # 下一轮从新 offset 续传。
                try:
                    await response.aclose()
                except Exception:  # noqa: BLE001 - 关闭失败不影响重试结论
                    log.debug("关闭断流的下载响应失败", exc_info=True)
                offset += received
                last_error = f"传输中断: {exc}"
                continue
            offset += received
            if offset <= 0:
                temporary.unlink(missing_ok=True)
                raise LinkUnavailable(f"安装包为空（version={version}）")
            break
        else:
            raise LinkUnavailable(
                f"安装包下载连续 {DOWNLOAD_ATTEMPTS} 轮失败（version={version}）: {last_error}"
            )
        size = temporary.stat().st_size
        os.replace(temporary, target)
        log.info("下载安装包完成 version=%s bytes=%s", version, size)
        return target

    # -- 注册 ------------------------------------------------------------
    #: 服务端接受的部署准入密钥字段名（二选一，见
    #: ``server/observatory/console/enroll.py`` 的 ``_require_admission_key``）。
    ENROLL_CODE_FIELD: ClassVar[str] = "code"

    async def enroll(
        self,
        *,
        device_uid: str,
        hostname: str,
        os_name: str,
        os_version: str,
        arch: str,
        agent_version: str,
        sysinfo: Mapping[str, Any] | None,
        sessions: list[Mapping[str, Any]] | None,
        code: str = "",
        boot_id: str = "",
    ) -> dict[str, Any]:
        """入网注册。

        注册是"链路上线之前"的一次性动作，不是第二条心跳路径：拿到令牌后所有
        上行一律走 ``send``/``enqueue_frame``。

        注册**不需要**设备凭据（0.3.7 / P4）：服务端按 ``uid`` 自动建立或复用设备
        记录并下发新的设备令牌。``uid`` 只是标识符，**不是**秘密。

        可选的部署准入密钥（A4）：服务端配置了 ``OBS_ENROLL_KEY`` 时，创建新设备行
        与重新准入已卸载设备会校验它；此时调用方把密钥原文经 ``code`` 传入，这里
        放进请求体 ``code`` 字段。**未配置（空串）时绝不发送该字段**——保持旧的
        零凭据语义，也避免服务端把空串当成"提供了错误密钥"。已有活跃设备的令牌
        轮换本来就不校验密钥，所以换 key 不会把在跑的机器踢下线。
        """

        body: dict[str, Any] = {
            "uid": str(device_uid),
            "hostname": str(hostname),
            "os_name": str(os_name),
            "os_version": str(os_version),
            "arch": str(arch),
            "agent_version": str(agent_version),
            "sysinfo": dict(sysinfo or {}),
            "sessions": [dict(item) for item in (sessions or [])],
        }
        admission = str(code or "").strip()
        if admission:
            body[self.ENROLL_CODE_FIELD] = admission
        if boot_id:
            body["boot_id"] = str(boot_id)
        response = await self._request("POST", ENROLL_PATH, json=body, timeout=ENROLL_TIMEOUT_S)
        self._raise_for_status(response, what="enroll")
        try:
            data = response.json()
        except ValueError as exc:
            raise LinkUnavailable(f"注册响应不是 JSON: {exc}") from exc
        if not isinstance(data, Mapping):
            raise LinkUnavailable("注册响应不是对象")
        token = data.get("token")
        if isinstance(token, str) and token:
            self._token = token
        base_urls = data.get("base_urls")
        if isinstance(base_urls, list) and base_urls:
            self.set_base_urls([str(url) for url in base_urls])
        server_version = data.get("server_version")
        if isinstance(server_version, str):
            self._server_version = server_version
        return dict(data)

    # --------------------------------------------------------- 载体循环 ---
    async def _carrier_loop(self) -> None:
        policy = CarrierPolicy(
            reconnect_delays_s=self._reconnect_delays_s,
            probe_base_s=self._probe_base_s,
            probe_max_s=self._probe_max_s,
        )
        try:
            while not self._closing:
                # 1) 首选 WS。瞬时断链先原地短退避重试几次；连续失败才落 HTTP。
                #    0.3.27 真机事故：控制结束的瞬时 reset 曾让设备直接降级到
                #    HTTP 并干等 120s 才探测 WS，控制台看到"仅轮询"一两分钟。
                ws_started = asyncio.get_running_loop().time()
                try:
                    await self._run_ws(policy)
                except LinkAuthError as exc:
                    self._last_error = str(exc)
                    log.warning("WS 鉴权失败：%s", exc)
                    await self._reauth_or_wait()
                    continue
                except LinkGoneError as exc:
                    await self._terminate(str(exc))
                    return
                except LinkRateLimited as exc:
                    self._last_error = f"ws: {exc}"
                    delay = min(max(exc.retry_after_s, policy.next_reconnect_delay()), 120.0)
                    log.warning("WS 被限流（%s），%.0fs 后再试", exc, delay)
                    await asyncio.sleep(delay)
                    continue
                except LinkUnavailable as exc:
                    self._last_error = f"ws: {exc}"
                    log.warning("WS 载体不可用（%s），准备重试", exc)
                except LinkError as exc:
                    self._last_error = f"ws: {exc}"
                    log.warning("WS 载体错误（%s），准备重试", exc)
                except Exception as exc:  # noqa: BLE001 — 兜底：见下方 HTTP 段同款注释
                    self._last_error = f"ws: {exc}"
                    log.exception("WS 阶段未预期异常（%s），准备重试", exc)
                if self._closing:
                    return

                # 稳定跑过一段时间的连接断掉后，重新获得快速重试额度；刚连上
                # 就被踢（协议/代理层问题）则消耗额度，避免无限 WS 重连打转。
                if asyncio.get_running_loop().time() - ws_started >= WS_STABLE_S:
                    policy.reset_ws_retry()
                retry_delay = policy.next_ws_retry_delay()
                if retry_delay is not None:
                    log.warning("WS 断开，%.0fs 后优先重连 WS（快速重试）", retry_delay)
                    await asyncio.sleep(retry_delay)
                    continue
                log.warning("WS 连续重连失败，降级到 HTTP 长轮询")
                policy.reset_ws_retry()

                # 2) HTTP 长轮询；返回值表示是否探测成功、可以切回 WS。
                try:
                    upgraded = await self._run_http_phase(policy)
                except LinkAuthError as exc:
                    self._last_error = str(exc)
                    log.warning("HTTP 鉴权失败：%s", exc)
                    await self._reauth_or_wait()
                    continue
                except LinkGoneError as exc:
                    await self._terminate(str(exc))
                    return
                except Exception as exc:  # noqa: BLE001 — 载体循环的最后一道防线
                    # P0（2026-10 架构审查）：`_run_http_phase` → `_request` 只捕获
                    # Transport 家族，httpx.InvalidURL / TooManyRedirects 会穿透到
                    # 这里。没有这层兜底时一次异常就杀死载体任务，而 `is_alive`
                    # 只看线程——链路死了线程照活，设备进入"心跳照发、永不
                    # 重连"的假活，只能重启机器恢复。
                    self._last_error = f"http: {exc}"
                    delay = policy.next_reconnect_delay()
                    log.exception("HTTP 阶段未预期异常（%s）；%.0fs 后重试", exc, delay)
                    await asyncio.sleep(delay)
                    continue
                if self._closing:
                    return
                if upgraded:
                    log.info("WS 探测成功，切回 WebSocket 载体")
                    policy.reset_ws_retry()
                    continue
        except asyncio.CancelledError:
            raise
        finally:
            self._set_carrier(None, "载体循环退出")

    async def _run_ws(self, policy: CarrierPolicy) -> None:
        """跑一轮 WS 会话：连接 → hello → 收发，直到断开或出错。

        正常返回表示"连上过但被对端关闭"；异常表示连不上/鉴权失败/被卸载。
        调用方统一降级到 HTTP。
        """

        ws = await self._open_ws()
        policy.reset_after_connect()
        self._ws = ws
        self._ws_route = self._extract_ws_route(ws)
        self._set_carrier("ws", "websocket 已连接")
        try:
            await self._send_hello()
            while not self._closing:
                # 先清唤醒标记再 flush：这样 flush 之后新入队的消息会让下一轮
                # 等待立刻返回，不会因为"清标记晚于入队"丢掉唤醒。
                self._wake.clear()
                await self._flush_ws(ws)
                await self._ws_receive_once(ws)
        finally:
            self._ws = None
            self._ws_route = None
            self._reset_control_senders()
            await self._close_ws(ws)
            if self._carrier == "ws":
                self._set_carrier(None, "websocket 断开")
            # 未写成功/未确认的条目重投；已确认的不会被重放。
            self._outbox.replay()

    async def _ws_receive_once(self, ws: Any) -> None:
        """等一条下行/唤醒；两种来源谁先到都行。"""

        recv_task = asyncio.create_task(ws.recv())
        wake_task = asyncio.create_task(self._wake.wait())
        try:
            done, _pending = await asyncio.wait(
                {recv_task, wake_task},
                timeout=max(30.0, self._heartbeat_interval_s * 3.0),
                return_when=asyncio.FIRST_COMPLETED,
            )
        except asyncio.CancelledError:
            recv_task.cancel()
            wake_task.cancel()
            await asyncio.gather(recv_task, wake_task, return_exceptions=True)
            raise
        if recv_task in done:
            wake_task.cancel()
            try:
                raw = recv_task.result()
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001 - 统一翻译成链路错误
                raise _map_ws_error(exc) from exc
            finally:
                await asyncio.gather(wake_task, return_exceptions=True)
            if isinstance(raw, (bytes, bytearray)):
                self._on_binary(bytes(raw))
            elif isinstance(raw, str):
                try:
                    envelope = decode(raw)
                except EnvelopeError as exc:
                    log.warning("收到无法解析的下行信封（忽略）: %s", exc)
                    return
                ack_before = self._last_downlink_id
                # 0.3.49：**绝不回 ack 服务端的 pong/ping**——服务端对每条上行
                # 都回一个 pong 确认（carrier_ws ack_envelope），若我们再把
                # pong 的下行游标推进当作"新下行"立刻回 pong，就形成自激死循环
                # （agent 每 7ms 塞一条 pong，outbox 溢出游标刷出数百万条丢弃日志，
                # WS 被占满导致控制帧完全发不出去，且服务端 keepalive 超时踢线）。
                # 下行游标本就随下一次真实上行（心跳/result/pong 回复）自然捎带，
                # 只有非 ping/pong 的**下行业务信封**才值得为它单独发一次 pong。
                ackable = envelope.type not in {"ping", "pong"}
                await self._on_downlink(envelope)
                if ackable and self._last_downlink_id != ack_before:
                    try:
                        await self.send(
                            "pong",
                            {"last_ack_id": self._last_downlink_id, "device_time_ms": self._clock.device_now_ms()},
                        )
                        await self._flush_ws(ws)
                    except (OutboxFull, LinkClosed):
                        pass
            else:
                log.warning("收到未知 WS 消息类型 %s（忽略）", type(raw).__name__)
            return
        # 只等到唤醒（或空闲超时）：清掉标记后回到循环顶部 flush。
        recv_task.cancel()
        await asyncio.gather(recv_task, wake_task, return_exceptions=True)
        self._wake.clear()

    async def _flush_ws(self, ws: Any) -> None:
        """把 outbox 里未发送的信封写进 WS，并标记"已交给载体"。

        注意：**不在写成功后删除**。规格 §5.6 的确认游标是服务端返回的
        ``ack_id``（WS 载体上随 pong/回执信封下发），只有它能推进并清空 outbox。
        这样断线时未确认的消息会在重连后重投，服务端按信封 id 去重——真正的
        至少一次。``mark_sent`` 只避免同一连接内重复写。
        """

        entries = self._outbox.unsent_envelopes(limit=BATCH_MAX_ITEMS)
        for entry in entries:
            try:
                # 信封走 **文本帧**（JSON），WS 的二进制帧只用于实时控制画面
                # （规格 §5.1）；把 JSON 编成 bytes 发出去会让服务端当成控制帧。
                await ws.send(entry.to_envelope().to_json())
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001 - 交给载体循环降级/重连
                raise _map_ws_error(exc) from exc
            self._outbox.mark_sent((entry.msg_id,), now_ms=self._clock.device_now_ms())

    async def _send_hello(self) -> None:
        """首条上行 hello（规格 §5.6 的字段集合，逐字段一致）。"""

        await self.send(
            "hello",
            {
                "agent_version": self._agent_version,
                "protocol": 3,
                "boot_id": self._boot_id,
                "device_uid": self._device_uid,
                "last_ack_id": self._last_downlink_id,
                "device_time_ms": self._clock.device_now_ms(),
            },
            ts_ms=self._clock.device_now_ms(),
        )

    async def _open_ws(self) -> Any:
        """连接 WS 载体；多线路并发尝试，首个成功者胜出（0.3.43）。

        旧实现串行逐条等 open_timeout：一条 DNS 立即失败后，另一条校网不可达
        要干等 12s，再加快速重试/降级 HTTP，恢复能拖到 47s。并发尝试让总耗时
        从"各线路超时之和"降到"最慢线路超时/最快线路成功"，且超时降到 6s。
        连接层失败才换线路，401/410 不轮换；单线路保持原有顺序语义。
        """

        if not self._base_urls:
            raise LinkUnavailable("没有配置服务器线路，无法连接 WS")
        if self._ws_connector is not None:
            factory, header_key = self._ws_connector, "additional_headers"
        else:
            factory, header_key = _ws_connect_factory()
        kwargs: dict[str, Any] = {
            "open_timeout": WS_OPEN_TIMEOUT_S,
            "max_size": WS_MAX_MESSAGE_BYTES,
            "ping_interval": max(10, self._heartbeat_interval_s),
            # 0.3.28：上游被一帧控制画面占住时，我们发出的 keepalive ping 要等
            # 这一帧排空才到服务端，pong 自然晚回。留出两倍心跳的余量，避免
            # 单帧慢发送被判成死链（服务端仍有 60s 空闲窗口兜底）。
            "ping_timeout": max(30, self._heartbeat_interval_s * 2),
            header_key: {DEVICE_TOKEN_HEADER: self._token},
        }
        if self._ssl_context is not None:
            kwargs["ssl"] = self._ssl_context
        bases = list(self._base_urls)
        ordered = [bases[(self._base_index + offset) % len(bases)] for offset in range(len(bases))]

        if len(ordered) == 1:
            url = self._ws_url(ordered[0])
            try:
                log.info("连接 WebSocket 载体: %s", url)
                return await factory(url, **kwargs)
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001 - 先翻译，再决定是否轮换
                mapped = _map_ws_error(exc)
                if not mapped.retryable:
                    raise mapped from exc
                log.warning("WS 线路 %s 不可用: %s", url, mapped)
                raise LinkUnavailable(f"WS 全部线路不可达: {exc}") from exc

        async def attempt(base: str) -> Any:
            url = self._ws_url(base)
            log.info("连接 WebSocket 载体（并发）: %s", url)
            try:
                return await factory(url, **kwargs)
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001
                mapped = _map_ws_error(exc)
                if not mapped.retryable:
                    raise mapped from exc
                log.warning("WS 线路 %s 不可用: %s", url, mapped)
                raise mapped from exc

        tasks = {
            base: asyncio.create_task(attempt(base), name=f"observatory-ws-connect-{index}")
            for index, base in enumerate(ordered)
        }
        pending: set[asyncio.Task[Any]] = set(tasks.values())
        retryable_errors: list[BaseException] = []
        try:
            while pending:
                done, pending = await asyncio.wait(pending, return_when=asyncio.FIRST_COMPLETED)
                for base in ordered:
                    task = tasks[base]
                    if task not in done:
                        continue
                    error = task.exception()
                    if error is None:
                        ws = task.result()
                        for other in pending:
                            other.cancel()
                        if pending:
                            await asyncio.gather(*pending, return_exceptions=True)
                        self._base_index = bases.index(base)
                        return ws
                    if isinstance(error, LinkError) and not error.retryable:
                        for other in pending:
                            other.cancel()
                        if pending:
                            await asyncio.gather(*pending, return_exceptions=True)
                        raise error
                    retryable_errors.append(error if error is not None else RuntimeError("WS 连接失败"))
            last_error = retryable_errors[-1] if retryable_errors else RuntimeError("WS 连接失败")
            raise LinkUnavailable(f"WS 全部线路不可达: {last_error}") from last_error
        finally:
            for task in tasks.values():
                if not task.done():
                    task.cancel()
            if any(not task.done() for task in tasks.values()):
                await asyncio.gather(*tasks.values(), return_exceptions=True)

    def _ws_url(self, base: str) -> str:
        if base.startswith("https://"):
            return "wss://" + base[len("https://") :] + WS_PATH
        if base.startswith("http://"):
            return "ws://" + base[len("http://") :] + WS_PATH
        return base + WS_PATH

    async def _close_ws(self, ws: Any | None = None) -> None:
        target = ws if ws is not None else self._ws
        if ws is None:
            self._ws = None
        if target is None:
            return
        try:
            await target.close()
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - 关闭失败只能记录
            log.debug("关闭 WS 失败: %s", exc)

    # ------------------------------------------------------- HTTP 载体 ---
    async def _run_http_phase(self, policy: CarrierPolicy) -> bool:
        """跑 HTTP 长轮询阶段；返回 ``True`` 表示探测到 WS 可用、应切回。

        两条时间线在这里并存：
        - **上行唤醒**：``send()`` set ``_wake``，放弃在途请求（id 幂等，下一轮重投）
          立刻带上新消息重发，回执延迟是"下一次调度"而不是最长一个 hold；
        - **向上探测**：``transport_reprobe_s`` 到点就放弃在途长轮询去探测 WS。
          服务端的 hold 最长 20s，不能让它把"切回 WS"拖到几十秒之后（W1 e2e 实测
          过这个延迟，A15 的探测间隔必须是独立定时器）。
        """

        self._set_carrier("http", "http 长轮询")
        policy.reset_probe()
        next_probe_at: float | None = None
        loop = asyncio.get_running_loop()
        interval = max(MIN_HTTP_ROUND_S, self._http_poll_interval_s)
        while not self._closing:
            started = loop.time()
            self._wake.clear()
            if next_probe_at is None:
                probe_wait = min(policy.next_probe_delay(), self._probe_max_s)
                next_probe_at = started + probe_wait
                log.info("HTTP 载体稳定，%.0fs 后探测 WS", probe_wait)
            probe_due = max(0.0, next_probe_at - loop.time())
            round_task = asyncio.create_task(self._http_round(), name="link-http-round")
            wake_task = asyncio.create_task(self._wake.wait(), name="link-http-wake")
            try:
                done, _pending = await asyncio.wait(
                    {round_task, wake_task}, timeout=probe_due, return_when=asyncio.FIRST_COMPLETED
                )
                if round_task not in done:
                    # 要么有新上行要立刻发，要么到了向上探测时间：都值得放弃在途
                    # 长轮询请求（幂等）。
                    round_task.cancel()
                    wake_task.cancel()
                    await asyncio.gather(round_task, wake_task, return_exceptions=True)
                    if self._wake.is_set():
                        self._wake.clear()
                        continue
                    if await self._probe_ws():
                        return True
                    probe_wait = min(policy.next_probe_delay(), self._probe_max_s)
                    next_probe_at = loop.time() + probe_wait
                    log.info("WS 仍不可用，%.0fs 后再探测", probe_wait)
                    continue
                wake_task.cancel()
                await asyncio.gather(wake_task, return_exceptions=True)
                round_task.result()
            except LinkRateLimited as exc:
                self._last_error = str(exc)
                log.warning("HTTP 载体被限流，%.0fs 后重试", exc.retry_after_s)
                await asyncio.sleep(exc.retry_after_s)
                continue
            except LinkBadRequest as exc:
                self._last_error = str(exc)
                # 批次被服务端判为非法：丢弃这一批上行（已记错误日志），否则会
                # 无限重试同一批毒消息，把链路拖死。
                for msg_id in exc.msg_ids:
                    self._outbox.discard(msg_id, reason=f"http_bad_request: {exc}")
                log.error("HTTP 批次被拒绝（已丢弃该批上行）: %s", exc)
                await asyncio.sleep(1.0)
                continue
            except LinkAuthError:
                raise
            except LinkGoneError:
                raise
            except LinkError as exc:
                self._last_error = str(exc)
                delay = policy.next_reconnect_delay()
                log.warning("HTTP 载体失败（%s），%.0fs 后重试", exc, delay)
                await asyncio.sleep(delay)
                continue
            except asyncio.CancelledError:
                raise

            policy.reset_after_connect()
            if loop.time() >= next_probe_at:
                if await self._probe_ws():
                    return True
                probe_wait = min(policy.next_probe_delay(), self._probe_max_s)
                next_probe_at = loop.time() + probe_wait
                log.info("WS 仍不可用，%.0fs 后再探测", probe_wait)
            elapsed = loop.time() - started
            if elapsed < interval:
                await asyncio.sleep(min(interval - elapsed, max(0.05, next_probe_at - loop.time())))
        return False

    async def _http_round(self) -> None:
        """一次上行批次 → 下行批次的往返；成功时推进 outbox 与时钟。"""

        entries = self._outbox.pending(limit=BATCH_MAX_ITEMS, frames=False)
        # P1（2026-10 审查）：装批前执行协议尺寸上限。MAX_ENVELOPE_BYTES 此前
        # 只写在 envelope.encode() 里而那里从未被调用——一条超限 result（例如
        # files read 上限与 base64 膨胀叠加）会让服务端 422 整批，最多 64 条
        # 无关回执/事件被连坐丢弃且不重发。在这里就地丢弃超限条目并记录，
        # 让"声明的不变量"真正在发送路径上成立。
        kept: list = []
        for entry in entries:
            if entry.size_bytes > MAX_ENVELOPE_BYTES:
                self._outbox.discard(
                    entry.msg_id, reason=f"envelope_too_large: {entry.size_bytes}B"
                )
                log.error(
                    "上行条目 %s 超 %sB 上限（%sB），已丢弃（type=%s）",
                    entry.msg_id, MAX_ENVELOPE_BYTES, entry.size_bytes, entry.body.get("type"),
                )
                continue
            kept.append(entry)
        entries = kept
        sent_ids = tuple(entry.msg_id for entry in entries)
        # 请求里的 last_ack_id 是**下行**游标（已处理的最后一条下行 id），
        # 让服务端推进它自己的下行 outbox；与上行确认彻底分开（规格 §5.6）。
        batch = build_uplink_batch(
            [entry.to_envelope() for entry in entries], last_ack_id=self._last_downlink_id
        )
        started_ms = self._clock.device_now_ms()
        timeout = max(HTTP_TIMEOUT_S, self._http_poll_interval_s + 10.0)
        response = await self._request("POST", LINK_PATH, json=batch, timeout=timeout)
        finished_ms = self._clock.device_now_ms()
        self._raise_for_status(response, msg_ids=sent_ids, what="link")
        try:
            data = response.json()
        except ValueError as exc:
            raise LinkUnavailable(f"下行批次不是 JSON: {exc}") from exc
        if not isinstance(data, Mapping):
            raise LinkUnavailable("下行批次不是对象")
        try:
            downlink = parse_downlink_batch(data)
        except EnvelopeError as exc:
            raise LinkUnavailable(f"下行批次解析失败: {exc}") from exc

        # 200 表示这一批已被服务端接收。优先按服务端返回的上行确认游标 ack_id
# 前移（规格 §5.6）；若服务端没给 ack_id，则以"本批已接收"为确认依据。
        if downlink.ack_id:
            self._outbox.ack_through(downlink.ack_id)
        else:
            for msg_id in sent_ids:
                self._outbox.ack(msg_id)
        if downlink.server_time_ms > 0:
            try:
                self._clock.observe(
                    device_time_ms=finished_ms,
                    server_time_ms=downlink.server_time_ms,
                    rtt_ms=max(0, finished_ms - started_ms),
                )
            except ValueError as exc:
                log.warning("服务端时间采样非法（忽略本次校准）: %s", exc)
        for envelope in downlink.items:
            await self._on_downlink(envelope)
        if self._wake.is_set():
            self._wake.clear()

    async def _probe_ws(self) -> bool:
        """探测 WS 是否恢复；连上即关（真正的会话交给载体循环重建）。"""

        try:
            ws = await self._open_ws()
        except LinkGoneError:
            raise
        except LinkAuthError as exc:
            log.warning("WS 探测鉴权失败：%s", exc)
            await self._reauth_or_wait()
            return False
        except LinkError as exc:
            log.debug("WS 探测失败: %s", exc)
            return False
        try:
            await ws.close()
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - 探测连接关闭失败无影响
            log.debug("关闭探测连接失败: %s", exc)
        return True

    # --------------------------------------------------------- 帧上传 ---
    async def _frame_loop(self) -> None:
        """唯一的帧上传循环：从 outbox 取帧 → ``POST /agent/frames`` → 确认。"""

        delays = FRAME_RETRY_DELAYS_S
        failure_index = 0
        try:
            while not self._closing:
                entry = self._outbox.next_frame()
                if entry is None:
                    self._wake_frame.clear()
                    try:
                        await asyncio.wait_for(self._wake_frame.wait(), timeout=2.0)
                    except asyncio.TimeoutError:
                        log.debug("帧队列空闲等待超时（正常）")
                    continue
                try:
                    await self._upload_frame(entry)
                except LinkAuthError as exc:
                    self._last_error = str(exc)
                    log.warning("帧上传鉴权失败：%s", exc)
                    await self._reauth_or_wait()
                    continue
                except LinkGoneError:
                    raise
                except LinkRateLimited as exc:
                    self._last_error = str(exc)
                    log.warning("帧上传被限流，%.0fs 后重试", exc.retry_after_s)
                    await asyncio.sleep(exc.retry_after_s)
                    continue
                except LinkBadRequest as exc:
                    # 服务端明确拒绝这一帧（例如格式/摘要错误）：丢弃并记错误，
                    # 否则同一条毒帧会永远堵在队头（C6：可观测失败）。
                    self._outbox.discard(entry.msg_id, reason=f"frame_bad_request: {exc}")
                    log.error("帧 %s 被服务端拒绝，已丢弃: %s", entry.msg_id, exc)
                    continue
                except LinkError as exc:
                    self._last_error = str(exc)
                    delay = delays[min(failure_index, len(delays) - 1)]
                    failure_index += 1
                    log.warning(
                        "帧上传失败（%s），%.0fs 后重试（待传 %s 帧）",
                        exc,
                        delay,
                        self._outbox.stats()["frames"],
                    )
                    await asyncio.sleep(delay)
                    continue
                except Exception as exc:  # noqa: BLE001 — 帧循环兜底
                    # 与载体循环同因（P0）：非 Transport 家族异常（无效 URL、
                    # 重定向循环…）会杀死帧循环且外部无从感知；退避重试。
                    self._last_error = f"frame: {exc}"
                    delay = delays[min(failure_index, len(delays) - 1)]
                    failure_index += 1
                    log.exception("帧上传未预期异常（%s），%.0fs 后重试", exc, delay)
                    await asyncio.sleep(delay)
                    continue
                failure_index = 0
        except LinkGoneError as exc:
            await self._terminate(str(exc))
        except asyncio.CancelledError:
            raise
        finally:
            log.debug("帧上传循环退出")

    async def _upload_frame(self, entry: OutboxEntry) -> None:
        if entry.payload is None:  # pragma: no cover - 不变量：帧条目必有载荷
            raise LinkBadRequest("帧条目缺少载荷", msg_ids=(entry.msg_id,))
        params = {
            # 规格 §6bis：设备采集时刻叫 device_ts_ms；服务端另记接收时间 ts_ms。
            "device_ts_ms": int(entry.ts_ms),
            "session_id": int(entry.session_id),
            "kind": str(entry.body.get("kind") or "screen"),
        }
        headers = {"X-Frame-Id": entry.msg_id, "Content-Type": "image/jpeg"}
        response = await self._request(
            "POST",
            FRAME_PATH,
            content=entry.payload,
            params=params,
            headers=headers,
            timeout=FRAME_TIMEOUT_S,
        )
        self._raise_for_status(response, msg_ids=(entry.msg_id,), what="frames")
        if 200 <= response.status_code < 300:
            edge = _edge_from_headers(response.headers)
            self._upload_route = {
                "upload_edge": edge,
                "upload_doh": False,
                "upload_ech": False,
            } if edge else None
        self._outbox.frame_done(entry.msg_id)

    def _route_state(self) -> dict[str, Any]:
        carrier = self._carrier or "none"
        if carrier == "ws" and self._ws_route:
            edge = str(self._ws_route.get("edge") or "")
            main = {"main_edge": edge, "main_transport": "ws", "main_doh": False, "main_ech": False}
        elif carrier:
            main = {"main_edge": "", "main_transport": str(carrier), "main_doh": False, "main_ech": False}
        else:
            main = {"main_edge": "", "main_transport": "", "main_doh": False, "main_ech": False}
        out: dict[str, Any] = dict(main)
        if self._upload_route:
            out.update(self._upload_route)
        return out

    @staticmethod
    def _extract_ws_route(ws: Any) -> dict[str, Any]:
        headers: Any = getattr(getattr(ws, "response", None), "headers", None)
        if headers is None:
            return {"edge": ""}
        edge = _edge_from_headers(headers)
        ech = False
        ssl_obj = None
        transport = getattr(ws, "transport", None)
        if transport is not None and hasattr(transport, "get_extra_info"):
            ssl_obj = transport.get_extra_info("ssl_object")
        if ssl_obj is not None and hasattr(ssl_obj, "cipher"):
            pass  # Python 标准库不暴露 ECH 协商状态，绝不猜 True
        return {"edge": edge, "ech": ech}

    # --------------------------------------------------------- 心跳 ---
    async def _heartbeat_loop(self) -> None:
        """心跳就是一条普通上行信封（不是独立 HTTP 端点循环）。"""

        try:
            while not self._closing:
                await asyncio.sleep(self._heartbeat_interval_s)
                if self._closing:
                    return
                body: dict[str, Any] = {
                    "agent_version": self._agent_version,
                    "boot_id": self._boot_id,
                    # WS 载体没有 HTTP 响应可回带下行游标：每条上行都要报一次，
                    # 否则服务端 outbox 里的非命令信封永远无人确认、越积越多。
                    "last_ack_id": self._last_downlink_id,
                    "device_time_ms": self._clock.device_now_ms(),
                }
                if self._heartbeat_payload is not None:
                    try:
                        # 0.3.47：心跳载荷里的 sysinfo.quick() 会读 Windows PDH 性能
                        # 计数器——在计数器被禁用/损坏的机器（如 DM）上同步调用会
                        # 在 asyncio 事件循环里卡数秒，直接饿死 keepalive 与控制帧。
                        # 改为放工作线程执行并给 2s 上限，超时降级为最小载荷。
                        extra = await asyncio.wait_for(
                            asyncio.to_thread(self._heartbeat_payload), timeout=2.0
                        )
                    except Exception:  # noqa: BLE001 - 载荷故障降级为最小心跳
                        log.exception("心跳载荷生成失败，发送最小心跳")
                        extra = {}
                    if isinstance(extra, Mapping):
                        body.update(extra)
                state_field = body.get("state")
                merged_state = dict(state_field) if isinstance(state_field, Mapping) else {}
                merged_state["route"] = self._route_state()
                body["state"] = merged_state
                try:
                    await self.send("heartbeat", body)
                except OutboxFull as exc:
                    log.error("心跳入队失败（outbox 满）: %s", exc)
                except LinkClosed:
                    return
        except asyncio.CancelledError:
            raise

    # --------------------------------------------------- 下行分发 ---
    async def _on_downlink(self, envelope: Envelope) -> None:
        """处理一条下行信封：协议级类型内部消化，其余交给 ``recv()``。

        F32：下行游标 ``_last_downlink_id`` 只在**成功交付/消化**之后才推进
        （经 :meth:`_advance_downlink`）。此前是"先推进再投递"，``_deliver``
        队列满 10s 丢弃信封时游标已经宣告"处理到这里了"，服务端不会重发，
        config/命令就静默丢失；现在交付失败会回滚游标，下一次 HTTP 请求/WS
        hello 用旧值，服务端按游标重投（信封按 id 幂等）。
        """

        previous_downlink = self._last_downlink_id

        if not is_known_type(envelope.type):
            self._unknown_messages += 1
            first_time = envelope.type not in self._unknown_types
            if first_time and len(self._unknown_types) < UNKNOWN_TYPE_LOG_LIMIT:
                self._unknown_types.add(envelope.type)
                log.warning("收到未知下行信封类型 %r（id=%s），已忽略", envelope.type, envelope.id)
            elif not first_time:
                log.debug("再次收到未知下行类型 %r，忽略", envelope.type)
            # 未知类型已"消化"（忽略且可观测）：可以推进游标。
            self._advance_downlink(envelope.id)
            return

        body = envelope.body_dict
        server_time_ms = body.get("server_time_ms")
        if isinstance(server_time_ms, int) and not isinstance(server_time_ms, bool) and server_time_ms > 0:
            try:
                self._clock.observe(
                    device_time_ms=self._clock.device_now_ms(), server_time_ms=server_time_ms
                )
            except ValueError as exc:
                log.warning("下行信封 server_time_ms 非法（忽略）: %s", exc)
        # 服务端的上行确认游标：推进 outbox（与下行游标互不混用，规格 §5.6）。
        ack_id = body.get("ack_id")
        if isinstance(ack_id, str) and ack_id:
            self._outbox.ack_through(ack_id)
        elif previous_downlink and body.get("last_ack_id") == previous_downlink:
            log.debug("服务端回显下行游标 %s（无需处理）", previous_downlink)

        if envelope.type == "ping":
            await self._reply_pong(envelope)
            self._advance_downlink(envelope.id)
            return
        if envelope.type == "pong":
            # 心跳回执：只用于 ack_id/时钟校准，不进业务队列。
            self._advance_downlink(envelope.id)
            return
        if envelope.type == "control" and self._is_duplicate_control(envelope.id):
            # 0.3.47：双保险——服务端重传的重复 control 信封直接吞掉并推进游标，
            # 绝不重复投递给 _forward_control（杜绝 start 重启）。
            self._advance_downlink(envelope.id)
            return
        if envelope.type == "welcome":
            self._apply_welcome(body)
        elif envelope.type == "config":
            self._apply_config(body)
        if await self._deliver(envelope):
            self._advance_downlink(envelope.id)
        else:
            # 队列满被丢弃：回滚游标，让服务端在下一轮重投（此时不能推进游标）。
            self._last_downlink_id = previous_downlink
            log.error(
                "下行 %s 未交付，游标回滚到 %s（等待服务端重投）",
                envelope.id,
                previous_downlink or "(空)",
            )

    def _is_duplicate_control(self, msg_id: str) -> bool:
        """判断控制信封是否近 120s 内已处理过（0.3.47，防重传重启控制流）。"""

        if not msg_id:
            return False
        now = time.monotonic()
        while self._seen_control_ids:
            oldest_id, oldest_at = next(iter(self._seen_control_ids.items()))
            if now - oldest_at <= 120.0 and len(self._seen_control_ids) <= 512:
                break
            self._seen_control_ids.pop(oldest_id, None)
        if msg_id in self._seen_control_ids:
            log.info("丢弃重复的 control 下行信封 id=%s（游标直接推进）", msg_id[:8])
            return True
        self._seen_control_ids[msg_id] = now
        return False

    def _advance_downlink(self, msg_id: str) -> None:
        """成功消化/交付一条下行后推进游标（内存 + 节流落盘，F33）。"""

        self._last_downlink_id = msg_id
        self._outbox.note_downlink(msg_id)

    async def _reply_pong(self, _ping: Envelope) -> None:
        try:
            await self.send(
                "pong",
                {
                    "device_time_ms": self._clock.device_now_ms(),
                    # 同上：pong 是最快的下行确认机会（服务端静默一个心跳就 ping）。
                    "last_ack_id": self._last_downlink_id,
                },
            )
        except OutboxFull as exc:
            log.error("pong 入队失败（outbox 满）: %s", exc)
        except LinkClosed:
            return

    def _apply_welcome(self, body: Mapping[str, Any]) -> None:
        interval = body.get("heartbeat_interval_s")
        if isinstance(interval, int) and not isinstance(interval, bool):
            self._heartbeat_interval_s = self._clamp_heartbeat(interval)
        server_version = body.get("server_version")
        if isinstance(server_version, str) and server_version:
            self._server_version = server_version
        log.info(
            "链路已建立 welcome: server=%s heartbeat=%ss carrier=%s",
            self._server_version or "?",
            self._heartbeat_interval_s,
            self._carrier,
        )

    def _apply_config(self, body: Mapping[str, Any]) -> None:
        interval = body.get("heartbeat_interval_s")
        if interval is None:
            config = body.get("config")
            if isinstance(config, Mapping):
                interval = config.get("heartbeat_interval_s")
        if isinstance(interval, int) and not isinstance(interval, bool):
            clamped = self._clamp_heartbeat(interval)
            if clamped != self._heartbeat_interval_s:
                log.info("心跳间隔更新为 %ss", clamped)
            self._heartbeat_interval_s = clamped

    async def _deliver(self, envelope: Envelope) -> bool:
        """把信封放进下行队列；返回是否交付成功（F32：调用方据此推进游标）。"""

        try:
            await asyncio.wait_for(self._inbox.put(envelope), timeout=INBOX_PUT_TIMEOUT_S)
            return True
        except asyncio.TimeoutError:
            log.error(
                "下行队列已满 %ss，丢弃信封 %s id=%s（游标未推进，服务端会重投）",
                INBOX_PUT_TIMEOUT_S,
                envelope.type,
                envelope.id,
            )
            return False

    def _on_binary(self, blob: bytes) -> None:
        """WS 二进制下行：规格只定义上行控制帧；下行的未知二进制记日志忽略。"""

        try:
            header, payload = decode_binary(blob)
        except EnvelopeError as exc:
            log.warning("收到无法解析的 WS 二进制帧（忽略）: %s", exc)
            return
        log.warning(
            "收到未预期的 WS 二进制帧 t=%r payload=%s 字节（忽略）",
            header.get("t"),
            len(payload),
        )

    # --------------------------------------------------- 载体切换 ---
    def _set_carrier(self, carrier: str | None, reason: str) -> None:
        previous = self._carrier
        if previous == carrier:
            return
        self._carrier = carrier
        change = CarrierChange(
            previous=previous,
            current=carrier,
            reason=reason,
            at_ms=self._clock.device_now_ms(),
        )
        if carrier is None:
            log.info("链路载体下线（%s）", reason)
        else:
            log.info("链路载体切换：%s -> %s（%s）", previous or "none", carrier, reason)
        self._carrier_event.set()
        callback = self._on_carrier_change
        if callback is not None:
            try:
                callback(change)
            except Exception:  # noqa: BLE001 - 观察者故障不能影响链路
                log.exception("载体切换回调抛异常")

    async def _terminate(self, reason: str) -> None:
        self._last_error = reason
        self._terminated = True
        log.error("链路进入终态：%s（设备已被服务端标记卸载，不再重连）", reason)
        self._set_carrier(None, reason)
        self._closing = True
        self._put_sentinel()

    async def _reauth_or_wait(self) -> None:
        """401 之后走一次重新注册（A17）；全程单飞（single-flight）+ 指数退避。

        F32：载体循环、帧循环、WS 探测三处都会在 401 时调用本方法。三处同时
        401 时并发注册只会放大服务端压力，因此全程持一把 ``asyncio.Lock``
        串行化：

        - 拿到锁后若 ``REAUTH_RESULT_REUSE_S`` 内已有成功结果，直接复用返回，
          不再重复 enroll；
        - 连续失败时按 ``REAUTH_RETRY_S`` 为基数指数退避（封顶
          ``REAUTH_BACKOFF_MAX_S``）；退避在锁内等待，排队的调用方会落到同一次
          退避之后，不会各自打注册端点。
        """

        async with self._reauth_lock:
            loop = asyncio.get_running_loop()
            now = loop.time()
            if now < self._reauth_ok_until:
                log.debug(
                    "复用 %.0fs 前的重新注册结果，不重复 enroll",
                    self._reauth_ok_until - now,
                )
                return
            if self._reauth_failures:
                delay = min(
                    REAUTH_RETRY_S * (2.0 ** min(self._reauth_failures - 1, 8)),
                    REAUTH_BACKOFF_MAX_S,
                )
                log.warning(
                    "重新注册连续失败 %s 次，%.0fs 后再试", self._reauth_failures, delay
                )
                await asyncio.sleep(delay)
            callback = self._on_unauthorized
            if callback is None:
                log.error("设备令牌被拒绝，但没有配置重新注册回调")
                self._outbox.replay()
                self._reauth_failures += 1
                return
            log.warning("设备令牌被拒（401），执行重新注册（A17）")
            try:
                token = await callback()
            except asyncio.CancelledError:
                raise
            except Exception:  # noqa: BLE001 - 注册失败要可观测，然后退避重试
                log.exception("重新注册失败")
                token = None
            if token:
                self._token = str(token)
                self._reauth_failures = 0
                self._reauth_ok_until = loop.time() + REAUTH_RESULT_REUSE_S
                log.info("重新注册成功，链路将继续使用新令牌")
                self._outbox.replay()
                return
            self._reauth_failures += 1
            log.error(
                "重新注册没有拿到新令牌（连续失败 %s 次），将按退避重试",
                self._reauth_failures,
            )
            self._outbox.replay()

    # --------------------------------------------------- HTTP 细节 ---
    async def _request(
        self,
        method: str,
        path: str,
        *,
        stream: bool = False,
        **kwargs: Any,
    ) -> httpx.Response:
        """带线路轮换的 HTTP 请求（只对连接层失败轮换，不对状态码轮换）。

        ``stream=True`` 时返回**未读体**的响应（调用方 ``aiter_bytes`` 才真正从
        socket 收数据，用完必须 ``aclose``）：``client.request()`` 会把响应体
        整个读进内存才返回——安装包下载在旧实现里因此是"假流式"，总超时罩住
        整段传输，26.5MB 在差线路上 300s 内拉不完就直接超时（0.3.25 发布夜的
        三楼两台失败即此机理），读空闲判死/断点续传都无从谈起。
        """

        if not self._base_urls:
            raise LinkUnavailable("没有配置服务器线路")
        extra_headers = kwargs.pop("headers", None)
        headers = self._headers(extra_headers)
        last_error: BaseException | None = None
        for _ in range(max(1, len(self._base_urls))):
            url = f"{self._base_urls[self._base_index]}{path}"
            try:
                if stream:
                    request = self._http.build_request(method, url, headers=headers, **kwargs)
                    return await self._http.send(request, stream=True)
                return await self._http.request(method, url, headers=headers, **kwargs)
            except asyncio.CancelledError:
                raise
            except (httpx.TransportError, httpx.TimeoutException, OSError) as exc:
                last_error = exc
                log.warning("%s %s 线路 %s 失败: %s", method, path, self._base_urls[self._base_index], exc)
                self._rotate_base()
        raise LinkUnavailable(f"{method} {path} 全部线路不可达: {last_error}")

    def _headers(self, extra: Mapping[str, str] | None = None) -> dict[str, str]:
        headers = {
            "Accept": "application/json",
            "User-Agent": f"ObservatoryAgent/{self._agent_version or '0'}",
        }
        if self._token:
            headers[DEVICE_TOKEN_HEADER] = self._token
        if extra:
            headers.update({str(key): str(value) for key, value in extra.items()})
        return headers

    def _rotate_base(self) -> None:
        if len(self._base_urls) > 1:
            self._base_index = (self._base_index + 1) % len(self._base_urls)

    def _raise_for_status(
        self,
        response: httpx.Response,
        *,
        msg_ids: tuple[str, ...] = (),
        what: str,
    ) -> None:
        """HTTP 状态码 → 链路错误（规格 §5.5 的映射）。"""

        status = response.status_code
        if 200 <= status < 300:
            return
        detail = ""
        try:
            detail = response.text[:200]
        except Exception as exc:  # noqa: BLE001 - 读不到响应体不影响错误分类
            log.debug("读取错误响应体失败: %s", exc)
        if status in (401, 403):
            raise LinkAuthError(f"{what} 鉴权失败 HTTP {status}: {detail}")
        if status == 410:
            raise LinkGoneError(f"{what} 设备已卸载 HTTP 410: {detail}")
        if status == 422:
            raise LinkBadRequest(f"{what} 请求非法 HTTP 422: {detail}", msg_ids=msg_ids)
        if status == 429:
            raise LinkRateLimited(f"{what} 被限流 HTTP 429: {detail}", retry_after_s=_retry_after_s(response))
        if status >= 500:
            raise LinkUnavailable(f"{what} 服务端错误 HTTP {status}: {detail}")
        raise LinkBadRequest(f"{what} 请求失败 HTTP {status}: {detail}", msg_ids=msg_ids)


def _parse_content_range(header: str) -> tuple[int | None, int | None]:
    """解析 ``Content-Range: bytes <start>-<end>/<total>``；解析不了返回 ``(None, None)``。"""

    match = re.search(r"bytes\s+(\d+)-\d+/(\d+|\*)", header.strip(), re.IGNORECASE)
    if match is None:
        return None, None
    total = match.group(2)
    return int(match.group(1)), None if total == "*" else int(total)


def _edge_from_headers(headers: Any) -> str:
    """仅从真实握手/HTTP 响应头识别边缘服务商；识别不出返回空串，绝不按域名后缀猜。"""

    try:
        server = str(headers.get("Server", "") or "").strip().lower()
        via_proxy = str(headers.get("proxy-status", "") or "").strip().lower()
        cf_ray = headers.get("CF-RAY", None)
    except Exception:  # noqa: BLE001
        return ""
    if cf_ray or server == "cloudflare" or server.startswith("cloudflare"):
        return "Cloudflare"
    if server == "esa" or "esa" in via_proxy:
        return "ESA"
    return ""


def _retry_after_s(response: httpx.Response) -> float:
    raw = response.headers.get("Retry-After", "").strip()
    if not raw:
        return 5.0
    try:
        return max(0.0, min(60.0, float(raw)))
    except ValueError:
        log.debug("忽略无法解析的 Retry-After=%r", raw)
        return 5.0


__all__ = [
    "CONNECT_TIMEOUT_S",
    "CarrierChange",
    "CarrierPolicy",
    "DEVICE_TOKEN_HEADER",
    "ENROLL_PATH",
    "FRAME_PATH",
    "FRAME_RETRY_DELAYS_S",
    "HTTP_HOLD_S",
    "HTTP_TIMEOUT_S",
    "LINK_PATH",
    "Link",
    "LinkAuthError",
    "LinkBadRequest",
    "LinkClosed",
    "LinkError",
    "LinkGoneError",
    "LinkRateLimited",
    "LinkUnavailable",
    "MIN_HTTP_ROUND_S",
    "PROBE_BASE_S",
    "PROBE_MAX_S",
    "RECONNECT_DELAYS_S",
    "WS_CLOSE_GONE",
    "WS_CLOSE_GONE_LEGACY",
    "WS_CLOSE_RATE_LIMITED",
    "WS_CLOSE_UNAUTHORIZED",
    "WS_PATH",
]