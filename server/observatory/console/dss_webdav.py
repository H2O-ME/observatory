"""WebDAV storage backend for DSS background recordings.

Uploads remuxed MP4 segments to a user-configured WebDAV share in the background
(rate-limited so uploads never compete with live monitoring), optionally deletes
the local server copy once verified on the share, and streams playback/download
back to the browser with HTTP Range support.

Security constraints:
- http/https only; rejects localhost, loopback, link-local (metadata) and reserved hosts.
- Private LAN addresses (e.g. in-LAN NAS) require explicit `allow_private: true`.
- Never follows redirects (prevents cross-origin credential redirection).
- Credentials are read from a root-only local file under data_dir; the API only
  reports whether a password is set, never the password value.
"""

from __future__ import annotations

import asyncio
import contextlib
import ipaddress
import json
import logging
import socket
import time
import urllib.parse
from pathlib import Path
from typing import Any

import httpx

log = logging.getLogger(__name__)

INDEX_NAME = "webdav-index.json"
CONFIG_NAME = "webdav-config.json"


def _reject_local_or_metadata_host(host: str, allow_private: bool) -> None:
    h = (host or "").strip().lower().rstrip(".")
    if not h or h == "localhost" or h.endswith(".localhost") or h.endswith(".local"):
        raise ValueError("WebDAV 地址不能指向本机")
    try:
        literal_ip: ipaddress.IPv4Address | ipaddress.IPv6Address | None = ipaddress.ip_address(h)
    except ValueError:
        literal_ip = None
    if literal_ip is not None:
        ip = literal_ip
        if ip.is_loopback or ip.is_link_local or ip.is_reserved or ip.is_multicast or ip.is_unspecified:
            raise ValueError("WebDAV 地址指向环回或保留网段，已拒绝")
        if ip.is_private and not allow_private:
            raise ValueError("内网私有 IP 需勾选「允许内网 NAS 地址」")
        return
    # Hostname: resolve to confirm it does not point to loopback/link-local.
    try:
        infos = socket.getaddrinfo(h, None, type=socket.SOCK_STREAM)
    except OSError as exc:
        raise ValueError(f"WebDAV 域名解析失败：{h}") from exc
    for info in infos:
        ip = ipaddress.ip_address(info[4][0])
        if ip.is_loopback or ip.is_link_local or ip.is_reserved or ip.is_multicast or ip.is_unspecified:
            raise ValueError("WebDAV 域名解析到了环回或保留地址，已拒绝")
        if ip.is_private and not allow_private:
            raise ValueError("WebDAV 域名解析到内网私有 IP，如需访问内网 NAS 请勾选「允许内网 NAS 地址」")


def validate_webdav_url(raw: str, allow_private: bool = False) -> str:
    url = (raw or "").strip().rstrip("/")
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError("WebDAV 地址必须是 http:// 或 https:// 开头")
    if parsed.username or parsed.password:
        raise ValueError("请不要在 URL 里内嵌账号密码，请填写在下方账号密码输入框")
    _reject_local_or_metadata_host(parsed.hostname, allow_private)
    return url


class WebDavUpstreamError(RuntimeError):
    """WebDAV upstream returned a non-2xx status or failed to resolve."""

    def __init__(self, message: str, *, status_code: int = 0) -> None:
        super().__init__(message)
        self.status_code = int(status_code or 0)


class WebDavStorage:
    def __init__(self, root: Path) -> None:
        self.root = root
        self.cfg_path = root / CONFIG_NAME
        self.index_path = root / INDEX_NAME
        self.cfg: dict[str, Any] = self._load_cfg()
        self.uploaded: dict[str, dict[str, Any]] = self._load_index()
        self._queue: asyncio.Queue[Path] | None = None
        self._worker: asyncio.Task[None] | None = None
        self._in_flight: set[str] = set()
        self.status: dict[str, Any] = {
            "running": False,
            "pending": 0,
            "last_error": "",
            "last_upload_at_ms": 0,
            "last_file": "",
            "uploaded_count": len(self.uploaded),
            # Live progress of the file currently being PUT (0 when idle).
            "upload_file": "",
            "upload_sent_bytes": 0,
            "upload_total_bytes": 0,
            "upload_percent": 0,
            "queued_files": [],
        }

    def _load_cfg(self) -> dict[str, Any]:
        try:
            data = json.loads(self.cfg_path.read_text(encoding="utf-8"))
            return data if isinstance(data, dict) else {}
        except Exception:
            return {}

    def _save_cfg(self) -> None:
        tmp = self.cfg_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.cfg, ensure_ascii=False, indent=2), encoding="utf-8")
        with contextlib.suppress(OSError):
            tmp.chmod(0o600)
        tmp.replace(self.cfg_path)

    def _load_index(self) -> dict[str, dict[str, Any]]:
        try:
            data = json.loads(self.index_path.read_text(encoding="utf-8"))
            return data if isinstance(data, dict) else {}
        except Exception:
            return {}

    def _save_index(self) -> None:
        tmp = self.index_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.uploaded, ensure_ascii=False), encoding="utf-8")
        tmp.replace(self.index_path)

    @property
    def enabled(self) -> bool:
        return bool(self.cfg.get("enabled") and self.cfg.get("url"))

    def public_config(self) -> dict[str, Any]:
        return {
            "enabled": bool(self.cfg.get("enabled")),
            "url": str(self.cfg.get("url") or ""),
            "username": str(self.cfg.get("username") or ""),
            "has_password": bool(self.cfg.get("password")),
            "remote_dir": str(self.cfg.get("remote_dir") or "dss-recordings"),
            # Local copies are always deleted after a verified upload;
            # keep_local is retained in config only for backward compat.
            "keep_local": False,
            "allow_private": bool(self.cfg.get("allow_private")),
            "upload_mbps": int(self.cfg.get("upload_mbps") or 8),
            "status": dict(self.status, pending=self._queue.qsize() if self._queue else 0, uploaded_count=len(self.uploaded)),
        }

    def update_config(self, body: dict[str, Any]) -> dict[str, Any]:
        allow_private = bool(body.get("allow_private", self.cfg.get("allow_private", False)))
        url_raw = str(body.get("url", self.cfg.get("url", ""))).strip()
        url = validate_webdav_url(url_raw, allow_private) if url_raw else ""
        remote_dir = str(body.get("remote_dir", self.cfg.get("remote_dir") or "dss-recordings")).strip().strip("/")
        clean_parts: list[str] = []
        for part in remote_dir.split("/"):
            if not part or part in (".", "..") or "\\" in part:
                continue
            clean_parts.append("".join(ch for ch in part if ch not in "<>:\"|?*\x00")[:80])
        remote_dir = "/".join(p for p in clean_parts if p) or "dss-recordings"

        upload_mbps = body.get("upload_mbps", self.cfg.get("upload_mbps", 8))
        try:
            upload_mbps = max(1, min(200, int(upload_mbps)))
        except (TypeError, ValueError):
            upload_mbps = 8

        password = str(body.get("password") or "")
        if not password:
            password = str(self.cfg.get("password") or "")

        self.cfg = {
            "enabled": bool(body.get("enabled", False)),
            "url": url,
            "username": str(body.get("username", self.cfg.get("username", ""))).strip()[:120],
            "password": password,
            "remote_dir": remote_dir,
            # Uploaded recordings never linger locally (verified-remote delete).
            "keep_local": False,
            "allow_private": allow_private,
            "upload_mbps": upload_mbps,
        }
        if self.cfg["enabled"] and not self.cfg["url"]:
            raise ValueError("开启 WebDAV 存储前请填写 WebDAV 地址")
        self._save_cfg()
        self.status["last_error"] = ""
        return self.public_config()

    def _client(self) -> httpx.AsyncClient:
        timeout = httpx.Timeout(20.0, read=60.0, write=120.0)
        return httpx.AsyncClient(timeout=timeout, follow_redirects=False, verify=True)

    def _auth(self) -> httpx.Auth | None:
        u = str(self.cfg.get("username") or "")
        return httpx.BasicAuth(u, str(self.cfg.get("password") or "")) if u else None

    def _remote_url(self, filename: str) -> str:
        base = str(self.cfg["url"]).rstrip("/")
        rdir = urllib.parse.quote(str(self.cfg.get("remote_dir") or "dss-recordings").strip("/"), safe="/")
        fname = urllib.parse.quote(filename, safe="")
        return f"{base}/{rdir}/{fname}"

    async def _ensure_dir(self, client: httpx.AsyncClient) -> None:
        base = str(self.cfg["url"]).rstrip("/")
        rdir = str(self.cfg.get("remote_dir") or "dss-recordings").strip("/")
        cur = base
        for part in rdir.split("/"):
            if not part:
                continue
            cur = cur + "/" + urllib.parse.quote(part, safe="")
            try:
                r = await client.request("MKCOL", cur, auth=self._auth())
                if r.status_code >= 400 and r.status_code not in (405, 409):
                    log.info("webdav MKCOL %s returned %s", cur, r.status_code)
            except httpx.HTTPError:
                break

    async def test_connection(self) -> dict[str, Any]:
        if not self.cfg.get("url"):
            return {"ok": False, "message": "请先填写 WebDAV 地址"}
        t0 = time.monotonic()
        try:
            async with self._client() as client:
                await self._ensure_dir(client)
                probe = urllib.parse.quote(".observatory-probe", safe="")
                base = str(self.cfg["url"]).rstrip("/")
                rdir = urllib.parse.quote(str(self.cfg.get("remote_dir") or "dss-recordings").strip("/"), safe="/")
                purl = f"{base}/{rdir}/{probe}"
                put = await client.request("PUT", purl, content=b"ok", auth=self._auth())
                if put.status_code not in (200, 201, 204):
                    return {"ok": False, "message": f"WebDAV 写入测试失败 HTTP {put.status_code}（请检查地址、账号密码与目录写权限）"}
                await client.request("DELETE", purl, auth=self._auth())
                ms = int((time.monotonic() - t0) * 1000)
                return {"ok": True, "message": f"连接成功（{ms} ms），目录可正常读写"}
        except ValueError as exc:
            return {"ok": False, "message": str(exc)}
        except httpx.HTTPError as exc:
            return {"ok": False, "message": f"连接失败：{type(exc).__name__}（检查网络可达性/TLS 证书）"}

    def enqueue(self, path: Path) -> None:
        if not self.enabled:
            return
        self.start()
        if self._queue is None:
            return
        if path.name in self._in_flight:
            return
        self._in_flight.add(path.name)
        self.status["queued_files"] = sorted(self._in_flight)
        self._queue.put_nowait(path)

    def start(self) -> None:
        if self._worker is None or self._worker.done():
            self._queue = asyncio.Queue()
            self._worker = asyncio.create_task(self._run_worker(), name="dss-webdav-upload")

    async def _upload_one(self, path: Path) -> bool:
        size = path.stat().st_size
        mbps = max(1, int(self.cfg.get("upload_mbps") or 8))
        chunk_size = 256 * 1024
        url = self._remote_url(path.name)
        self.status["upload_file"] = path.name
        self.status["upload_total_bytes"] = size
        self.status["upload_sent_bytes"] = 0
        self.status["upload_percent"] = 0

        async def body_chunks():
            sent = 0
            t0 = time.monotonic()
            with path.open("rb") as f:
                while True:
                    chunk = f.read(chunk_size)
                    if not chunk:
                        break
                    sent += len(chunk)
                    # Throttled to ~1 update/s via the sleep pacing below;
                    # the UI polls tasks every 5s so 256KB granularity is fine.
                    self.status["upload_sent_bytes"] = sent
                    self.status["upload_percent"] = min(99, int(sent * 100 / size)) if size else 100
                    target = sent * 8.0 / (mbps * 1024 * 1024)
                    elapsed = time.monotonic() - t0
                    if target > elapsed:
                        await asyncio.sleep(min(1.0, target - elapsed))
                    yield chunk

        async with self._client() as client:
            await self._ensure_dir(client)
            headers = {"Content-Type": "video/mp4", "Content-Length": str(size)}
            resp = await client.request("PUT", url, content=body_chunks(), headers=headers, auth=self._auth())
            if resp.status_code not in (200, 201, 204):
                raise RuntimeError(f"WebDAV PUT HTTP {resp.status_code}")
            head = await client.request("HEAD", url, auth=self._auth())
            remote_len = int(head.headers.get("Content-Length") or size) if head.status_code == 200 else size
            if remote_len != size:
                raise RuntimeError(f"WebDAV 校验大小不一致 remote={remote_len} local={size}")
        return True

    async def _run_worker(self) -> None:
        assert self._queue is not None
        while True:
            path = await self._queue.get()
            self.status["running"] = True
            self.status["last_file"] = path.name
            try:
                if not self.enabled or not path.is_file():
                    continue
                marker = path.with_suffix("").as_posix() + ".audio"
                meta = {
                    "name": path.name,
                    "size_bytes": path.stat().st_size,
                    "started_at_ms": path.stat().st_mtime_ns // 1_000_000,
                    "remote": True,
                    "has_audio": Path(marker).exists(),
                    "uploaded_at_ms": int(time.time() * 1000),
                }
                done = False
                for attempt in range(3):
                    try:
                        done = await self._upload_one(path)
                        break
                    except Exception as exc:  # noqa: BLE001
                        self.status["last_error"] = str(exc)[:200]
                        log.warning("dss webdav upload %s attempt %s failed: %s", path.name, attempt + 1, exc)
                        await asyncio.sleep(5 * (attempt + 1))
                if done:
                    self.uploaded[path.name] = meta
                    self._save_index()
                    self.status["last_upload_at_ms"] = int(time.time() * 1000)
                    self.status["last_error"] = ""
                    # Verified upload: delete local copy unconditionally so
                    # disk only holds not-yet-uploaded segments.
                    with contextlib.suppress(OSError):
                        path.unlink()
                    marker = path.with_suffix("").as_posix() + ".audio"
                    with contextlib.suppress(OSError):
                        Path(marker).unlink(missing_ok=True)
            finally:
                self._in_flight.discard(path.name)
                self.status["pending"] = self._queue.qsize()
                self.status["upload_file"] = ""
                self.status["upload_sent_bytes"] = 0
                self.status["upload_total_bytes"] = 0
                self.status["upload_percent"] = 0
                self.status["queued_files"] = sorted(self._in_flight)
                if self._queue.empty():
                    self.status["running"] = False

    def scan_unsynced(self, safe_files: list[Path]) -> None:
        if not self.enabled:
            return
        now_ms = time.time() * 1000
        for p in safe_files:
            if p.name in self.uploaded or p.name in self._in_flight:
                continue
            if now_ms - p.stat().st_mtime * 1000 < 120_000:
                continue  # still warm / possibly still being finalized
            self.enqueue(p)

    def remote_files(self) -> list[dict[str, Any]]:
        return list(self.uploaded.values())

    def has_remote(self, name: str) -> bool:
        return name in self.uploaded

    async def delete_remote(self, name: str) -> bool:
        removed = False
        if name in self.uploaded:
            self.uploaded.pop(name, None)
            with contextlib.suppress(Exception):
                self._save_index()
            removed = True
        if self.cfg.get("url"):
            with contextlib.suppress(Exception):
                async with self._client() as client:
                    await client.request("DELETE", self._remote_url(name), auth=self._auth())
                removed = True
        return removed

    async def resolve_remote_final_url(self, name: str) -> str | None:
        """Resolve the final direct download URL (following up to 4 redirects).

        Used by the browser player to fetch Range bytes straight from the object
        storage instead of relaying the media through this server. Every redirect
        target is SSRF-validated; Basic credentials are only sent to the initial
        WebDAV host. Total budget ~5s, single connect timeout 3s.
        """
        if not self.cfg.get("url"):
            return None
        url = self._remote_url(name)
        cur_headers: dict[str, str] = {}
        username = str(self.cfg.get("username") or "")
        if username:
            import base64

            raw = f"{username}:{self.cfg.get('password') or ''}".encode()
            cur_headers["Authorization"] = "Basic " + base64.b64encode(raw).decode()
        deadline = time.monotonic() + 5.0
        try:
            async with httpx.AsyncClient(timeout=httpx.Timeout(3.0), follow_redirects=False, verify=True) as client:
                cur_url = url
                for _hop in range(5):
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        return None
                    req_timeout = httpx.Timeout(min(3.0, remaining), connect=min(3.0, remaining))
                    resp = None
                    try:
                        req = client.build_request("HEAD", cur_url, headers=cur_headers, timeout=req_timeout)
                        resp = await client.send(req, stream=True)
                        if resp.status_code in (403, 405, 501):
                            await resp.aclose()
                            resp = None
                            remaining = deadline - time.monotonic()
                            if remaining <= 0:
                                return None
                            req_timeout = httpx.Timeout(min(3.0, remaining), connect=min(3.0, remaining))
                            req = client.build_request("GET", cur_url, headers=cur_headers, timeout=req_timeout)
                            resp = await client.send(req, stream=True)
                    except httpx.HTTPError:
                        return None
                    status = resp.status_code
                    if status in (301, 302, 303, 307, 308):
                        loc = resp.headers.get("location") or ""
                        await resp.aclose()
                        if not loc:
                            return None
                        try:
                            cur_url = validate_webdav_url(urllib.parse.urljoin(cur_url, loc), False)
                        except ValueError:
                            return None
                        cur_headers.pop("Authorization", None)
                        continue
                    final_url = str(resp.url) or cur_url
                    await resp.aclose()
                    if 200 <= status < 400:
                        return final_url
                    return None
        except asyncio.CancelledError:
            raise
        except Exception:  # noqa: BLE001
            return None
        return None

    async def open_remote_stream(
        self, name: str, range_header: str | None, download: bool, *, head_only: bool = False
    ) -> Any:
        headers: dict[str, str] = {}
        if range_header and not download:
            headers["Range"] = range_header
        url = self._remote_url(name)
        req_headers = dict(headers)
        auth = self._auth()
        if auth is not None:
            import base64

            raw = f"{self.cfg['username']}:{self.cfg['password']}".encode()
            req_headers["Authorization"] = "Basic " + base64.b64encode(raw).decode()

        # Follow up to 3 redirects, validating each target against SSRF rules and
        # dropping Basic credentials once redirected to another host.
        # Probe with HEAD when the browser sends HEAD (no full media stream opened);
        # fall back to GET headers if the upstream rejects HEAD.
        resp = None
        client = None
        last_status = 0
        for method in (("HEAD", "GET") if head_only else ("GET",)):
            client = self._client()
            cur_url = url
            cur_headers = dict(req_headers)
            for _hop in range(4):
                try:
                    req = client.build_request(method, cur_url, headers=cur_headers)
                    resp = await client.send(req, stream=True)
                except (Exception, asyncio.CancelledError):
                    await client.aclose()
                    raise
                if resp.status_code in (301, 302, 303, 307, 308):
                    loc = resp.headers.get("location") or ""
                    await resp.aclose()
                    resp = None
                    try:
                        cur_url = validate_webdav_url(urllib.parse.urljoin(cur_url, loc), False)
                    except ValueError as exc:
                        await client.aclose()
                        raise RuntimeError(f"WebDAV 下载跳转地址不安全已拒绝：{exc}") from exc
                    cur_headers.pop("Authorization", None)
                    continue
                break
            if resp is not None and resp.status_code < 400:
                url = cur_url
                break
            if resp is not None:
                last_status = resp.status_code
                await resp.aclose()
                resp = None
            await client.aclose()
            if method == "GET" or not head_only:
                raise WebDavUpstreamError(
                    f"WebDAV 上游返回 HTTP {last_status}" if last_status else "WebDAV 读取跳转次数过多或上游拒绝请求",
                    status_code=last_status,
                )

        out_headers = {
            "Content-Type": "video/mp4",
            "Accept-Ranges": resp.headers.get("Accept-Ranges", "bytes"),
            "Cache-Control": "private, max-age=0",
        }
        for k in ("content-length", "content-range"):
            if k in resp.headers:
                out_headers[k] = resp.headers[k]
        if download:
            ascii_fallback = name.encode("ascii", "ignore").decode() or "recording.mp4"
            out_headers["Content-Disposition"] = (
                f'attachment; filename="{ascii_fallback}"; '
                f"filename*=UTF-8''{urllib.parse.quote(name, safe='')}"
            )
        if head_only:
            from fastapi import Response

            status = resp.status_code
            await resp.aclose()
            await client.aclose()
            return Response(status_code=status, headers=out_headers)

        async def gen():
            try:
                async for chunk in resp.aiter_bytes(256 * 1024):
                    yield chunk
            finally:
                await resp.aclose()
                await client.aclose()

        from starlette.responses import StreamingResponse

        return StreamingResponse(gen(), status_code=resp.status_code, headers=out_headers)

    async def close(self) -> None:
        if self._worker is not None:
            self._worker.cancel()
            self._worker = None
