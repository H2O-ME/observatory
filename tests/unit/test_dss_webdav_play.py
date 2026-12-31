"""WebDAV direct-link resolution and /play redirect/fallback tests."""

from __future__ import annotations

import asyncio
from pathlib import Path
from types import SimpleNamespace

import httpx
import pytest
from fastapi.responses import RedirectResponse, StreamingResponse

from observatory.console import dss as dss_mod
from observatory.console import dss_webdav as wd
from observatory.core.errors import AppError


class _FakeResp:
    def __init__(self, status: int, url: str, headers: dict[str, str] | None = None) -> None:
        self.status_code = status
        self.url = url
        self.headers = headers or {}
        self.closed = False

    async def aclose(self) -> None:
        self.closed = True


class _FakeHttpxClient:
    def __init__(self, script: list[dict], *, raise_on_send: Exception | None = None) -> None:
        self.script = list(script)
        self.requests: list[dict] = []
        self.responses: list[_FakeResp] = []
        self.raise_on_send = raise_on_send

    async def __aenter__(self) -> "_FakeHttpxClient":
        return self

    async def __aexit__(self, *_a: object) -> bool:
        return False

    def build_request(self, method: str, url: str, headers: dict | None = None, timeout: object = None):
        return SimpleNamespace(method=method, url=url, headers=dict(headers or {}), timeout=timeout)

    async def send(self, req: SimpleNamespace, stream: bool = True) -> _FakeResp:
        self.requests.append({"method": req.method, "url": req.url, "headers": dict(req.headers)})
        if self.raise_on_send is not None:
            raise self.raise_on_send
        item = self.script.pop(0) if self.script else {}
        resp = _FakeResp(int(item.get("status", 200)), req.url, dict(item.get("headers") or {}))
        self.responses.append(resp)
        return resp


def _storage(tmp_path: Path, monkeypatch) -> wd.WebDavStorage:
    monkeypatch.setattr(wd.socket, "getaddrinfo", lambda *_a, **_k: [(2, 1, 6, "", ("93.184.216.34", 443))])
    root = tmp_path / "rec"
    root.mkdir()
    store = wd.WebDavStorage(root)
    store.update_config(
        {
            "enabled": True,
            "url": "https://93.184.216.34/dav",
            "username": "u",
            "password": "p",
            "remote_dir": "dss-recordings",
        }
    )
    return store


def _install_client(monkeypatch, client: _FakeHttpxClient) -> None:
    def factory(*_a, **_k):
        return client

    monkeypatch.setattr(wd.httpx, "AsyncClient", factory)


def test_resolve_remote_final_url_follows_redirects_and_drops_auth(tmp_path: Path, monkeypatch) -> None:
    store = _storage(tmp_path, monkeypatch)
    final_host_url = "https://my.microsoftpersonalcontent.com/personal/u/Documents/dss-recordings/rec.mp4"
    client = _FakeHttpxClient(
        [
            {"status": 302, "headers": {"location": "https://cloudreve.example.net/api/redirect/1"}},
            {"status": 302, "headers": {"location": final_host_url}},
            {"status": 200},
        ]
    )
    _install_client(monkeypatch, client)
    name = "2026-12-29_10-00-00_1-301.mp4"
    url = asyncio.run(store.resolve_remote_final_url(name))
    assert url == final_host_url
    assert [r["method"] for r in client.requests] == ["HEAD", "HEAD", "HEAD"]
    assert "Authorization" in client.requests[0]["headers"]
    assert "Authorization" not in client.requests[1]["headers"]
    assert "Authorization" not in client.requests[2]["headers"]
    assert client.requests[0]["url"].startswith("https://93.184.216.34/dav/dss-recordings/")
    assert all(r.closed for r in client.responses)


def test_resolve_remote_final_url_head_405_falls_back_to_get(tmp_path: Path, monkeypatch) -> None:
    store = _storage(tmp_path, monkeypatch)
    client = _FakeHttpxClient([{"status": 405}, {"status": 200}])
    _install_client(monkeypatch, client)
    url = asyncio.run(store.resolve_remote_final_url("rec.mp4"))
    assert url is not None and url.startswith("https://93.184.216.34/dav/dss-recordings/rec.mp4")
    assert [r["method"] for r in client.requests] == ["HEAD", "GET"]
    assert all(r.closed for r in client.responses)


def test_resolve_remote_final_url_returns_none_on_error_unsafe_or_too_many_hops(tmp_path: Path, monkeypatch) -> None:
    store = _storage(tmp_path, monkeypatch)

    _install_client(monkeypatch, _FakeHttpxClient([{"status": 404}]))
    assert asyncio.run(store.resolve_remote_final_url("rec.mp4")) is None

    _install_client(monkeypatch, _FakeHttpxClient([{"status": 302, "headers": {"location": "http://127.0.0.1/secret"}}]))
    assert asyncio.run(store.resolve_remote_final_url("rec.mp4")) is None

    too_many = [
        {"status": 302, "headers": {"location": f"https://hop{i}.example.net/file"}}
        for i in range(6)
    ]
    client = _FakeHttpxClient(too_many)
    _install_client(monkeypatch, client)
    assert asyncio.run(store.resolve_remote_final_url("rec.mp4")) is None
    assert len(client.requests) == 5  # initial + at most 4 redirect follows

    _install_client(monkeypatch, _FakeHttpxClient([], raise_on_send=httpx.ReadTimeout("timeout")))
    assert asyncio.run(store.resolve_remote_final_url("rec.mp4")) is None


class _FakePlayWebdav:
    def __init__(self) -> None:
        self.resolve_result: str | None = None
        self.resolve_error: Exception | None = None
        self.open_error: Exception | None = None
        self.resolve_calls: list[str] = []
        self.open_calls: list[dict] = []
        self.sentinel = object()

    def has_remote(self, name: str) -> bool:
        return True

    async def resolve_remote_final_url(self, name: str) -> str | None:
        self.resolve_calls.append(name)
        if self.resolve_error is not None:
            raise self.resolve_error
        return self.resolve_result

    async def open_remote_stream(self, name: str, range_header: str | None, download: bool, *, head_only: bool = False):
        self.open_calls.append({"name": name, "range": range_header, "download": download, "head_only": head_only})
        if self.open_error is not None:
            raise self.open_error
        return self.sentinel


def _fake_rec_mgr(webdav: object, local: Path | None = None) -> SimpleNamespace:
    return SimpleNamespace(resolve_file=lambda _name: local, webdav=webdav)


def test_play_remote_redirects_to_final_direct_url(monkeypatch) -> None:
    webdav = _FakePlayWebdav()
    webdav.resolve_result = "https://my.microsoftpersonalcontent.com/final.mp4"
    monkeypatch.setattr(dss_mod, "_ensure_recorder", lambda _req: _fake_rec_mgr(webdav))
    req = SimpleNamespace(headers={}, method="GET")
    resp = asyncio.run(dss_mod.dss_record_play("rec.mp4", req, proxy=0))
    assert isinstance(resp, RedirectResponse)
    assert resp.status_code == 302
    assert resp.headers["location"] == "https://my.microsoftpersonalcontent.com/final.mp4"
    assert "no-store" in resp.headers.get("cache-control", "")
    assert webdav.resolve_calls == ["rec.mp4"]
    assert webdav.open_calls == []


def test_play_remote_proxy_and_fallback_paths(monkeypatch) -> None:
    webdav = _FakePlayWebdav()
    webdav.resolve_result = "https://final.example.net/rec.mp4"
    monkeypatch.setattr(dss_mod, "_ensure_recorder", lambda _req: _fake_rec_mgr(webdav))

    # proxy=1 skips redirect resolution and streams through the server.
    req = SimpleNamespace(headers={"range": "bytes=0-99"}, method="GET")
    resp = asyncio.run(dss_mod.dss_record_play("rec.mp4", req, proxy=1))
    assert resp is webdav.sentinel
    assert webdav.resolve_calls == []
    assert webdav.open_calls[-1] == {"name": "rec.mp4", "range": "bytes=0-99", "download": False, "head_only": False}

    # resolve failure (None) falls back to server proxy.
    webdav.resolve_result = None
    resp2 = asyncio.run(dss_mod.dss_record_play("rec.mp4", req, proxy=0))
    assert resp2 is webdav.sentinel
    assert webdav.resolve_calls == ["rec.mp4"]

    # resolve raises also falls back.
    webdav.resolve_error = RuntimeError("boom")
    resp3 = asyncio.run(dss_mod.dss_record_play("rec.mp4", req, proxy=0))
    assert resp3 is webdav.sentinel

    # HEAD never redirects (needs headers), goes through proxy with head_only=True.
    head_req = SimpleNamespace(headers={}, method="HEAD")
    resp4 = asyncio.run(dss_mod.dss_record_play("rec.mp4", head_req, proxy=0))
    assert resp4 is webdav.sentinel
    assert webdav.open_calls[-1]["head_only"] is True


def test_play_upstream_error_maps_to_404_or_502(monkeypatch) -> None:
    webdav = _FakePlayWebdav()
    monkeypatch.setattr(dss_mod, "_ensure_recorder", lambda _req: _fake_rec_mgr(webdav))
    req = SimpleNamespace(headers={}, method="GET")

    webdav.open_error = wd.WebDavUpstreamError("not found", status_code=404)
    with pytest.raises(AppError) as exc:
        asyncio.run(dss_mod.dss_record_play("rec.mp4", req, proxy=1))
    assert exc.value.http_status == 404

    webdav.open_error = wd.WebDavUpstreamError("upstream 503", status_code=503)
    with pytest.raises(AppError) as exc2:
        asyncio.run(dss_mod.dss_record_play("rec.mp4", req, proxy=1))
    assert exc2.value.http_status == 502


def test_play_local_file_unchanged(tmp_path: Path, monkeypatch) -> None:
    path = tmp_path / "1700000000000_1000043-1-0-0.mp4"
    path.write_bytes(b"0123456789" * 20)
    webdav = _FakePlayWebdav()
    monkeypatch.setattr(dss_mod, "_ensure_recorder", lambda _req: _fake_rec_mgr(webdav, local=path))
    req = SimpleNamespace(headers={"range": "bytes=10-19"}, method="GET")
    resp = asyncio.run(dss_mod.dss_record_play(path.name, req, proxy=0))
    assert isinstance(resp, StreamingResponse)
    assert resp.status_code == 206
    assert resp.headers.get("content-range") == "bytes 10-19/200"
