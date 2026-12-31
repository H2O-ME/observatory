"""Dahua DSS live video over REST API, no desktop client required.

Architecture:
  * Session persistence: the DSS session token is cached on disk (in data_dir)
    and renewed in the background via ``accounts/updateToken`` well before its
    30-minute lifetime expires. Browsing channels or opening streams therefore
    does NOT trigger a fresh login; only a rejected token causes re-login.
  * Stream fan-out: one ffmpeg pull per (channel, mode, quality) shared by all
    viewers; the last viewer leaving stops the pull after an idle grace period.
  * Low-latency path: pure H.264 packed as fragmented MP4 over WebSocket to a
    MediaSource Extensions (<video>) player — video stays independent of camera
    audio quirks so cameras that advertise AAC but send no RTP never stall video.
  * Live audio path: separate PCM s16le (16 kHz mono) over WebSocket on demand,
    shared per channel, started only when a viewer enables sound.
  * Compatibility path (Chromium 81 watch): MJPEG with a bounded latest-frame
    queue so frames are dropped rather than queued when the link is slow.
"""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import http.client
import http.cookiejar
import ipaddress
import json
import logging
import os
import re
import shutil
import signal
import socket
import ssl
import struct
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from types import SimpleNamespace
from typing import Any

from fastapi import APIRouter, Depends, Query, Request, Response, WebSocket, WebSocketDisconnect
from fastapi.responses import StreamingResponse

from ..core.crypto import SESSION_COOKIE
from ..core.errors import AppError
from .deps import evaluate_session, get_settings, require_console_access
from .envelope import ConsoleRoute

log = logging.getLogger(__name__)

router = APIRouter(prefix="/dss", tags=["dss"], dependencies=[Depends(require_console_access)], route_class=ConsoleRoute)
ws_router = APIRouter(prefix="/dss", tags=["dss-ws"])

CHANNEL_ID_RE = re.compile(r"^[0-9]+\$[0-9]+\$[0-9]+\$[0-9]+$")
CHANNEL_TYPES = "1,2,3,4,5,6,7,8,10,11,12,14,15,33"
# Cloudflare Browser Integrity Check rejects Python-urllib's default User-Agent
# with error 1010; send a standard browser UA through CF tunnels.
HTTP_UA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
MJPEG_MAX_SECONDS = 600.0
IDLE_STOP_GRACE_S = 3.0
KEEPALIVE_INTERVAL_S = 600.0
CAMERA_CACHE_TTL_S = 300.0
# Our ffmpeg command explicitly encodes Baseline profile; advertise the widely
# accepted Constrained Baseline codec string (x264's raw avcC compat byte 0xC0
# produces "avc1.42C0xx" which some browsers' isTypeSupported() reject).
MP4_MIME = 'video/mp4; codecs="avc1.42E01F"'


def _md5_hex(text: str) -> str:
    return hashlib.md5(text.encode("utf-8")).hexdigest()


def dss_signature(username: str, password: str, random_key: str, realm: str) -> str:
    """Five-round MD5 used by DPSDK (verified against a real DSS Pro login)."""

    m1 = _md5_hex(password)
    m2 = _md5_hex(username + m1)
    m3 = _md5_hex(m2)
    m4 = _md5_hex(f"{username}:{realm}:{m3}")
    return _md5_hex(f"{m4}:{random_key}")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: N802
        return None


def _validated_api_base(raw: str) -> str:
    parsed = urllib.parse.urlparse((raw or "").strip())
    if parsed.scheme != "https" or not parsed.hostname:
        raise AppError.internal("DSS API 地址未配置或不是 https")
    host = parsed.hostname.lower()
    if host == "localhost" or host.endswith(".local"):
        raise AppError.internal("DSS API 地址不能指向本地主机")
    with contextlib.suppress(ValueError):
        ip = ipaddress.ip_address(host)
        if ip.is_loopback or ip.is_private or ip.is_link_local or ip.is_reserved or ip.is_multicast:
            raise AppError.internal("DSS API 地址不能指向私有或环回地址")
    return raw.strip().rstrip("/")


class DssClient:
    """Persistent DSS session with disk cache and background updateToken renewal."""

    def __init__(self, settings: Any, *, label: str = "", index: int = 0) -> None:
        self.base = _validated_api_base(settings.dss_api_base)
        self.username = str(settings.dss_username or "")
        self.password = str(settings.dss_password or "")
        self.label = str(label or "").strip()
        # Stagger keepalive warmups across accounts so 15 accounts don't hit
        # DSS at the exact same millisecond.
        self.keepalive_offset_s = float(index) * 7.0
        safe_user = re.sub(r"[^A-Za-z0-9_.-]", "_", self.username) or "default"
        self.store_path = Path(settings.data_dir) / f"dss_session_{safe_user}.json"
        self._tok: str | None = None
        self._tok_until = 0.0  # monotonic deadline for guaranteed validity
        self._loaded = False
        self._lock = asyncio.Lock()
        self._keepalive_task: asyncio.Task[None] | None = None
        self._cam_cache: list[dict[str, Any]] = []
        self._cam_cache_until = 0.0
        self._last_login_mono = 0.0
        # Persistent HTTPS keep-alive connection for REST calls (StartVideo,
        # updateToken, tree). Fresh TLS per request over the CF tunnel cost 3~6s
        # and blew past the 15s channel fetch budget. Guarded by a threading lock
        # because calls run in asyncio.to_thread worker threads.
        import threading

        self._http_lock = threading.Lock()
        self._http_conn: http.client.HTTPSConnection | None = None

    # ---- disk persistence --------------------------------------------------
    def _load_disk(self) -> None:
        if self._loaded:
            return
        self._loaded = True
        with contextlib.suppress(Exception):
            d = json.loads(self.store_path.read_text(encoding="utf-8"))
            if d.get("base") == self.base and d.get("username") == self.username and d.get("token"):
                tok = str(d["token"])
                exp_ms = int(d.get("expires_at_ms") or 0)
                remain_s = exp_ms / 1000 - time.time()
                if remain_s > 120:
                    self._tok = tok
                    self._tok_until = time.monotonic() + remain_s

    def _save_disk(self) -> None:
        if not self._tok:
            return
        remain_s = max(60.0, self._tok_until - time.monotonic())
        payload = {
            "base": self.base,
            "username": self.username,
            "token": self._tok,
            "expires_at_ms": int((time.time() + remain_s) * 1000),
        }
        tmp = self.store_path.with_suffix(".json.tmp")
        with contextlib.suppress(Exception):
            tmp.write_text(json.dumps(payload), encoding="utf-8")
            tmp.replace(self.store_path)

    # ---- token lifecycle ---------------------------------------------------
    async def token(self, force: bool = False, refresh: bool = False) -> str:
        if not self.username or not self.password:
            raise AppError.internal("DSS 账号未配置（需设置 OBS_DSS_USERNAME / OBS_DSS_PASSWORD）")
        self._load_disk()
        async with self._lock:
            now = time.monotonic()
            if not force and not refresh and self._tok and now < self._tok_until - 90:
                return self._tok
            if not force and self._tok:
                try:
                    renewed = await asyncio.to_thread(self._refresh_sync, self._tok)
                except Exception:  # noqa: BLE001 - refresh failure falls back to full login
                    renewed = None
                if renewed:
                    self._tok, self._tok_until = renewed
                    self._save_disk()
                    return self._tok
            # Several concurrent streams failing 401 on the same dead token share
            # one fresh login (30s dedup window) instead of a login storm.
            if force and self._tok and now - self._last_login_mono < 30.0:
                return self._tok
            tok, until = await asyncio.to_thread(self._login_sync)
            self._tok, self._tok_until = tok, until
            self._last_login_mono = time.monotonic()
            self._save_disk()
            return tok

    def _refresh_sync(self, tok: str) -> tuple[str, float] | None:
        try:
            d = self._api_json("POST", "/admin/API/accounts/updateToken", {"token": tok}, tok)
        except AppError:
            return None
        data = d.get("data") or {}
        new_tok = data.get("token")
        if d.get("code") == 1000 and new_tok:
            dur_min = float(data.get("duration") or 30)
            return str(new_tok), time.monotonic() + max(300.0, dur_min * 60 - 120)
        return None

    def start_keepalive(self) -> None:
        if self._keepalive_task is None or self._keepalive_task.done():
            self._keepalive_task = asyncio.create_task(self._keepalive_loop(), name="dss-token-keepalive")

    async def stop_keepalive(self) -> None:
        t = self._keepalive_task
        self._keepalive_task = None
        if t is not None and not t.done():
            t.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await t

    async def _keepalive_loop(self) -> None:
        # Warm up session shortly after first use (staggered per account), then
        # renew via updateToken every 10 minutes forever (full login on reject).
        await asyncio.sleep(3.0 + self.keepalive_offset_s)
        while True:
            if self.username and self.password:
                try:
                    self._load_disk()
                    await self.token(refresh=True)
                    log.debug("dss token keepalive renewed OK")
                except Exception as exc:  # noqa: BLE001 - keepalive must survive transient network errors
                    log.warning("dss token keepalive failed: %s", exc)
            await asyncio.sleep(KEEPALIVE_INTERVAL_S)

    def _login_sync(self) -> tuple[str, float]:
        cj = http.cookiejar.CookieJar()
        ctx = ssl._create_unverified_context()
        opener = urllib.request.build_opener(
            urllib.request.HTTPSHandler(context=ctx),
            urllib.request.HTTPCookieProcessor(cj),
            _NoRedirect(),
        )

        def post(body: dict[str, Any]) -> dict[str, Any]:
            req = urllib.request.Request(
                self.base + "/admin/API/accounts/authorize",
                data=json.dumps(body).encode("utf-8"),
                headers={"Content-Type": "application/json", "User-Agent": HTTP_UA},
                method="POST",
            )
            try:
                with opener.open(req, timeout=20) as resp:
                    raw = resp.read()
            except urllib.error.HTTPError as exc:
                raw = exc.read()
            return json.loads(raw.decode("utf-8") or "{}")

        ch = post({"userName": self.username, "ipAddress": "", "clientType": "WINPC"})
        rk = ch.get("randomKey")
        if not rk:
            raise AppError.internal("DSS 登录 challenge 获取失败")
        realm = str(ch.get("realm") or "DSS")
        sig = dss_signature(self.username, self.password, str(rk), realm)
        d = post(
            {
                "userName": self.username,
                "randomKey": rk,
                "mac": "28:11:A8:14:21:B6",
                "ipAddress": "",
                "signature": sig,
                "clientType": "WINPC",
                "encryptType": str(ch.get("encryptType") or "MD5"),
                "userType": "0",
            }
        )
        tok = d.get("token")
        if not tok:
            raise AppError.internal(f"DSS 登录失败：{d.get('desc') or d.get('code') or '未知错误'}")
        # Authorize returns duration in minutes (default 30 min).
        dur_min = 30.0
        with contextlib.suppress(Exception):
            dur_min = float(d.get("duration") or (d.get("data") or {}).get("duration") or 30)
        until = time.monotonic() + max(300.0, dur_min * 60 - 120)
        return str(tok), until

    def _api_json(self, method: str, path: str, body: dict[str, Any] | None, tok: str) -> dict[str, Any]:
        # One private socket per request, ALWAYS closed in finally. Sharing a
        # single HTTPSConnection across asyncio.to_thread workers caused response
        # interleaving/cross-talk when a caller timed out while the thread still
        # owned the socket (14/15 accounts timed out). Fresh TLS is ~0.4s here.
        data = json.dumps(body).encode("utf-8") if body is not None else None
        headers = {"Content-Type": "application/json", "User-Agent": HTTP_UA, "X-Subject-Token": tok}
        u = urllib.parse.urlparse(self.base)
        for attempt in (0, 1):
            conn = http.client.HTTPSConnection(
                u.hostname,
                u.port or 443,
                timeout=9.0,
                context=ssl.create_default_context(),
            )
            try:
                conn.request(method, path, body=data, headers=headers)
                resp = conn.getresponse()
                raw_bytes = resp.read()
                if resp.status == 401:
                    raise _DssAuthRejected("token rejected (401)")
                if resp.status >= 400:
                    raise AppError.internal(f"DSS 接口返回 {resp.status}: {raw_bytes.decode('utf-8', 'replace')[:200]}")
                return json.loads(raw_bytes.decode("utf-8") or "{}")
            except (_DssAuthRejected, AppError):
                raise
            except Exception:
                if attempt == 1:
                    raise
            finally:
                with contextlib.suppress(Exception):
                    conn.close()

    async def list_channels(self) -> list[dict[str, Any]]:
        now = time.monotonic()
        if self._cam_cache and now < self._cam_cache_until:
            return self._cam_cache
        for attempt in range(2):
            try:
                tok = await self.token(force=attempt > 0)
            except _DssAuthRejected:
                self._tok = None
                tok = await self.token(force=True)
            try:
                d = await asyncio.wait_for(asyncio.to_thread(self._fetch_tree, tok), timeout=15.0)
            except _DssAuthRejected:
                # Token rejected mid-session (e.g. concurrent login on another
                # client): drop cached token and force a brand-new login.
                self._tok = None
                self._cam_cache_until = 0.0
                continue
            except TimeoutError:
                if self._cam_cache:
                    return self._cam_cache
                raise AppError.internal("DSS 通道读取超时，请点重试") from None
            out = await self._build_channels(d, tok)
            if out:
                self._cam_cache = out
                self._cam_cache_until = time.monotonic() + CAMERA_CACHE_TTL_S
                return out
            # Retry once with fresh token if the tree came back empty unexpectedly.
            self._tok = None
        if self._cam_cache:
            return self._cam_cache
        raise AppError.internal("DSS 会话已失效，请稍后重试")

    async def _build_channels(self, d: dict[str, Any], tok: str) -> list[dict[str, Any]]:
        depts = ((d.get("data") or {}).get("departments")) or []
        by_code = {str(x.get("code") or ""): x for x in depts if x.get("code")}

        def org_path(code: str) -> str:
            parts: list[str] = []
            cur = code
            seen: set[str] = set()
            while cur and cur in by_code and cur not in seen:
                seen.add(cur)
                node = by_code[cur]
                nm = str(node.get("name") or "").strip()
                if nm and nm.lower() != "root":
                    parts.append(nm)
                cur = str(node.get("parentCode") or "")
            return " / ".join(reversed(parts))

        # Business org tree (orgType=5, e.g. 齐盛高级中学 / 标考监控 / 1段) is the
        # primary branch structure; admin domain (orgType=1, "标考监控") is fallback.
        org_paths: dict[str, str] = {}
        org_codes: dict[str, str] = {}
        channel_order: list[str] = []
        for dep in depts:
            code = str(dep.get("code") or "")
            is_biz = str(dep.get("orgType") or "") == "5"
            for ch in dep.get("channel") or []:
                cid = str(ch.get("id") or "")
                if not CHANNEL_ID_RE.match(cid):
                    continue
                if cid not in org_codes:
                    channel_order.append(cid)
                    org_codes[cid] = code
                    org_paths[cid] = org_path(code)
                elif is_biz and (org_codes[cid] != code and str(by_code.get(org_codes[cid], {}).get("orgType") or "") != "5"):
                    org_codes[cid] = code
                    org_paths[cid] = org_path(code)

        # Fetch channel remark names (channelName) per device. Device names rarely
        # change: cache them for 30 min so repeated refreshes don't hammer DSS.
        dev_codes = sorted({cid.split("$")[0] for cid in channel_order})
        names: dict[str, str] = {}
        dev_cache: dict[str, tuple[float, dict[str, Any]]] = getattr(self, "_dev_cache", {})
        self._dev_cache = dev_cache
        cache_now = time.monotonic()
        to_fetch = [dc for dc in dev_codes if dc not in dev_cache or cache_now - dev_cache[dc][0] > 1800]

        def fetch_device(dc: str) -> dict[str, Any]:
            try:
                return self._api_json("GET", f"/admin/API/devicesManager/devices/{dc}", None, tok)
            except Exception:  # noqa: BLE001 - name lookup must not break listing
                return {}

        if to_fetch:
            with contextlib.suppress(Exception):
                import concurrent.futures

                with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
                    results = list(pool.map(fetch_device, to_fetch))
                for dc, res in zip(to_fetch, results):
                    if res:
                        dev_cache[dc] = (cache_now, res)
        for dc in dev_codes:
            res = dev_cache.get(dc, (0.0, {}))[1]
            data = res.get("data") or {}
            dev_name = str(data.get("deviceName") or "").strip()
            for ch in ((data.get("encoderUnit") or {}).get("channels")) or []:
                cid = str(ch.get("channelId") or "")
                ch_name = str(ch.get("channelName") or "").strip() or dev_name
                if cid and ch_name:
                    names[cid] = ch_name

        out: list[dict[str, Any]] = []
        for cid in channel_order:
            # Only video channels ($1$0$0). Non-video channels ($3/$4 alarm/IO
            # units etc.) have no RTSP video and would show up as unnamed cards.
            if cid.split("$")[1:3] != ["1", "0"]:
                continue
            path = org_paths.get(cid) or "监控"
            short_org = path.split(" / ")[-1]
            out.append({"id": cid, "org": short_org, "org_path": path, "name": names.get(cid, "")})
        return out

    def _fetch_tree(self, tok: str) -> dict[str, Any]:
        return self._api_json(
            "GET",
            f"/admin/API/tree/deviceOrg?channelTypes={CHANNEL_TYPES}&sort=&orgCode=",
            None,
            tok,
        )

    async def start_video(self, cid: str) -> str:
        if not CHANNEL_ID_RE.match(cid):
            raise AppError.bad_request("通道 ID 不合法")
        body = {
            "clientType": "WINPC",
            "clientMac": "28:11:A8:14:21:B6",
            "clientPushId": "",
            "project": "PSDK",
            "method": "MTS.Video.StartVideo",
            "data": {"channelId": cid, "streamType": 1, "trackId": "", "dataType": 1},
        }
        for attempt in range(2):
            tok = await self.token(force=attempt > 0)
            path = "/admin/API/MTS/Video/StartVideo?token=" + urllib.parse.quote(tok)
            try:
                d = await asyncio.to_thread(self._api_json, "POST", path, body, tok)
            except _DssAuthRejected:
                self._tok = None
                continue
            except Exception as exc:  # noqa: BLE001 - network timeout/socket error: keep token, retry same session
                if attempt == 0:
                    log.info("dss StartVideo via %s transient error (%s), retrying", self.username, exc)
                    await asyncio.sleep(0.4)
                    continue
                raise
            data = d.get("data") or {}
            url = str(data.get("url") or "")
            rtok = data.get("token")
            if d.get("code") == 1000 and url.startswith("rtsp://") and rtok is not None:
                u = urllib.parse.urlparse(url)
                bridge_port = int(getattr(self, "rtsp_port", 19100))
                return f"rtsp://127.0.0.1:{bridge_port}{u.path}?token={urllib.parse.quote(str(rtok))}"
            raise AppError.internal(f"StartVideo 失败：{d.get('desc') or d.get('code') or '未知错误'}")
        raise AppError.internal("DSS 会话已失效，无法取流")


def _parse_accounts_config(settings: Any) -> list[dict[str, str]]:
    """Parse OBS_DSS_ACCOUNTS_JSON -> [{username, password, label}].

    Falls back to the single OBS_DSS_USERNAME / OBS_DSS_PASSWORD pair when
    multi-account JSON is empty or invalid (logged).
    """

    raw = str(getattr(settings, "dss_accounts_json", "") or "").strip()
    if raw:
        try:
            parsed = json.loads(raw)
            if isinstance(parsed, dict):
                parsed = parsed.get("accounts")
            if isinstance(parsed, list):
                out: list[dict[str, str]] = []
                seen: set[str] = set()
                for item in parsed:
                    if not isinstance(item, dict):
                        continue
                    u = str(item.get("username") or "").strip()
                    p = str(item.get("password") or "")
                    label = str(item.get("label") or "").strip()
                    if u and p and u not in seen:
                        seen.add(u)
                        out.append({"username": u, "password": p, "label": label})
                if out:
                    return out
            log.warning("OBS_DSS_ACCOUNTS_JSON parsed to no valid accounts; falling back to single account")
        except Exception as exc:  # noqa: BLE001 - config fallback
            log.warning("OBS_DSS_ACCOUNTS_JSON invalid (%s); falling back to single account", exc)
    u = str(getattr(settings, "dss_username", "") or "").strip()
    p = str(getattr(settings, "dss_password", "") or "")
    return [{"username": u, "password": p, "label": ""}] if u and p else []


class DssPool:
    """Multi-account aggregator: one DssClient per DSS account, channel ownership map.

    Each channel is fetched via the account that owns it (DSS restricts every
    floor account to its own rooms); concurrent sessions across accounts never
    kick each other because DSS tokens are scoped per user account.
    """

    def __init__(self, settings: Any) -> None:
        self.settings = settings
        self._clients: dict[str, DssClient] = {}
        self._owners: dict[str, str] = {}  # channel_id -> owning username
        for idx, acct in enumerate(_parse_accounts_config(settings)):
            sub = SimpleNamespace(
                dss_api_base=settings.dss_api_base,
                dss_username=acct["username"],
                dss_password=acct["password"],
                data_dir=settings.data_dir,
            )
            client = DssClient(sub, label=acct["label"], index=idx)
            client.rtsp_port = int(getattr(settings, "dss_local_bridge_port", 19100))
            self._clients[acct["username"]] = client
        self._merged_cache: list[dict[str, Any]] = []
        self._merged_cache_until = 0.0
        self._owners_path = Path(settings.data_dir) / "dss_owners_cache.json"
        self._owners_loaded = False
        self._channels_path = Path(settings.data_dir) / "dss_channels_cache.json"
        self._list_lock = asyncio.Lock()
        self._refresh_task: asyncio.Task[None] | None = None

    def _load_channels_disk(self) -> None:
        with contextlib.suppress(Exception):
            data = json.loads(self._channels_path.read_text(encoding="utf-8"))
            cams = data.get("cameras")
            if isinstance(cams, list) and cams:
                self._merged_cache = cams
                self._merged_cache_until = time.monotonic() + 60.0
                for ch in cams:
                    cid = str(ch.get("id") or "")
                    grp = str(ch.get("group") or "")
                    for uname, c in self._clients.items():
                        if c.label and grp.startswith(c.label):
                            self._owners.setdefault(cid, uname)
                            break

    def _save_channels_disk(self) -> None:
        with contextlib.suppress(Exception):
            tmp = self._channels_path.with_suffix(".json.tmp")
            tmp.write_text(json.dumps({"saved_at": time.time(), "cameras": self._merged_cache}, ensure_ascii=False), encoding="utf-8")
            tmp.replace(self._channels_path)

    def _load_owners_disk(self) -> None:
        if self._owners_loaded:
            return
        self._owners_loaded = True
        with contextlib.suppress(Exception):
            data = json.loads(self._owners_path.read_text(encoding="utf-8"))
            owners = data.get("owners") or {}
            if isinstance(owners, dict) and time.time() - float(data.get("saved_at") or 0) < 7 * 86400:
                self._owners.update({str(k): str(v) for k, v in owners.items() if str(v) in self._clients})

    def _save_owners_disk(self) -> None:
        with contextlib.suppress(Exception):
            tmp = self._owners_path.with_suffix(".json.tmp")
            tmp.write_text(json.dumps({"saved_at": time.time(), "owners": self._owners}), encoding="utf-8")
            tmp.replace(self._owners_path)

    @property
    def clients(self) -> list[DssClient]:
        return list(self._clients.values())

    @property
    def primary_client(self) -> DssClient | None:
        return next(iter(self._clients.values()), None)

    def start_keepalive(self) -> None:
        for c in self.clients:
            c.start_keepalive()

    async def stop_keepalive(self) -> None:
        for c in self.clients:
            await c.stop_keepalive()

    def status(self) -> dict[str, Any]:
        for c in self.clients:
            c._load_disk()
        total = len(self.clients)
        cached = sum(1 for c in self.clients if bool(c._tok))
        s = self.settings
        return {
            "configured": bool(
                str(getattr(s, "dss_api_base", "") or "")
                and str(getattr(s, "dss_rtsp_tunnel_host", "") or "")
                and total > 0
            ),
            "session_cached": cached > 0,
            "accounts_total": total,
            "accounts_ready": cached,
            "channels_cached": len(self._merged_cache),
        }

    def _background_refresh_channels(self) -> None:
        if self._refresh_task is not None and not self._refresh_task.done():
            return

        async def _job() -> None:
            with contextlib.suppress(Exception):
                await self.list_channels(force=True)

        self._refresh_task = asyncio.create_task(_job(), name="dss-channel-refresh")

    def _preserve_known_metadata(
        self, merged: list[dict[str, Any]], owners: dict[str, str]
    ) -> tuple[list[dict[str, Any]], dict[str, str]]:
        """Keep known room names/floor groups and backfill failed accounts' cameras."""
        known: dict[str, dict[str, Any]] = {}
        with contextlib.suppress(Exception):
            raw_disk = json.loads(self._channels_path.read_text(encoding="utf-8"))
            for item in raw_disk.get("cameras") or []:
                cid = str(item.get("id") or "")
                if cid:
                    known[cid] = item
        for item in list(self._merged_cache or []):
            cid = str(item.get("id") or "")
            if cid:
                known[cid] = item

        valid_groups = {c.label for c in self.clients if c.label}
        present = {str(ch.get("id") or "") for ch in merged}
        for cid, prev in known.items():
            grp = str(prev.get("group") or "")
            if cid not in present and (grp in valid_groups or not grp):
                merged.append(dict(prev))
                present.add(cid)

        label_by_user = {u: c.label for u, c in self._clients.items()}
        for ch in merged:
            cid = str(ch.get("id") or "")
            prev = known.get(cid)
            if prev:
                old_name = str(prev.get("name") or "").strip()
                new_name = str(ch.get("name") or "").strip()
                if old_name and (not new_name or new_name == cid or "$" in new_name):
                    ch["name"] = old_name
                old_group = str(prev.get("group") or "").strip()
                if old_group and len(old_group) > len(str(ch.get("group") or "")):
                    ch["group"] = old_group
                    old_org_path = str(prev.get("org_path") or "").strip()
                    if old_org_path:
                        ch["org_path"] = old_org_path
            if cid not in owners and prev:
                grp = str(prev.get("group") or "")
                uname = next((u for u, lbl in label_by_user.items() if lbl and lbl == grp), "")
                if uname:
                    owners[cid] = uname
        return merged, owners

    async def list_channels(self, *, force: bool = False) -> list[dict[str, Any]]:
        now = time.monotonic()
        if not self._merged_cache:
            self._load_channels_disk()
        if not force and self._merged_cache and now < self._merged_cache_until:
            return self._merged_cache
        if not force and self._merged_cache:
            # Cached directory is always served immediately (<1s); refresh in background.
            self._background_refresh_channels()
            return self._merged_cache
        clients = self.clients
        if not clients:
            raise AppError.internal("DSS 账号未配置（需设置 OBS_DSS_ACCOUNTS_JSON 或 OBS_DSS_USERNAME）")
        self.start_keepalive()

        # Serialize refreshes and cap concurrency at 4 accounts at a time. Firing
        # 15 concurrent directory-tree requests across the school tunnel caused
        # mass timeouts and partial caches.
        async with self._list_lock:
            if not force and self._merged_cache and time.monotonic() < self._merged_cache_until:
                return self._merged_cache
            sem = asyncio.Semaphore(4)

            async def fetch_one(c: DssClient):
                async with sem:
                    return await c.list_channels()

            results = await asyncio.gather(*(fetch_one(c) for c in clients), return_exceptions=True)

            # Build candidate per account, falling back to that account's last
            # known good channel list (from memory or disk snapshot) on failure.
            merged: list[dict[str, Any]] = []
            owners: dict[str, str] = {}
            ok_accounts = 0
            disk_by_account: dict[str, list[dict[str, Any]]] = {}
            with contextlib.suppress(Exception):
                raw_disk = json.loads(self._channels_path.read_text(encoding="utf-8"))
                for item in raw_disk.get("cameras") or []:
                    disk_by_account.setdefault(str(item.get("group") or ""), []).append(item)

            for client, res in zip(clients, results, strict=False):
                source: list[dict[str, Any]] | None = None
                if not isinstance(res, Exception) and res:
                    ok_accounts += 1
                    source = list(res)
                elif client._cam_cache:
                    source = client._cam_cache
                else:
                    group_key = client.label
                    disk_items = disk_by_account.get(group_key)
                    if disk_items:
                        source = [
                            {
                                "id": str(x.get("id") or ""),
                                "name": str(x.get("name") or ""),
                                "org": str(x.get("org") or group_key),
                            }
                            for x in disk_items
                        ]
                if not source:
                    if isinstance(res, Exception):
                        log.warning("dss account %s channel fetch failed: %s", client.username, res)
                    continue
                group = client.label or "监控"
                for ch in source:
                    cid = str(ch.get("id") or "")
                    if not cid or cid in owners:
                        continue
                    owners[cid] = client.username
                    ch_org = str(ch.get("org") or group)
                    org_path = f"{group} · {ch_org}" if client.label else str(ch.get("org_path") or ch_org)
                    ch_name = str(ch.get("name") or "").strip()
                    merged.append(
                        {
                            "id": cid,
                            "name": ch_name,
                            "org": ch_org,
                            "group": group,
                            "org_path": org_path,
                        }
                    )

            merged, owners = self._preserve_known_metadata(merged, owners)

            # Never degrade: if this refresh produced fewer cameras than the
            # known-good cached set and fewer accounts succeeded, keep the fuller set.
            if self._merged_cache and len(merged) < len(self._merged_cache) and ok_accounts < len(clients):
                log.warning(
                    "dss partial refresh (%s cams from %s/%s accounts) ignored; keeping %s cached",
                    len(merged), ok_accounts, len(clients), len(self._merged_cache),
                )
                self._merged_cache_until = time.monotonic() + 60.0
                return self._merged_cache
            if not merged:
                if self._merged_cache:
                    return self._merged_cache
                raise AppError.internal("暂时读取不到监控通道，请点刷新重试")

            self._owners.update(owners)
            self._owners_loaded = True
            self._save_owners_disk()
            self._merged_cache = merged
            self._merged_cache_until = time.monotonic() + CAMERA_CACHE_TTL_S
            self._save_channels_disk()
            return merged

    async def start_video(self, cid: str) -> str:
        if not CHANNEL_ID_RE.match(cid):
            raise AppError.bad_request("通道 ID 不合法")
        self._load_owners_disk()
        owner = self._owners.get(cid)
        if not owner or owner not in self._clients:
            # Ownership map cold: try cached per-account camera lists before
            # launching a slow 15-account directory refresh.
            for uname, c in self._clients.items():
                if any(x.get("id") == cid for x in c._cam_cache):
                    owner = uname
                    break
        if not owner or owner not in self._clients:
            await self.list_channels()
            owner = self._owners.get(cid)
        candidates: list[DssClient] = []
        if owner and owner in self._clients:
            candidates.append(self._clients[owner])
        # Other accounts that also happen to see this channel (never cross-use
        # an unrelated account unless it actually owns the channel).
        for c in self.clients:
            if c not in candidates and any(x.get("id") == cid for x in (c._cam_cache or [])):
                candidates.append(c)
        if not candidates and len(self._clients) == 1:
            candidates = self.clients
        last_exc: Exception | None = None
        for client in candidates:
            try:
                return await client.start_video(cid)
            except Exception as exc:  # noqa: BLE001 - try remaining owning account
                last_exc = exc
                log.warning("dss start_video via %s failed for %s: %s", client.username, cid, exc)
        if isinstance(last_exc, AppError):
            raise last_exc
        raise AppError.internal(f"取流失败：{last_exc or '没有可用账号'}")


class _DssAuthRejected(Exception):
    pass


def MediaSourceMime_check(mime: str) -> bool:
    return mime.startswith("video/mp4; codecs=\"avc1.") and mime.endswith("\"")


def _extract_h264_codec(mp4_init: bytes) -> str:
    """Extract real avc1.XXYYYY codec string from avcC box inside moov."""

    idx = mp4_init.find(b"avcC")
    if idx >= 0 and idx + 10 <= len(mp4_init):
        # avcC box: [size(4)][type(4)='avcC'][version(1)][profile(1)][compat(1)][level(1)]...
        profile = mp4_init[idx + 5]
        compat = mp4_init[idx + 6]
        level = mp4_init[idx + 7]
        return f"avc1.{profile:02X}{compat:02X}{level:02X}"
    return "avc1.42E01E"


_pools: dict[int, DssPool] = {}


def get_pool(settings: Any) -> DssPool:
    key = id(settings)
    pool = _pools.get(key)
    if pool is None:
        pool = DssPool(settings)
        _pools[key] = pool
    return pool


class BridgeManager:
    """Keeps a loopback `cloudflared access tcp` process alive for RTSP 9100."""

    def __init__(self) -> None:
        self._proc: subprocess.Popen[bytes] | None = None
        self._lock = asyncio.Lock()
        self._last_restart_mono = 0.0

    async def restart(self, settings: Any) -> None:
        """Force-recycle the local cloudflared bridge when it goes zombie.

        A long-lived `cloudflared access tcp` can keep port 19100 listening while
        every upstream websocket silently hangs (observed: 5s OPTIONS timeout on
        a 1h-old bridge vs 1ms on a fresh bridge). Port-open check alone misses
        that failure mode, so stream stalls trigger a restart (60s cooldown).
        """
        async with self._lock:
            now = time.monotonic()
            if now - self._last_restart_mono < 60.0:
                return
            self._last_restart_mono = now
        port = int(settings.dss_local_bridge_port)
        alive = await asyncio.to_thread(self._rtsp_alive, port)
        if alive:
            log.info("dss local RTSP bridge still responds to OPTIONS; skip recycle")
            return
        log.warning("dss local RTSP bridge failed OPTIONS probe; recycling cloudflared bridge")
        async with self._lock:
            self._stop_locked()
            self._proc = None
        await self.ensure(settings)

    @staticmethod
    def _rtsp_alive(port: int) -> bool:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=3.0) as sock:
                sock.settimeout(3.0)
                sock.sendall(b"OPTIONS rtsp://127.0.0.1/ RTSP/1.0\r\nCSeq: 1\r\n\r\n")
                data = sock.recv(128)
                return b"RTSP/1." in data
        except Exception:  # noqa: BLE001
            return False

    async def ensure(self, settings: Any) -> None:
        host = (settings.dss_rtsp_tunnel_host or "").strip()
        if not host:
            raise AppError.internal("未配置 RTSP 穿透域名（OBS_DSS_RTSP_TUNNEL_HOST）")
        if not re.match(r"^[A-Za-z0-9.-]+$", host):
            raise AppError.internal("RTSP 穿透域名格式不合法")
        port = int(settings.dss_local_bridge_port)
        async with self._lock:
            if self._proc is not None and self._proc.poll() is None and self._port_open(port):
                return
            self._stop_locked()
            exe = shutil.which("cloudflared")
            if not exe:
                raise AppError.internal("服务端未安装 cloudflared，无法桥接 RTSP")
            cmd = [exe, "access", "tcp", "--hostname", host, "--url", f"127.0.0.1:{port}"]
            log_path = Path(settings.data_dir) / "dss-cloudflared.log"
            log_f = None
            try:
                log_f = open(log_path, "ab", buffering=0)  # noqa: SIM115 - passed to child
            except Exception:  # noqa: BLE001
                log_f = None
            try:
                self._proc = subprocess.Popen(
                    cmd,
                    stdout=log_f or subprocess.DEVNULL,
                    stderr=log_f or subprocess.DEVNULL,
                    shell=False,
                    start_new_session=(os.name != "nt"),
                )
            finally:
                if log_f is not None:
                    with contextlib.suppress(Exception):
                        log_f.close()
            for _ in range(20):
                await asyncio.sleep(0.25)
                if self._port_open(port):
                    return
            self._stop_locked()
            raise AppError.internal("RTSP 本地桥接启动超时")

    @staticmethod
    def _port_open(port: int) -> bool:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.5):
                return True
        except OSError:
            return False

    def _stop_locked(self) -> None:
        p = self._proc
        self._proc = None
        if p is None or p.poll() is not None:
            return
        with contextlib.suppress(Exception):
            if os.name == "nt":
                p.kill()
            else:
                os.killpg(p.pid, signal.SIGTERM)
            p.wait(timeout=5)
        with contextlib.suppress(Exception):
            p.kill()

    async def close(self) -> None:
        async with self._lock:
            self._stop_locked()


_bridge = BridgeManager()


# ---------------------------------------------------------------------------
# Shared encoder fan-out (one upstream pull shared by all viewers of a channel)
# ---------------------------------------------------------------------------


class StreamHub:
    """One ffmpeg process per channel, fanning out to multiple viewers.

    A hub owns one encoder generation. All subscriber and timer changes are
    synchronous on the event loop; a replacement waits for this worker to exit.
    MP4 queues hold a complete init and recent independently decodable fragments.
    """

    def __init__(self, cid: str, mode: str, quality: str, settings: Any) -> None:
        self.cid = cid
        self.mode = mode  # "mjpeg" | "mp4"
        self.quality = quality  # "low" | "mid" | "hd"
        self.settings = settings
        self.proc: asyncio.subprocess.Process | None = None
        self.task: asyncio.Task[None] | None = None
        self.subs: set[asyncio.Queue[bytes]] = set()
        self._record_qs: set[asyncio.Queue[bytes]] = set()
        self.header = b""  # fMP4 init segment (ftyp+moov) for late joiners
        self.latest = b""
        self._init_unread: dict[asyncio.Queue[bytes], bool] = {}
        self._idle: asyncio.TimerHandle | None = None
        self._stopping = False
        self._produced_any = False
        self._last_media_mono = 0.0

    @property
    def key(self) -> tuple[str, str, str]:
        return (self.cid, self.mode, self.quality)

    @property
    def ref_count(self) -> int:
        return len(self.subs)

    def _cancel_idle(self) -> None:
        if self._idle is not None:
            self._idle.cancel()
            self._idle = None

    async def add_subscriber(self, *, for_recording: bool = False) -> asyncio.Queue[bytes]:
        if self._stopping:
            raise RuntimeError("video encoder is stopping")
        self._cancel_idle()
        maxsize = 0 if for_recording else (8 if self.mode == "mp4" else 2)
        q: asyncio.Queue[bytes] = asyncio.Queue(maxsize=maxsize)
        if for_recording:
            self._record_qs.add(q)
        self._init_unread[q] = True
        if self.header:
            q.put_nowait(self.header)
            if self.latest:
                q.put_nowait(self.latest)
            self._init_unread[q] = False
        self.subs.add(q)
        if self.task is None:
            self.task = asyncio.create_task(self._run(), name=f"dss-{self.mode}-{self.cid}")
            # Also runs if cancelled before the coroutine first gets scheduled.
            self.task.add_done_callback(self._finished)
        return q

    async def remove_subscriber(self, q: asyncio.Queue[bytes]) -> None:
        self._init_unread.pop(q, None)
        self._record_qs.discard(q)
        if q not in self.subs:
            return
        self.subs.remove(q)
        if not self.subs and not self._stopping:
            self._idle = asyncio.get_running_loop().call_later(IDLE_STOP_GRACE_S, self.stop)

    def stop(self) -> None:
        self._cancel_idle()
        if not self._stopping and self.task is not None:
            self._stopping = True
            self.task.cancel()

    def _stop_if_idle_sync(self) -> None:
        if self.ref_count == 0:
            self.stop()

    def _finished(self, task: asyncio.Task[None]) -> None:
        self._stopping = True
        self._cancel_idle()
        self._broadcast(b"")
        self.subs.clear()
        self.header = self.latest = b""
        self.task = None
        if _hubs.get(self.key) is self:
            del _hubs[self.key]

    def _broadcast(self, data: bytes) -> None:
        for q in list(self.subs):
            if self.mode == "mjpeg":
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(data)
                continue
            # Recording subscribers must never lose media fragments: dropping a
            # fragment breaks the H.264 reference chain and fails MP4 remuxing.
            if q in self._record_qs:
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(data)
                continue
            # MP4: never drop an unread init segment; otherwise keep at most a
            # couple of newest media fragments so playback never lags.
            has_init = self._init_unread.get(q, False)
            items: list[bytes] = []
            while not q.empty():
                items.append(q.get_nowait())
            keep: list[bytes] = []
            if has_init and self.header:
                keep.append(self.header)
            media = [x for x in items if not (has_init and x == self.header)]
            if not data:
                # End sentinel: flush stale media so end is observed promptly.
                keep.extend(media[-1:])
                keep.append(b"")
            else:
                media.append(data)
                keep.extend(media[-2:])
            for item in keep:
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(item)

    @staticmethod
    def _mp4_output(width: int, fps: int, crf: int) -> list[str]:
        # Limit before scaling. Avoid duplicating frames on low-rate sources;
        # the time-based IDR also bounds the GOP when below the nominal rate.
        gop = (fps + 1) // 2
        vf = (
            f"fps='if(gt(source_fps,0),min(source_fps,{fps}),{fps})',"
            f"scale='trunc(min(iw,{width})/2)*2':-2"
        )
        return [
            "-an", "-vf", vf, "-pix_fmt", "yuv420p",
            "-c:v", "libx264", "-threads", "2", "-preset", "veryfast",
            "-profile:v", "baseline", "-tune", "zerolatency", "-crf", str(crf),
            "-g", str(gop), "-sc_threshold", "0", "-forced-idr", "1",
            "-force_key_frames", f"expr:gte(t,n_forced*{gop}/{fps})",
            "-f", "mp4", "-movflags", "+frag_keyframe+empty_moov+default_base_moof",
            "-flush_packets", "1", "pipe:1",
        ]

    async def _run(self) -> None:
        try:
            pool = get_pool(self.settings)
            ffmpeg = shutil.which("ffmpeg") or "ffmpeg"
            w, fps, crf, maxrate = {
                "low": (640, 10, 27, "700k"),
                "mid": (1280, 12, 25, "1600k"),
                "hd": (1920, 15, 24, "2800k"),
            }[self.quality]
            produced_media = False

            for attempt in (0, 1):
                produced_media = False
                # A restarted ffmpeg process emits a fresh moov + sequence numbers
                # starting from 1; never keep the previous process's header.
                self.header = b""
                self._pending_moof = b""
                await _bridge.ensure(self.settings)
                url = await pool.start_video(self.cid)
                if self.mode == "mp4":
                    # Pure video fMP4: every argument MUST be str (an int in argv makes
                    # create_subprocess_exec raise TypeError before ffmpeg even spawns).
                    # -an BEFORE -i drops the phantom AAC track at input (cameras advertise
                    # AAC but often send 0 packets -> muxer stalls at frame 0 otherwise).
                    # 2s GOP + 0.5s time-based non-keyframe fragments keeps sub-second
                    # startup latency without burning half the bitrate on IDR frames.
                    cmd = [
                        ffmpeg,
                        "-threads",
                        "2",
                        "-hide_banner",
                        "-loglevel",
                        "error",
                        "-rtsp_transport",
                        "tcp",
                        "-analyzeduration",
                        "500000",
                        "-probesize",
                        "524288",
                        "-an",
                        "-i",
                        url,
                        "-map",
                        "0:v:0",
                        "-an",
                        "-vf",
                        f"fps={fps},scale={w}:-2:flags=lanczos",
                        "-c:v",
                        "libx264",
                        "-threads",
                        "2",
                        "-preset",
                        "fast",
                        "-profile:v",
                        "high",
                        "-pix_fmt",
                        "yuv420p",
                        "-tune",
                        "zerolatency",
                        "-crf",
                        str(crf),
                        "-maxrate",
                        maxrate,
                        "-bufsize",
                        f"{int(maxrate[:-1]) * 2}k",
                        "-g",
                        str(fps * 2),
                        "-keyint_min",
                        str(fps),
                        "-sc_threshold",
                        "0",
                        "-force_key_frames",
                        "expr:gte(t,n_forced*2)",
                        "-f",
                        "mp4",
                        "-movflags",
                        "+empty_moov+default_base_moof",
                        "-frag_duration",
                        "500000",
                        "-flush_packets",
                        "1",
                        "-max_muxing_queue_size",
                        "512",
                        "pipe:1",
                    ]
                else:
                    cmd = [
                        ffmpeg,
                        "-threads",
                        "2",
                        "-hide_banner",
                        "-loglevel",
                        "error",
                        "-rtsp_transport",
                        "tcp",
                        "-analyzeduration",
                        "300000",
                        "-probesize",
                        "131072",
                        "-an",
                        "-i",
                        url,
                        "-map",
                        "0:v:0",
                        "-an",
                        "-vf",
                        f"fps={fps},scale={w}:-2:flags=fast_bilinear",
                        "-c:v",
                        "mjpeg",
                        "-q:v",
                        "7",
                        "-f",
                        "mjpeg",
                        "-flush_packets",
                        "1",
                        "pipe:1",
                    ]
                cmd = [str(a) for a in cmd]
                self.proc = await asyncio.create_subprocess_exec(
                    *cmd,
                    stdout=asyncio.subprocess.PIPE,
                    stderr=subprocess.DEVNULL,
                    limit=4 * 1024 * 1024,
                )
                assert self.proc.stdout is not None
                try:
                    await self._pump(self.proc.stdout)
                finally:
                    p = self.proc
                    if p is not None and p.returncode is None:
                        with contextlib.suppress(ProcessLookupError):
                            p.kill()
                        with contextlib.suppress(Exception):
                            await asyncio.wait_for(p.wait(), timeout=3.0)
                    self.proc = None
                # Did _pump produce any subscriber media before ending?
                produced_media = self._produced_any
                if produced_media or self._stopping or attempt == 1:
                    break
                log.warning("dss %s %s produced no frames on first attempt; recycling RTSP bridge and retrying", self.mode, self.cid)
                with contextlib.suppress(Exception):
                    await _bridge.restart(self.settings)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - push error sentinel to subscribers
            log.info("dss %s encoder stopped (%s): %s", self.mode, self.cid, exc)
        finally:
            self._stopping = True
            self._broadcast(b"")

    async def _pump(self, stdout: asyncio.StreamReader) -> None:
        if self.mode == "mjpeg":
            buf = bytearray()
            deadline = time.monotonic() + MJPEG_MAX_SECONDS
            while time.monotonic() < deadline:
                chunk = await asyncio.wait_for(stdout.read(32768), timeout=20)
                if not chunk:
                    break
                buf.extend(chunk)
                while True:
                    s = buf.find(b"\xff\xd8")
                    e = buf.find(b"\xff\xd9", s + 2) if s >= 0 else -1
                    if s < 0 or e < 0:
                        if len(buf) > 512 * 1024:
                            del buf[:-1024]
                        break
                    jpg = bytes(buf[s : e + 2])
                    del buf[: e + 2]
                    self._produced_any = True
                    self._last_media_mono = time.monotonic()
                    self._broadcast(jpg)
            return

        # fMP4: accumulate ftyp(+free) until moov arrives -> set self.header once and
        # deliver init to current subscribers; then emit complete moof+mdat pairs.
        buf = bytearray()
        init_acc = bytearray()

        # No 1-hour hard deadline: long viewers/recordings stay attached until
        # media actually stalls or ffmpeg exits.
        while True:
            # Drain all complete boxes currently buffered before reading more.
            while len(buf) >= 8:
                size = struct.unpack(">I", bytes(buf[0:4]))[0]
                typ = bytes(buf[4:8])
                hdr_len = 8
                if size == 1:
                    if len(buf) < 16:
                        break
                    size = struct.unpack(">Q", bytes(buf[8:16]))[0]
                    hdr_len = 16
                if size < hdr_len or size > 16 * 1024 * 1024:
                    # Resync to next plausible box boundary.
                    del buf[0]
                    continue
                if len(buf) < size:
                    break
                box = bytes(buf[:size])
                del buf[:size]

                if not self.header:
                    init_acc.extend(box)
                    if typ == b"moov":
                        self.header = bytes(init_acc)
                        init_acc.clear()
                        for q in list(self.subs):
                            self._init_unread[q] = True
                            with contextlib.suppress(asyncio.QueueFull):
                                q.put_nowait(self.header)
                elif typ in (b"moof", b"mdat"):
                    pending = getattr(self, "_pending_moof", b"")
                    if typ == b"moof":
                        pending += box
                    else:
                        self._produced_any = True
                        self._last_media_mono = time.monotonic()
                        self._broadcast(pending + box)
                        pending = b""
                    self._pending_moof = pending
                # Ignore other boxes after moov (they are not needed by MSE).

            if len(buf) > 16 * 1024 * 1024:
                buf.clear()
            try:
                chunk = await asyncio.wait_for(stdout.read(65536), timeout=25)
            except TimeoutError:
                # Mid-stream stall: end subscribers so WS reconnects cleanly.
                break
            if not chunk:
                break
            buf.extend(chunk)


_hubs: dict[tuple[str, str, str], Any] = {}


def _hub_task_dead(hub: Any) -> bool:
    """True if the hub's worker exited or hub is stopping (will never push again)."""
    if getattr(hub, "_stopping", False):
        return True
    t = getattr(hub, "task", None)
    return t is not None and t.done()


def _discard_dead_hub(hub: Any, relay_mgr: Any) -> None:
    """Detach a dead hub locally WITHOUT broadcasting stream 'stop' to the school.

    The replacement hub immediately sends its own 'start'; a late 'stop' from the
    retired hub would shorten the lease of the fresh encoder on the agent.
    """
    from .dss_relay import RemoteHub  # noqa: PLC0415

    with contextlib.suppress(Exception):
        if isinstance(hub, RemoteHub):
            hub._stopping = True
            hub.mgr._forget(hub)
            t = hub.task
            if t is not None and not t.done():
                t.cancel()
        elif hasattr(hub, "_kill"):
            hub._kill()
        else:
            t = getattr(hub, "task", None)
            if t is not None and not t.done():
                t.cancel()


def _hub_direct_forced(relay_mgr: Any, cid: str) -> bool:
    """True when the user forced direct mode or this cid is in relay cooldown."""
    sync = getattr(relay_mgr, "sync_mode_from_cache", None)
    if callable(sync):
        with contextlib.suppress(Exception):
            sync()
    if getattr(relay_mgr, "mode", "auto") == "direct":
        return True
    in_cd = getattr(relay_mgr, "in_cooldown", None)
    if callable(in_cd):
        with contextlib.suppress(Exception):
            return bool(in_cd(cid))
    return False


def _retire_hub(hub: Any, relay_mgr: Any, *, send_stop: bool = True) -> None:
    """Gracefully stop a hub so attached viewers reconnect onto the new mode."""
    from .dss_relay import RemoteHub  # noqa: PLC0415

    if isinstance(hub, RemoteHub):
        with contextlib.suppress(Exception):
            hub._terminate_subscribers()
        if send_stop:
            with contextlib.suppress(Exception):
                hub.stop()
    else:
        with contextlib.suppress(Exception):
            hub.stop()


async def acquire_hub(
    cid: str,
    mode: str,
    quality: str,
    settings: Any,
    *,
    for_recording: bool = False,
) -> tuple[Any, asyncio.Queue[bytes]]:
    from .dss_relay import RemoteHub, manager as relay_mgr  # noqa: PLC0415

    direct_forced = _hub_direct_forced(relay_mgr, cid)
    key = (cid, mode, quality)
    for k in list(_hubs):
        h = _hubs[k]
        if _hub_task_dead(h):
            _discard_dead_hub(h, relay_mgr)
            _hubs.pop(k, None)
        elif h.ref_count == 0 and (h.task is None or h.task.done()):
            _discard_dead_hub(h, relay_mgr)
            _hubs.pop(k, None)
    hub = _hubs.get(key)
    if hub is not None and isinstance(hub, RemoteHub) and (direct_forced or not relay_mgr.online or hub._stopping):
        # Mode forced to direct / cid cooling down / relay offline: retire RemoteHub
        # and let the next block build a local StreamHub. Existing local StreamHubs
        # are intentionally kept even when relay comes back online (avoids mid-stream
        # source flip / corrupted frames).
        _retire_hub(hub, relay_mgr, send_stop=(direct_forced or not relay_mgr.online))
        _hubs.pop(key, None)
        hub = None
    if hub is not None and _hub_task_dead(hub):
        _discard_dead_hub(hub, relay_mgr)
        _hubs.pop(key, None)
        hub = None
    if hub is None:
        if relay_mgr.online and not direct_forced:
            candidate = relay_mgr.hubs.get(key)
            if candidate is not None and (candidate._stopping or _hub_task_dead(candidate)):
                relay_mgr._forget(candidate)
                candidate = None
            if candidate is None:
                hub = RemoteHub(cid, mode, quality, relay_mgr)
                relay_mgr.hubs[key] = hub
            else:
                hub = candidate
            _hubs[key] = hub
        else:
            hub = StreamHub(cid, mode, quality, settings)
            _hubs[key] = hub
    try:
        q = await hub.add_subscriber(for_recording=for_recording)
    except TypeError:
        q = await hub.add_subscriber()
    except RuntimeError:
        # Hub began stopping between lookup and subscription: discard and retry once.
        _hubs.pop(key, None)
        _discard_dead_hub(hub, relay_mgr)
        return await acquire_hub(cid, mode, quality, settings, for_recording=for_recording)
    return hub, q


# ---------------------------------------------------------------------------
# Independent live audio fan-out (PCM s16le 16kHz mono over WebSocket)
# ---------------------------------------------------------------------------


AUDIO_PCM_RATE = 16000
AUDIO_START_TIMEOUT_S = 12.0
AUDIO_IDLE_READ_TIMEOUT_S = 15.0


class AudioHub:
    """One audio-only ffmpeg pull per channel, shared by all sound-enabled viewers.

    Raw s16le PCM is muxer-free, so cameras whose audio track is silent or absent
    can never block video playback. Viewers that lag drop stale audio chunks.
    """

    def __init__(self, cid: str, settings: Any) -> None:
        self.cid = cid
        self.settings = settings
        self.proc: asyncio.subprocess.Process | None = None
        self.task: asyncio.Task[None] | None = None
        self.subs: set[asyncio.Queue[bytes]] = set()
        self.ref_count = 0
        self.lock = asyncio.Lock()
        self._last_media_mono = 0.0

    async def add_subscriber(self) -> asyncio.Queue[bytes]:
        q: asyncio.Queue[bytes] = asyncio.Queue(maxsize=20)
        async with self.lock:
            self.subs.add(q)
            self.ref_count += 1
            if self.task is None or self.task.done():
                self.task = asyncio.create_task(self._run(), name=f"dss-audio-{self.cid}")
        return q

    async def remove_subscriber(self, q: asyncio.Queue[bytes]) -> None:
        async with self.lock:
            self.subs.discard(q)
            self.ref_count = max(0, self.ref_count - 1)
            if self.ref_count == 0:
                asyncio.get_event_loop().call_later(IDLE_STOP_GRACE_S, self._stop_if_idle_sync)

    def _stop_if_idle_sync(self) -> None:
        if self.ref_count == 0:
            self._kill()

    def _kill(self) -> None:
        t = self.task
        self.task = None
        p = self.proc
        self.proc = None
        if p is not None and p.returncode is None:
            with contextlib.suppress(ProcessLookupError):
                p.kill()
        if t is not None and not t.done():
            t.cancel()

    def _broadcast(self, data: bytes) -> None:
        if data:
            self._last_media_mono = time.monotonic()
        for q in list(self.subs):
            while q.full():
                with contextlib.suppress(asyncio.QueueEmpty):
                    q.get_nowait()
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(data)

    async def _run(self) -> None:
        try:
            await _bridge.ensure(self.settings)
            pool = get_pool(self.settings)
            url = await pool.start_video(self.cid)
            ffmpeg = shutil.which("ffmpeg") or "ffmpeg"
            cmd = [
                ffmpeg,
                "-threads",
                "1",
                "-hide_banner",
                "-loglevel",
                "error",
                "-rtsp_transport",
                "tcp",
                "-analyzeduration",
                "1000000",
                "-probesize",
                "262144",
                "-vn",
                "-i",
                url,
                "-map",
                "0:a:0?",
                "-ac",
                "1",
                "-ar",
                str(AUDIO_PCM_RATE),
                "-acodec",
                "pcm_s16le",
                "-f",
                "s16le",
                "pipe:1",
            ]
            self.proc = await asyncio.create_subprocess_exec(
                *cmd,
                stdout=asyncio.subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                limit=1024 * 1024,
            )
            assert self.proc.stdout is not None
            stdout = self.proc.stdout
            first_timeout = True
            empty_rounds = 0
            carry = b""
            while True:
                try:
                    timeout = AUDIO_START_TIMEOUT_S if first_timeout else 10.0
                    chunk = await asyncio.wait_for(stdout.read(3200), timeout=timeout)
                except TimeoutError:
                    first_timeout = False
                    empty_rounds += 1
                    if empty_rounds >= 6:
                        break
                    # Empty chunk = heartbeat "no audio packets right now" (silent).
                    self._broadcast(b"")
                    continue
                empty_rounds = 0
                first_timeout = False
                if not chunk:
                    break
                if carry:
                    chunk = carry + chunk
                    carry = b""
                # Guarantee 16-bit sample alignment (even byte count) on every WS frame.
                if len(chunk) % 2:
                    carry = chunk[-1:]
                    chunk = chunk[:-1]
                if chunk:
                    self._broadcast(chunk)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - notify subscribers stream ended
            log.debug("dss audio %s stopped: %s", self.cid, exc)
        finally:
            # Empty sentinel tells WS senders to report "no audio / ended" to clients.
            self._broadcast(b"")
            p = self.proc
            self.proc = None
            if p is not None and p.returncode is None:
                with contextlib.suppress(ProcessLookupError):
                    p.kill()
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(p.wait(), timeout=3.0)


_audio_hubs: dict[str, Any] = {}


async def acquire_audio_hub(cid: str, settings: Any) -> tuple[Any, asyncio.Queue[bytes]]:
    from .dss_relay import RemoteHub, manager as relay_mgr  # noqa: PLC0415

    direct_forced = _hub_direct_forced(relay_mgr, cid)
    for k in list(_audio_hubs):
        h = _audio_hubs[k]
        if _hub_task_dead(h) or (h.ref_count == 0 and (h.task is None or h.task.done())):
            _discard_dead_hub(h, relay_mgr)
            _audio_hubs.pop(k, None)
    hub = _audio_hubs.get(cid)
    if isinstance(hub, RemoteHub) and (direct_forced or not relay_mgr.online):
        _retire_hub(hub, relay_mgr, send_stop=(direct_forced or not relay_mgr.online))
        _audio_hubs.pop(cid, None)
        hub = None
    if hub is not None and _hub_task_dead(hub):
        _discard_dead_hub(hub, relay_mgr)
        _audio_hubs.pop(cid, None)
        if isinstance(hub, RemoteHub):
            relay_mgr.hubs.pop((cid, "audio", "mid"), None)
        hub = None
    if hub is None:
        if relay_mgr.online and not direct_forced:
            key = (cid, "audio", "mid")
            hub = relay_mgr.hubs.get(key)
            if hub is not None and _hub_task_dead(hub):
                _discard_dead_hub(hub, relay_mgr)
                relay_mgr.hubs.pop(key, None)
                hub = None
            if hub is None:
                hub = RemoteHub(cid, "audio", "mid", relay_mgr)
                relay_mgr.hubs[key] = hub
            _audio_hubs[cid] = hub
        else:
            hub = AudioHub(cid, settings)
            _audio_hubs[cid] = hub
    q = await hub.add_subscriber()
    return hub, q


async def close_dss(app: Any) -> None:
    from .dss_record import manager as rec_mgr  # noqa: PLC0415

    with contextlib.suppress(Exception):
        from .dss_record_captions import recording_captions

        await recording_captions.close()
    with contextlib.suppress(Exception):
        from .dss_captions import close_captions

        await close_captions()
    with contextlib.suppress(Exception):
        await rec_mgr.close()
    for hub in list(_hubs.values()):
        if hub.task and not hub.task.done():
            hub.task.cancel()
    _hubs.clear()
    for hub in list(_audio_hubs.values()):
        hub._kill() if hasattr(hub, "_kill") else hub.stop()
    _audio_hubs.clear()
    for p in list(_pools.values()):
        await p.stop_keepalive()
    await _bridge.close()


@router.get("/status")
async def dss_status(request: Request) -> dict[str, Any]:
    return get_pool(get_settings(request)).status()


# ---------------------------------------------------------------------------
# Link topology / link mode (relay vs local direct)
# ---------------------------------------------------------------------------

_bridge_health_cache: dict[str, Any] = {"checked": 0.0, "port": 0, "healthy": False}


def _tcp_probe(port: int) -> bool:
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=0.5):
            return True
    except OSError:
        return False


async def _bridge_healthy(settings: Any) -> bool:
    port = int(getattr(settings, "dss_local_bridge_port", 19100) or 19100)
    now = time.monotonic()
    cache = _bridge_health_cache
    if cache.get("port") == port and now - float(cache.get("checked") or 0.0) < 5.0:
        return bool(cache.get("healthy"))
    healthy = await asyncio.to_thread(_tcp_probe, port)
    cache.update({"port": port, "checked": time.monotonic(), "healthy": healthy})
    return healthy


def apply_link_mode(mode: str) -> str:
    """Apply a link mode change to the runtime manager and retire mismatched hubs."""
    from .dss_relay import RemoteHub, manager as relay_mgr  # noqa: PLC0415

    relay_mgr.apply_mode(mode)
    if mode == "direct":
        for key, hub in list(_hubs.items()):
            if isinstance(hub, RemoteHub):
                _retire_hub(hub, relay_mgr, send_stop=True)
                _hubs.pop(key, None)
        for key, hub in list(_audio_hubs.items()):
            if isinstance(hub, RemoteHub):
                _retire_hub(hub, relay_mgr, send_stop=True)
                _audio_hubs.pop(key, None)
    return relay_mgr.mode


def _find_stream_hub(cid: str, relay_mgr: Any = None) -> Any:
    candidates: list[tuple[tuple[str, str, str], Any]] = []
    seen: set[int] = set()
    pools: list[dict[Any, Any]] = [dict(_hubs)]
    if relay_mgr is not None:
        pools.append(dict(getattr(relay_mgr, "hubs", {}) or {}))
    for pool in pools:
        for key, hub in list(pool.items()):
            if not isinstance(key, tuple) or len(key) < 3 or key[0] != cid:
                continue
            if id(hub) in seen or _hub_task_dead(hub):
                continue
            seen.add(id(hub))
            candidates.append((key, hub))
    candidates.sort(key=lambda kv: 0 if kv[0][1] == "mp4" else 1)
    if candidates:
        return candidates[0][1]
    audio = _audio_hubs.get(cid)
    if audio is not None and not _hub_task_dead(audio):
        return audio
    return None


def _stream_info_for(cid: str, relay_mgr: Any, now: float) -> dict[str, Any]:
    from .dss_relay import RemoteHub  # noqa: PLC0415

    hub = _find_stream_hub(cid, relay_mgr)
    empty = {
        "cid": cid,
        "source_type": "none",
        "source_agent": None,
        "quality": "",
        "mode": "",
        "viewers": 0,
        "restarts": 0,
        "fallback_active": False,
        "last_media_age_s": None,
    }
    if hub is None:
        return empty
    is_remote = isinstance(hub, RemoteHub)
    viewers = getattr(hub, "ref_count", None)
    if viewers is None:
        viewers = len(getattr(hub, "subs", ()) or ())
    last_m = float(getattr(hub, "_last_media_mono", 0.0) or 0.0)
    if is_remote:
        media_seen = bool(getattr(hub, "_received_media", False))
        relay_ok = bool(relay_mgr.online) and not getattr(hub, "_stopping", False)
        source_type = "relay" if relay_ok else "none"
        source_agent = (getattr(hub, "source_agent", None) or getattr(hub, "pinned_agent", None)) if relay_ok else None
        restarts = int(getattr(hub, "restart_count", 0) or 0)
        quality = str(getattr(hub, "quality", "") or "")
        mode = str(getattr(hub, "mode", "") or "")
    elif isinstance(hub, (StreamHub, AudioHub)):
        if isinstance(hub, AudioHub):
            media_seen = bool(getattr(hub, "_last_media_mono", 0.0) or 0.0)
            mode = "audio"
            quality = "mid"
        else:
            media_seen = bool(getattr(hub, "_produced_any", False))
            mode = str(getattr(hub, "mode", "") or "")
            quality = str(getattr(hub, "quality", "") or "")
        source_type = "direct"
        source_agent = None
        restarts = 0
    else:
        return empty
    last_age = round(max(0.0, now - last_m), 3) if (last_m and media_seen) else None
    in_cooldown = False
    in_cd_fn = getattr(relay_mgr, "in_cooldown", None)
    if callable(in_cd_fn):
        with contextlib.suppress(Exception):
            in_cooldown = bool(in_cd_fn(cid))
    fallback_active = bool(getattr(relay_mgr, "mode", "auto") == "auto" and source_type == "direct" and in_cooldown)
    return {
        "cid": cid,
        "source_type": source_type,
        "source_agent": source_agent,
        "quality": quality,
        "mode": mode,
        "viewers": int(viewers),
        "restarts": restarts,
        "fallback_active": fallback_active,
        "last_media_age_s": last_age,
    }


@router.get("/link-topology")
async def dss_link_topology(request: Request, cid: str | None = Query(default=None)) -> dict[str, Any]:
    from .dss_relay import RemoteHub, manager as relay_mgr  # noqa: PLC0415

    database = getattr(request.app.state, "db", None)
    with contextlib.suppress(Exception):
        await relay_mgr.load_mode(database)
    s = get_settings(request)
    now = time.monotonic()
    stream = _stream_info_for(cid, relay_mgr, now) if cid else None
    cid_hubs: list[Any] = []
    if cid:
        seen: set[int] = set()
        for hub in list(relay_mgr.hubs.values()) + list(_hubs.values()):
            if id(hub) in seen or not isinstance(hub, RemoteHub):
                continue
            if getattr(hub, "cid", None) == cid:
                seen.add(id(hub))
                cid_hubs.append(hub)
    known = relay_mgr.known_agents()
    agents: list[dict[str, Any]] = []
    for name in sorted(known):
        lanes = relay_mgr.agent_lanes(name)
        online = lanes > 0
        connected, disconnected, bytes_recent, media_age = relay_mgr.agent_recent_counts(name, now)
        active_streams = sum(
            1
            for hub in relay_mgr.hubs.values()
            if isinstance(hub, RemoteHub)
            and not getattr(hub, "_stopping", False)
            and (getattr(hub, "pinned_agent", None) == name or getattr(hub, "source_agent", None) == name)
        )
        selected = any(
            getattr(hub, "pinned_agent", None) == name or getattr(hub, "source_agent", None) == name for hub in cid_hubs
        )
        is_source = bool(
            stream
            and stream.get("source_type") == "relay"
            and stream.get("source_agent") == name
        )
        if not online:
            status = "offline"
        elif disconnected >= 3 or (media_age is not None and media_age > 10.0):
            status = "degraded"
        elif active_streams == 0:
            status = "idle"
        else:
            status = "healthy"
        agents.append(
            {
                "name": name,
                "lanes": lanes,
                "online": online,
                "connected_recent": connected,
                "disconnected_recent": disconnected,
                "bytes_recent": bytes_recent,
                "media_age_s": round(media_age, 3) if media_age is not None else None,
                "active_streams": active_streams,
                "selected_for_cid": bool(selected),
                "is_source": is_source,
                "status": status,
            }
        )
    healthy_bridge = await _bridge_healthy(s)
    return {
        "mode": getattr(relay_mgr, "mode", "auto"),
        "relay_online": bool(relay_mgr.online),
        "lane_count": len(relay_mgr.lanes),
        "agents": agents,
        "bridge": {
            "healthy": bool(healthy_bridge),
            "host": str(getattr(s, "dss_rtsp_tunnel_host", "") or ""),
        },
        "stream": stream,
    }


@router.post("/link-mode")
async def dss_link_mode(request: Request) -> dict[str, Any]:
    from .dss_relay import manager as relay_mgr  # noqa: PLC0415

    try:
        body = await request.json()
    except Exception:  # noqa: BLE001
        body = None
    if not isinstance(body, dict):
        raise AppError("BAD_REQUEST", "请求体不合法", http_status=400)
    mode = str(body.get("mode") or "").strip()
    if mode not in ("auto", "direct"):
        raise AppError("BAD_REQUEST", "mode 只能是 auto 或 direct", http_status=400)
    database = getattr(request.app.state, "db", None)
    try:
        await relay_mgr.set_mode(database, mode)
    except Exception as exc:  # noqa: BLE001
        log.warning("dss link-mode persist failed, applying runtime only: %s", exc)
        relay_mgr.apply_mode(mode)
    apply_link_mode(mode)
    return {"mode": relay_mgr.mode}


def _merge_relay_cameras(base: list[dict[str, Any]], relay_cams: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Local DSS pool metadata is authoritative (remark names like 1-301 and floor groups).

    The school relay supplies reachability; its directory may miss remark names or
    transiently drop accounts, so it may only append new ids — never overwrite or
    shrink the local directory.
    """
    merged = [dict(c) for c in base]
    known = {str(c.get("id") or "") for c in merged}
    for rc in relay_cams:
        cid = str(rc.get("id") or "")
        if not cid or cid in known:
            continue
        name = str(rc.get("name") or "").strip()
        if not name or "$" in name or name == cid:
            name = ""
        if not name:
            continue
        merged.append(
            {
                "id": cid,
                "name": name,
                "org": str(rc.get("org") or name),
                "group": str(rc.get("group") or "其他"),
                "org_path": str(rc.get("org_path") or rc.get("group") or name),
            }
        )
        known.add(cid)
    return merged


@router.get("/cameras")
async def dss_cameras(request: Request, force: int = Query(default=0)) -> dict[str, Any]:
    pool = get_pool(get_settings(request))
    pool.start_keepalive()
    # Keep default no-kwarg call so custom pools/fakes with list_channels(self) work.
    # Hard-cap total budget at 4s so a slow DSS tunnel never exceeds the 12s browser budget.
    try:
        channels = await asyncio.wait_for(
            pool.list_channels(force=True) if force else pool.list_channels(), timeout=4.0
        )
    except Exception as exc:  # noqa: BLE001
        pool._load_channels_disk()
        channels = list(pool._merged_cache or [])
        if not channels:
            raise
        log.info("dss /cameras using disk cache fallback after refresh error: %s", exc)
    from .dss_relay import manager as relay_mgr  # noqa: PLC0415

    if relay_mgr.online:
        relay_cams = relay_mgr.cameras_cache
        if force or not channels or not relay_cams:
            with contextlib.suppress(Exception):
                fetched = await asyncio.wait_for(relay_mgr.fetch_cameras(timeout=1.5), timeout=2.0)
                if fetched:
                    relay_cams = fetched
        if relay_cams:
            channels = _merge_relay_cameras(channels, relay_cams)
    return {"cameras": channels}


@router.get("/stream/{cid}")
async def dss_stream(
    cid: str,
    request: Request,
    q: str = Query(default="low"),
) -> StreamingResponse:
    """Low-bandwidth MJPEG stream (for Chromium 81 watch compatibility)."""

    s = get_settings(request)
    if not CHANNEL_ID_RE.match(cid):
        raise AppError.bad_request("通道 ID 不合法")
    if q not in ("low", "mid", "hd"):
        q = "low"
    get_pool(s).start_keepalive()
    hub, queue = await acquire_hub(cid, "mjpeg", q, s)

    async def generate():
        started = time.monotonic()
        try:
            while time.monotonic() - started < MJPEG_MAX_SECONDS:
                if await request.is_disconnected():
                    break
                try:
                    jpg = await asyncio.wait_for(queue.get(), timeout=15)
                except TimeoutError:
                    break
                if not jpg:
                    break
                yield b"--frame\r\nContent-Type: image/jpeg\r\n\r\n" + jpg + b"\r\n"
        except ConnectionError as exc:
            log.debug("dss mjpeg client disconnected: %s", exc)
        finally:
            await hub.remove_subscriber(queue)

    headers = {
        "Content-Type": "multipart/x-mixed-replace; boundary=frame",
        "Cache-Control": "no-store, no-cache, must-revalidate",
        "Pragma": "no-cache",
        "X-Accel-Buffering": "no",
    }
    return StreamingResponse(generate(), headers=headers)


async def _authorize_dss_ws(websocket: WebSocket) -> bool:
    settings = websocket.app.state.settings
    token = websocket.cookies.get(SESSION_COOKIE) or ""
    if not token:
        # Fallback to header for non-cookie clients, or ?token= when a browser
        # WebView drops cross-path/SameSite cookies during the WS handshake.
        auth = websocket.headers.get("authorization", "")
        if auth.lower().startswith("bearer "):
            token = auth[7:].strip()
        elif isinstance(websocket.query_params, dict) or hasattr(websocket, "query_params"):
            with contextlib.suppress(Exception):
                token = websocket.query_params.get("token", "")
    payload, _ = evaluate_session(
        token,
        secret_key=settings.secret_key,
        current_pwv=int(getattr(websocket.app.state, "credential_version", 0) or 0),
    )
    if payload is None:
        await websocket.close(code=4401)
        return False
    if str(payload.get("role") or "admin") != "admin":
        database = getattr(websocket.app.state, "db", None)
        allowed = False
        if database is not None:
            from ..core.models import ConsoleUser  # noqa: PLC0415
            from .permissions import user_features, user_id_from_payload  # noqa: PLC0415

            uid = user_id_from_payload(payload)
            if uid is not None:
                async with database.sessionmaker() as db_session:
                    user = await db_session.get(ConsoleUser, uid)
                    if (
                        user is not None
                        and int(user.enabled or 0) == 1
                        and int(payload.get("pv", 0) or 0) == int(user.token_version or 1)
                    ):
                        allowed = "dss" in user_features(user)
        if not allowed:
            await websocket.close(code=4403)
            return False
    return True


AUDIO_ENHANCE_FILTER = "highpass=f=120,afftdn=nr=12:nf=-30,lowpass=f=7600"


async def _send_audio_enhanced(websocket: WebSocket, queue: asyncio.Queue[bytes]) -> None:
    """Push listening-enhanced PCM (ffmpeg afftdn chain) from raw AudioHub chunks.

    One single-threaded ffmpeg process per enhanced listener. Never used for ASR
    captions: they keep consuming the raw AudioHub branch directly.
    """
    ffmpeg = shutil.which("ffmpeg") or "ffmpeg"
    cmd = [
        ffmpeg,
        "-hide_banner",
        "-loglevel",
        "error",
        "-threads",
        "1",
        "-filter_threads",
        "1",
        "-probesize",
        "32",
        "-analyzeduration",
        "0",
        "-f",
        "s16le",
        "-ar",
        str(AUDIO_PCM_RATE),
        "-ac",
        "1",
        "-i",
        "pipe:0",
        "-af",
        AUDIO_ENHANCE_FILTER,
        "-flush_packets",
        "1",
        "-f",
        "s16le",
        "-ar",
        str(AUDIO_PCM_RATE),
        "-ac",
        "1",
        "pipe:1",
    ]
    proc = await asyncio.create_subprocess_exec(
        *cmd,
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        limit=1024 * 1024,
    )
    assert proc.stdin is not None and proc.stdout is not None

    async def feed() -> None:
        silent_since: float | None = None
        silent_reported = False
        while True:
            try:
                data = await asyncio.wait_for(queue.get(), timeout=AUDIO_IDLE_READ_TIMEOUT_S)
            except TimeoutError:
                data = b""
            now = time.monotonic()
            if not data:
                if silent_since is None:
                    silent_since = now
                quiet_for = now - silent_since
                if quiet_for >= 12.0 and not silent_reported:
                    silent_reported = True
                    with contextlib.suppress(Exception):
                        await websocket.send_json({"type": "status", "state": "silent"})
                if quiet_for >= 70.0:
                    with contextlib.suppress(Exception):
                        await websocket.send_json({"type": "status", "state": "unavailable"})
                        await websocket.close(code=1000)
                    return
                continue
            silent_since = None
            silent_reported = False
            try:
                proc.stdin.write(data)
                await proc.stdin.drain()
            except (BrokenPipeError, ConnectionResetError):
                return

    async def forward() -> None:
        carry = b""
        while True:
            chunk = await proc.stdout.read(3200)
            if not chunk:
                return
            chunk = carry + chunk
            aligned = len(chunk) - len(chunk) % 2
            carry = chunk[aligned:]
            if aligned:
                await websocket.send_bytes(chunk[:aligned])

    feed_task: asyncio.Task[None] | None = None
    fwd_task: asyncio.Task[None] | None = None
    try:
        await websocket.send_json({"type": "init", "format": "pcm_s16le", "sampleRate": AUDIO_PCM_RATE})
        feed_task = asyncio.create_task(feed())
        fwd_task = asyncio.create_task(forward())
        done, _ = await asyncio.wait({feed_task, fwd_task}, return_when=asyncio.FIRST_COMPLETED)
        for t in done:
            await t
    finally:
        tasks = [t for t in (feed_task, fwd_task) if t is not None]
        for t in tasks:
            if not t.done():
                t.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        with contextlib.suppress(Exception):
            proc.stdin.close()
        if proc.returncode is None:
            with contextlib.suppress(ProcessLookupError):
                proc.kill()
            with contextlib.suppress(Exception):
                await asyncio.wait_for(proc.wait(), timeout=3.0)


@ws_router.websocket("/ws-audio/{cid}")
async def dss_audio_ws(websocket: WebSocket, cid: str, enhance: int = 0) -> None:
    """Live audio push: PCM s16le 16 kHz mono binary frames, independent of video.

    ``enhance=1`` pipes the stream through the server-side listening cleanup
    chain (highpass + afftdn spectral denoise + lowpass). Captions always use raw.
    """

    settings = websocket.app.state.settings
    if not await _authorize_dss_ws(websocket):
        return
    if not CHANNEL_ID_RE.match(cid) or enhance not in (0, 1):
        await websocket.close(code=4400)
        return

    await websocket.accept()
    get_pool(settings).start_keepalive()
    hub, queue = await acquire_audio_hub(cid, settings)

    async def sender() -> None:
        await websocket.send_json({"type": "init", "format": "pcm_s16le", "sampleRate": AUDIO_PCM_RATE})
        silent_since: float | None = None
        silent_reported = False
        while True:
            try:
                data = await asyncio.wait_for(queue.get(), timeout=AUDIO_IDLE_READ_TIMEOUT_S)
            except TimeoutError:
                data = b""
            now = time.monotonic()
            if not data:
                if silent_since is None:
                    silent_since = now
                quiet_for = now - silent_since
                # Within first 12s without any audio: still starting up.
                if quiet_for >= 12.0 and not silent_reported:
                    silent_reported = True
                    with contextlib.suppress(Exception):
                        await websocket.send_json({"type": "status", "state": "silent"})
                # After 70s completely silent hub (hub kills itself at ~60s), close cleanly.
                if quiet_for >= 70.0:
                    with contextlib.suppress(Exception):
                        await websocket.send_json({"type": "status", "state": "unavailable"})
                        await websocket.close(code=1000)
                    return
                continue
            silent_since = None
            silent_reported = False
            await websocket.send_bytes(data)

    task = asyncio.create_task(_send_audio_enhanced(websocket, queue) if enhance else sender())
    recv_task: asyncio.Task[Any] | None = None
    try:
        while not task.done():
            if recv_task is None:
                recv_task = asyncio.create_task(websocket.receive_text())
            done, _ = await asyncio.wait({task, recv_task}, return_when=asyncio.FIRST_COMPLETED)
            if task in done:
                if not task.cancelled() and task.exception() is not None:
                    log.warning("dss audio sender failed cid=%s enhance=%s: %s", cid, enhance, task.exception())
                with contextlib.suppress(Exception):
                    await websocket.send_json({"type": "status", "state": "unavailable"})
                if recv_task in done and not recv_task.cancelled():
                    with contextlib.suppress(asyncio.CancelledError, Exception):
                        recv_task.exception()
                break
            if recv_task in done:
                with contextlib.suppress(asyncio.TimeoutError):
                    msg = recv_task.exception()
                    if msg is not None:
                        break
                recv_task = None
    except (WebSocketDisconnect, asyncio.TimeoutError, asyncio.CancelledError, RuntimeError):
        log.debug("dss audio ws exited normally")
    finally:
        tasks_to_reap = [task]
        if recv_task is not None and not recv_task.done():
            recv_task.cancel()
            tasks_to_reap.append(recv_task)
        task.cancel()
        await asyncio.gather(*tasks_to_reap, return_exceptions=True)
        try:
            await hub.remove_subscriber(queue)
        finally:
            with contextlib.suppress(Exception):
                await websocket.close(code=1000)


@ws_router.websocket("/ws/{cid}")
async def dss_ws(websocket: WebSocket, cid: str, q: str = "mid") -> None:
    """Low-latency fMP4 (H.264 video) push over WebSocket (auth via session cookie)."""

    settings = websocket.app.state.settings
    if not await _authorize_dss_ws(websocket):
        return
    if not CHANNEL_ID_RE.match(cid) or q not in ("low", "mid", "hd"):
        await websocket.close(code=4400)
        return

    await websocket.accept()
    get_pool(settings).start_keepalive()
    hub, queue = await acquire_hub(cid, "mp4", q, settings)

    async def sender() -> None:
        # Always send init JSON + one init segment first, then pure media fragments.
        init_chunk = hub.header
        deadline = time.monotonic() + 30.0
        while not init_chunk and time.monotonic() < deadline:
            data = await asyncio.wait_for(queue.get(), timeout=max(1.0, deadline - time.monotonic()))
            if not data:
                with contextlib.suppress(Exception):
                    await websocket.close(code=1011)
                return
            init_chunk = hub.header
        if not init_chunk:
            with contextlib.suppress(Exception):
                await websocket.close(code=1011)
            return
        hub._init_unread.pop(queue, None)
        mime = f'video/mp4; codecs="{_extract_h264_codec(init_chunk)}"'
        if not MediaSourceMime_check(mime):
            mime = MP4_MIME
        await websocket.send_json({"type": "init", "mime": mime})
        await websocket.send_bytes(init_chunk)
        while True:
            data = await asyncio.wait_for(queue.get(), timeout=45)
            if not data:
                with contextlib.suppress(Exception):
                    await websocket.close(code=1011)
                return
            if data == init_chunk:
                # Never re-append init segment into an open SourceBuffer.
                continue
            await websocket.send_bytes(data)

    task = asyncio.create_task(sender())
    recv_task: asyncio.Task[Any] | None = None
    try:
        while not task.done():
            # Wait on either the sender or the client socket so a dead stream or
            # client disconnect releases the subscription immediately.
            if recv_task is None:
                recv_task = asyncio.create_task(websocket.receive_text())
            done, _ = await asyncio.wait({task, recv_task}, return_when=asyncio.FIRST_COMPLETED)
            if task in done:
                # Retrieve sender exception so asyncio never logs "Task exception was never retrieved".
                with contextlib.suppress(asyncio.CancelledError, Exception):
                    task.exception()
                if recv_task in done and not recv_task.cancelled():
                    with contextlib.suppress(asyncio.CancelledError, Exception):
                        recv_task.exception()
                break
            if recv_task in done:
                with contextlib.suppress(asyncio.TimeoutError):
                    msg = recv_task.exception()
                    if msg is not None:
                        break
                recv_task = None
    except (WebSocketDisconnect, asyncio.TimeoutError, asyncio.CancelledError, RuntimeError):
        log.debug("dss stream handler exited normally")
    finally:
        tasks_to_reap = [task]
        if recv_task is not None and not recv_task.done():
            recv_task.cancel()
            tasks_to_reap.append(recv_task)
        task.cancel()
        await asyncio.gather(*tasks_to_reap, return_exceptions=True)
        await hub.remove_subscriber(queue)


@ws_router.websocket("/ws-captions/{cid}")
async def dss_captions_ws(websocket: WebSocket, cid: str) -> None:
    from .dss_captions import caption_ws_handler  # noqa: PLC0415

    await caption_ws_handler(websocket, cid)


@router.get("/captions/status")
async def dss_captions_status(request: Request) -> dict[str, Any]:
    from .dss_captions import get_caption_hub, model_status  # noqa: PLC0415,F401

    return {"state": model_status(get_settings(request))}


# ---------------------------------------------------------------------------
# Background server-side recording (video + audio)
# ---------------------------------------------------------------------------


def _ensure_recorder(request: Request) -> Any:
    from .dss_record import manager as rec_mgr  # noqa: PLC0415

    rec_mgr.init(get_settings(request))
    return rec_mgr


def start_background_recorder(settings: Any) -> None:
    """Initialise recorder manager at app startup so saved schedules resume without HTTP traffic."""
    from .dss_record import manager as rec_mgr  # noqa: PLC0415

    pool = get_pool(settings)
    labels: dict[str, str] = {}
    with contextlib.suppress(Exception):
        pool._load_channels_disk()
        for c in pool._merged_cache or []:
            cid = str(c.get("id") or "")
            nm = str(c.get("name") or c.get("org") or "").strip()
            if cid and nm:
                labels[cid] = nm
    rec_mgr.init(settings, labels)


def _camera_labels(request: Request) -> dict[str, str]:
    labels: dict[str, str] = {}
    with contextlib.suppress(Exception):
        pool = get_pool(get_settings(request))
        pool._load_channels_disk()
        for c in pool._merged_cache or []:
            cid = str(c.get("id") or "")
            nm = str(c.get("name") or c.get("org") or "").strip()
            if cid and nm:
                labels[cid] = nm
    return labels


@router.post("/record/start")
async def dss_record_start(request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    body = await request.json()
    if not isinstance(body, dict):
        raise AppError.bad_request("请求体不合法")
    raw_cids = body.get("cids") if isinstance(body.get("cids"), list) else [body.get("cid")]
    cids: list[str] = []
    for c in raw_cids:
        cs = str(c or "")
        if not CHANNEL_ID_RE.match(cs):
            raise AppError.bad_request("通道 ID 不合法")
        if cs not in cids:
            cids.append(cs)
    if not cids:
        raise AppError.bad_request("请至少选择一个监控通道")
    quality = str(body.get("quality") or "720p")
    with_audio = bool(body.get("with_audio", True))
    duration_raw = body.get("duration_s")
    duration_s: int | None = None
    if duration_raw not in (None, "", 0, "0"):
        try:
            duration_s = int(duration_raw)
        except (TypeError, ValueError):
            raise AppError.bad_request("录制时长格式不正确") from None
    start_at_raw = body.get("start_at_ms")
    start_at_ms: int | None = None
    if start_at_raw not in (None, "", 0, "0"):
        try:
            start_at_ms = int(start_at_raw)
        except (TypeError, ValueError):
            raise AppError.bad_request("预约时间格式不正确") from None
    labels = _camera_labels(request)
    started: list[dict[str, Any]] = []
    errors: list[dict[str, str]] = []
    for cid in cids:
        try:
            task = rec_mgr.start(
                cid,
                labels.get(cid, cid),
                quality,
                with_audio=with_audio,
                duration_s=duration_s,
                start_at_ms=start_at_ms,
            )
            started.append(task.to_dict())
        except (ValueError, RuntimeError) as exc:
            errors.append({"cid": cid, "label": labels.get(cid, cid), "message": str(exc)})
    if not started and errors:
        raise AppError.bad_request("; ".join(f"{e['label']}: {e['message']}" for e in errors[:3]))
    return {"ok": not errors, "tasks": started, "errors": errors, "task": started[0] if started else None}


@router.post("/record/stop")
async def dss_record_stop(request: Request, cid: str = Query(...)) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    ok = await rec_mgr.stop(cid)
    return {"ok": ok}


@router.post("/record/dismiss")
async def dss_record_dismiss(request: Request, cid: str = Query(...)) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    ok = rec_mgr.dismiss(cid)
    return {"ok": ok}


@router.get("/record/tasks")
async def dss_record_tasks(request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    return {"tasks": rec_mgr.list_tasks(), "storage": rec_mgr.storage_info()}


@router.get("/record/files")
async def dss_record_files(request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    return {"files": rec_mgr.list_files(_camera_labels(request))}


def _stream_file_range(path: Path, request: Request, download: bool, filename: str) -> StreamingResponse:
    size = path.stat().st_size
    range_hdr = request.headers.get("range") or request.headers.get("Range")
    start, end = 0, max(0, size - 1)
    status = 200
    if range_hdr and range_hdr.startswith("bytes=") and not download:
        spec = range_hdr[6:].split(",", 1)[0].strip()
        parts = spec.split("-", 1)
        with contextlib.suppress(ValueError):
            if parts[0]:
                start = int(parts[0])
                if len(parts) > 1 and parts[1]:
                    end = min(end, int(parts[1]))
            elif len(parts) > 1 and parts[1]:
                start = max(0, size - int(parts[1]))
        if start >= size:
            start, end = 0, max(0, size - 1)
        status = 206
    length = max(0, end - start + 1)

    def iter_chunks():
        with path.open("rb") as f:
            f.seek(start)
            remaining = length
            while remaining > 0:
                chunk = f.read(min(256 * 1024, remaining))
                if not chunk:
                    break
                remaining -= len(chunk)
                yield chunk

    headers = {
        "Content-Type": "video/mp4",
        "Accept-Ranges": "bytes",
        "Content-Length": str(length),
        "Cache-Control": "private, max-age=0",
    }
    if download:
        import urllib.parse

        ascii_fallback = filename.encode("ascii", "ignore").decode() or "recording.mp4"
        headers["Content-Disposition"] = (
            f'attachment; filename="{ascii_fallback}"; '
            f"filename*=UTF-8''{urllib.parse.quote(filename, safe='')}"
        )
    if status == 206 and length > 0:
        headers["Content-Range"] = f"bytes {start}-{end}/{size}"
    return StreamingResponse(iter_chunks(), status_code=status, headers=headers)


@router.get("/record/files/{name}/captions")
async def dss_record_captions(
    name: str, request: Request, response: Response, start_s: float = Query(ge=0, le=86400, allow_inf_nan=False)
) -> dict[str, Any]:
    from .dss_record_captions import recording_captions

    response.headers["Cache-Control"] = "private, no-store"
    return await recording_captions.window(_ensure_recorder(request), name, start_s, request)


def _raise_webdav_read_error(exc: Exception) -> None:
    from .dss_webdav import WebDavUpstreamError  # noqa: PLC0415

    if isinstance(exc, WebDavUpstreamError) and exc.status_code in (404, 410):
        raise AppError("BAD_REQUEST", f"远端录像不存在（HTTP {exc.status_code}）", http_status=404) from None
    if isinstance(exc, WebDavUpstreamError):
        raise AppError("INTERNAL", f"从 WebDAV 读取录像失败：{exc}", retryable=True, http_status=502) from None
    if isinstance(exc, AppError):
        raise exc
    raise AppError("INTERNAL", f"从 WebDAV 读取录像失败：{exc}", retryable=True, http_status=502) from None


@router.get("/record/files/{name}/play")
async def dss_record_play(name: str, request: Request, proxy: int = Query(default=0)) -> Response:
    from fastapi.responses import RedirectResponse  # noqa: PLC0415

    rec_mgr = _ensure_recorder(request)
    p = rec_mgr.resolve_file(name)
    if p is not None:
        return _stream_file_range(p, request, False, name)
    if rec_mgr.webdav is not None and rec_mgr.webdav.has_remote(name):
        if not proxy and request.method == "GET":
            final_url: str | None = None
            try:
                final_url = await rec_mgr.webdav.resolve_remote_final_url(name)
            except Exception:  # noqa: BLE001
                final_url = None
            if isinstance(final_url, str) and final_url.startswith(("http://", "https://")):
                return RedirectResponse(
                    url=final_url,
                    status_code=302,
                    headers={"Cache-Control": "private, no-store"},
                )
        try:
            resp = await rec_mgr.webdav.open_remote_stream(
                name, request.headers.get("range"), False, head_only=request.method == "HEAD"
            )
        except Exception as exc:  # noqa: BLE001
            _raise_webdav_read_error(exc)
            raise AssertionError("unreachable") from exc
        if getattr(resp, "status_code", 200) >= 400:
            with contextlib.suppress(Exception):
                await resp.aclose()
            raise AppError("INTERNAL", "从 WebDAV 读取录像失败：上游返回错误状态", retryable=True, http_status=502)
        return resp
    raise AppError.gone("录像文件不存在")


@router.get("/record/files/{name}")
async def dss_record_download(name: str, request: Request, download: int = Query(default=0)) -> Response:
    rec_mgr = _ensure_recorder(request)
    p = rec_mgr.resolve_file(name)
    if p is not None:
        return _stream_file_range(p, request, bool(download), name)
    if rec_mgr.webdav is not None and rec_mgr.webdav.has_remote(name):
        try:
            return await rec_mgr.webdav.open_remote_stream(name, request.headers.get("range"), bool(download))
        except Exception as exc:  # noqa: BLE001
            _raise_webdav_read_error(exc)
            raise AssertionError("unreachable") from exc
    raise AppError.gone("录像文件不存在")


@router.get("/record/webdav/config")
async def dss_record_webdav_config(request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    return {"config": rec_mgr.webdav.public_config()}


@router.post("/record/webdav/config")
async def dss_record_webdav_save(request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    body = await request.json()
    if not isinstance(body, dict):
        raise AppError.bad_request("请求体不合法")
    try:
        cfg = rec_mgr.webdav.update_config(body)
    except ValueError as exc:
        raise AppError.bad_request(str(exc)) from None
    return {"ok": True, "config": cfg}


@router.post("/record/webdav/test")
async def dss_record_webdav_test(request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    return await rec_mgr.webdav.test_connection()


@router.delete("/record/files/{name}")
async def dss_record_delete(name: str, request: Request) -> dict[str, Any]:
    rec_mgr = _ensure_recorder(request)
    return {"ok": rec_mgr.delete_file(name)}
