"""Dahua DSS live video over REST API + MJPEG, no desktop client required.

Flow:
  1. Two-step ``/admin/API/accounts/authorize`` login (DSS 5-round MD5 signature)
     against the HTTPS base URL configured in ``OBS_DSS_API_BASE`` (typically a
     Cloudflare Tunnel URL to the campus SEEWO box).
  2. ``tree/deviceOrg`` lists visible channels; ``MTS.Video.StartVideo`` returns
     an RTSP URL plus a stream token.
  3. ffmpeg pulls the RTSP stream over TCP through a local ``cloudflared access
     tcp`` bridge (loopback only) and emits MJPEG frames, which watch browsers
     render with a plain ``<img>`` tag.

Credentials come exclusively from ``OBS_DSS_*`` environment settings and are
never logged or returned by the API.
"""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import http.cookiejar
import json
import logging
import os
import re
import shutil
import signal
import socket
import ssl
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

from fastapi import APIRouter, Depends, Query, Request
from fastapi.responses import StreamingResponse

from ..core.errors import AppError
from .deps import get_settings, require_admin
from .envelope import ConsoleRoute

log = logging.getLogger(__name__)

router = APIRouter(prefix="/dss", tags=["dss"], dependencies=[Depends(require_admin)], route_class=ConsoleRoute)

CHANNEL_ID_RE = re.compile(r"^[0-9]+\$[0-9]+\$[0-9]+\$[0-9]+$")
CHANNEL_TYPES = "1,2,3,4,5,6,7,8,10,11,12,14,15,33"
# Cloudflare Browser Integrity Check rejects Python-urllib's default User-Agent
# with error 1010; send a standard browser UA through CF tunnels.
HTTP_UA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
MAX_STREAM_SECONDS = 600.0
START_VIDEO_TIMEOUT_S = 20.0


def _md5_hex(text: str) -> str:
    return hashlib.md5(text.encode("utf-8")).hexdigest()


def dss_signature(username: str, password: str, random_key: str, realm: str) -> str:
    """Five-round MD5 used by DPSDK (verified against a real DSS Pro login).

    m1 = md5(password)
    m2 = md5(username + m1)
    m3 = md5(m2)
    m4 = md5(f"{username}:{realm}:{m3}")
    signature = md5(f"{m4}:{random_key}")
    """

    m1 = _md5_hex(password)
    m2 = _md5_hex(username + m1)
    m3 = _md5_hex(m2)
    m4 = _md5_hex(f"{username}:{realm}:{m3}")
    return _md5_hex(f"{m4}:{random_key}")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: N802
        return None


def _validated_api_base(raw: str) -> str:
    """Only allow https URLs with a public hostname (tunnel endpoint)."""

    parsed = urllib.parse.urlparse((raw or "").strip())
    if parsed.scheme != "https" or not parsed.hostname:
        raise AppError.internal("DSS API 地址未配置或不是 https")
    host = parsed.hostname.lower()
    if host == "localhost" or host.endswith(".local"):
        raise AppError.internal("DSS API 地址不能指向本地主机")
    import ipaddress

    with contextlib.suppress(ValueError):
        ip = ipaddress.ip_address(host)
        if ip.is_loopback or ip.is_private or ip.is_link_local or ip.is_reserved or ip.is_multicast:
            raise AppError.internal("DSS API 地址不能指向私有或环回地址")
    return raw.strip().rstrip("/")


class DssClient:
    def __init__(self, settings: Any) -> None:
        self.base = _validated_api_base(settings.dss_api_base)
        self.username = str(settings.dss_username or "")
        self.password = str(settings.dss_password or "")
        self._tok: str | None = None
        self._tok_ts = 0.0
        self._lock = asyncio.Lock()

    async def token(self, force: bool = False) -> str:
        if not self.username or not self.password:
            raise AppError.internal("DSS 账号未配置（需在服务端环境变量设置 OBS_DSS_USERNAME / OBS_DSS_PASSWORD）")
        async with self._lock:
            if not force and self._tok and time.monotonic() - self._tok_ts < 900:
                return self._tok
            tok = await asyncio.to_thread(self._login_sync)
            self._tok = tok
            self._tok_ts = time.monotonic()
            return tok

    def _login_sync(self) -> str:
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
                # First-step challenge is an HTTP 401 whose body carries randomKey.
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
        return str(tok)

    def _api_json(self, method: str, path: str, body: dict[str, Any] | None, tok: str) -> dict[str, Any]:
        data = json.dumps(body).encode("utf-8") if body is not None else None
        req = urllib.request.Request(
            self.base + path,
            data=data,
            headers={"Content-Type": "application/json", "User-Agent": HTTP_UA, "X-Subject-Token": tok},
            method=method,
        )
        ctx = ssl._create_unverified_context()
        opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=ctx), _NoRedirect())
        try:
            with opener.open(req, timeout=20) as resp:
                return json.loads(resp.read().decode("utf-8") or "{}")
        except urllib.error.HTTPError as exc:
            raw = exc.read().decode("utf-8", "replace")[:200]
            raise AppError.internal(f"DSS 接口返回 {exc.code}: {raw}") from exc

    async def list_channels(self) -> list[dict[str, Any]]:
        tok = await self.token()

        def _fetch() -> list[dict[str, Any]]:
            d = self._api_json(
                "GET",
                f"/admin/API/tree/deviceOrg?channelTypes={CHANNEL_TYPES}&sort=&orgCode=",
                None,
                tok,
            )
            out: list[dict[str, Any]] = []
            seen: set[str] = set()

            def walk(nodes: list[dict[str, Any]]) -> None:
                for node in nodes or []:
                    org_name = str(node.get("name") or "")
                    for ch in node.get("channel") or []:
                        cid = ch.get("id")
                        if cid and cid not in seen and CHANNEL_ID_RE.match(str(cid)):
                            seen.add(str(cid))
                            out.append({"id": str(cid), "org": org_name})
                    for key in ("children", "departments", "device"):
                        sub = node.get(key)
                        if isinstance(sub, list):
                            walk(sub)

            data = d.get("data") or {}
            walk(data.get("departments") or [])
            return out

        try:
            return await asyncio.to_thread(_fetch)
        except AppError:
            # Token might be stale/expired server-side; retry once with a fresh login.
            await self.token(force=True)
            return await asyncio.to_thread(_fetch)

    async def start_video(self, cid: str) -> str:
        if not CHANNEL_ID_RE.match(cid):
            raise AppError.bad_request("通道 ID 不合法")
        last_err: Exception | None = None
        for attempt in range(2):
            tok = await self.token(force=attempt > 0)
            body = {
                "clientType": "WINPC",
                "clientMac": "28:11:A8:14:21:B6",
                "clientPushId": "",
                "project": "PSDK",
                "method": "MTS.Video.StartVideo",
                "data": {"channelId": cid, "streamType": 1, "trackId": "", "dataType": 1},
            }
            path = "/admin/API/MTS/Video/StartVideo?token=" + urllib.parse.quote(tok)
            try:
                d = await asyncio.to_thread(self._api_json, "POST", path, body, tok)
            except AppError as exc:
                last_err = exc
                continue
            data = d.get("data") or {}
            url = str(data.get("url") or "")
            rtok = data.get("token")
            if d.get("code") == 1000 and url.startswith("rtsp://") and rtok is not None:
                u = urllib.parse.urlparse(url)
                # Route RTSP through the local cloudflared loopback bridge.
                rtsp_host = str(getattr(self, "rtsp_host", "") or "127.0.0.1")
                rtsp_port = int(getattr(self, "rtsp_port", 19100))
                target = f"rtsp://{rtsp_host}:{rtsp_port}{u.path}?token={urllib.parse.quote(str(rtok))}"
                return target
            last_err = AppError.internal(f"StartVideo 失败：{d.get('desc') or d.get('code') or '未知错误'}")
        raise AppError.internal(str(last_err) if last_err else "StartVideo 失败")


_clients: dict[int, DssClient] = {}


def get_client(settings: Any) -> DssClient:
    key = id(settings)
    c = _clients.get(key)
    if c is None:
        c = DssClient(settings)
        bridge_host = "127.0.0.1"
        c.rtsp_host = bridge_host  # type: ignore[attr-defined]
        c.rtsp_port = int(settings.dss_local_bridge_port)  # type: ignore[attr-defined]
        _clients[key] = c
    return c


class BridgeManager:
    """Keeps a loopback `cloudflared access tcp` process alive for RTSP 9100."""

    def __init__(self) -> None:
        self._proc: subprocess.Popen[bytes] | None = None
        self._lock = asyncio.Lock()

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
            self._proc = subprocess.Popen(
                cmd,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                shell=False,
                start_new_session=(os.name != "nt"),
            )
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


async def close_dss(app: Any) -> None:
    await _bridge.close()


@router.get("/status")
async def dss_status(request: Request) -> dict[str, Any]:
    s = get_settings(request)
    return {
        "configured": bool(s.dss_api_base and s.dss_username and s.dss_password and s.dss_rtsp_tunnel_host),
        "fps": s.dss_stream_fps,
        "width": s.dss_stream_width,
    }


@router.get("/cameras")
async def dss_cameras(request: Request) -> dict[str, Any]:
    s = get_settings(request)
    client = get_client(s)
    channels = await client.list_channels()
    return {"cameras": channels}


@router.get("/stream/{cid}")
async def dss_stream(
    cid: str,
    request: Request,
    fps: int = Query(default=0, ge=0, le=10),
    width: int = Query(default=0, ge=0, le=1920),
) -> StreamingResponse:
    s = get_settings(request)
    if not CHANNEL_ID_RE.match(cid):
        raise AppError.bad_request("通道 ID 不合法")
    use_fps = fps or int(s.dss_stream_fps)
    use_width = width or int(s.dss_stream_width)
    if not (1 <= use_fps <= 10) or not (160 <= use_width <= 1920):
        raise AppError.bad_request("码流参数超出允许范围")

    ffmpeg = shutil.which("ffmpeg")
    if not ffmpeg:
        raise AppError.internal("服务端未安装 ffmpeg")

    await _bridge.ensure(s)
    client = get_client(s)
    url = await client.start_video(cid)
    # Final hard whitelist: only loopback RTSP URLs produced above are ever played.
    if not url.startswith(f"rtsp://127.0.0.1:{int(s.dss_local_bridge_port)}/"):
        raise AppError.internal("RTSP 地址校验失败")

    cmd = [
        ffmpeg,
        "-hide_banner",
        "-loglevel",
        "error",
        "-rtsp_transport",
        "tcp",
        "-timeout",
        "15000000",
        "-i",
        url,
        "-vf",
        f"fps={use_fps},scale={use_width}:-2",
        "-f",
        "mjpeg",
        "-q:v",
        "6",
        "-",
    ]
    proc = await asyncio.create_subprocess_exec(
        *cmd,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        limit=4 * 1024 * 1024,
    )

    async def generate():
        started = time.monotonic()
        buf = bytearray()
        assert proc.stdout is not None
        try:
            while time.monotonic() - started < MAX_STREAM_SECONDS:
                if await request.is_disconnected():
                    break
                chunk = await asyncio.wait_for(proc.stdout.read(32768), timeout=25)
                if not chunk:
                    break
                buf.extend(chunk)
                while True:
                    s_idx = buf.find(b"\xff\xd8")
                    e_idx = buf.find(b"\xff\xd9", s_idx + 2) if s_idx >= 0 else -1
                    if s_idx < 0 or e_idx < 0:
                        if len(buf) > 2 * 1024 * 1024:
                            buf.clear()
                        break
                    jpg = bytes(buf[s_idx : e_idx + 2])
                    del buf[: e_idx + 2]
                    yield b"--frame\r\nContent-Type: image/jpeg\r\n\r\n" + jpg + b"\r\n"
        except (asyncio.TimeoutError, asyncio.CancelledError, GeneratorExit, ConnectionError):
            log.debug('dss stream closed for channel %s', cid)
        except Exception as exc:  # noqa: BLE001 - stream end must kill ffmpeg
            log.info("dss stream ended for channel %s: %s", cid, exc)
        finally:
            if proc.returncode is None:
                with contextlib.suppress(ProcessLookupError):
                    proc.kill()
            with contextlib.suppress(Exception):
                await asyncio.wait_for(proc.wait(), timeout=5)
            # Drain stderr to avoid warnings, non-blocking on already-exited child.

    headers = {
        "Content-Type": "multipart/x-mixed-replace; boundary=frame",
        "Cache-Control": "no-store, no-cache, must-revalidate",
        "Pragma": "no-cache",
        "X-Accel-Buffering": "no",
    }
    return StreamingResponse(generate(), headers=headers)
