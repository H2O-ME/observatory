"""Temporary seekable ffmpeg input for one already authorized WebDAV recording."""

from __future__ import annotations

import asyncio
import contextlib
import re
import secrets
from collections.abc import AsyncIterator
from typing import Any


@contextlib.asynccontextmanager
async def remote_recording_input(webdav: Any, name: str) -> AsyncIterator[str]:
    """Keep WebDAV credentials and redirects inside the existing playback client.

    ffmpeg needs a seekable input to read MP4 metadata and jump to a later window.
    A pipe would download every byte before that window on every seek.
    """
    route = b"/" + secrets.token_urlsafe(24).encode("ascii") + b".mp4"
    clients: set[asyncio.Task[None]] = set()
    remaining = 64 * 1024 * 1024  # Total read budget for a single 16s window, including seeks.

    async def serve(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        nonlocal remaining
        sent = False
        try:
            async with asyncio.timeout(5):
                request = await reader.readuntil(b"\r\n\r\n")
            lines = request.split(b"\r\n")
            if lines[0].split()[:2] != [b"GET", route] or remaining <= 0:
                writer.write(b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
                return
            ranges = [line.split(b":", 1)[1].strip() for line in lines if line.lower().startswith(b"range:")]
            if len(ranges) > 1 or (ranges and not re.fullmatch(rb"bytes=\d{1,18}-\d{0,18}", ranges[0])):
                writer.write(b"HTTP/1.1 416 Range Not Satisfiable\r\nContent-Length: 0\r\n\r\n")
                return
            requested = ranges[0].decode("ascii") if ranges else None
            offset = int(requested[6:].split("-")[0]) if requested else 0
            response = await webdav.open_remote_stream(name, requested, False)
            async with contextlib.aclosing(response.body_iterator) as body:
                # Start the generator so its finally runs even on a rejected upstream range.
                first = await anext(body, b"")
                status = response.status_code
                content_range = response.headers.get("content-range", "")
                if status == 206:
                    if not re.fullmatch(rf"bytes {offset}-\d+/\d+", content_range):
                        raise ValueError("invalid remote range")
                elif status != 200 or offset:
                    raise ValueError("remote server did not honor seek")
                headers = [f"HTTP/1.1 {status} OK", "Content-Type: video/mp4", "Accept-Ranges: bytes", "Connection: close"]
                if status == 206:
                    headers.append(f"Content-Range: {content_range}")
                length = response.headers.get("content-length")
                if length is not None:
                    headers.append(f"Content-Length: {int(length)}")
                writer.write(("\r\n".join(headers) + "\r\n\r\n").encode("ascii"))
                sent = True
                chunk = first
                while chunk and remaining > 0:
                    data = chunk[:remaining]
                    remaining -= len(data)
                    writer.write(data)
                    await writer.drain()
                    chunk = await anext(body, b"")
        except Exception:  # ffmpeg receives a failed/short read; never forward remote errors or credentials.
            if not sent and not writer.is_closing():
                with contextlib.suppress(OSError):
                    writer.write(b"HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
        finally:
            writer.close()
            with contextlib.suppress(OSError, TimeoutError):
                await asyncio.wait_for(writer.wait_closed(), 1.0)

    def connected(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        if len(clients) >= 4:
            writer.close()
            return
        task = asyncio.create_task(serve(reader, writer))
        clients.add(task)
        task.add_done_callback(clients.discard)

    server = await asyncio.start_server(connected, "127.0.0.1", 0, limit=8192)
    try:
        port = server.sockets[0].getsockname()[1]
        yield f"http://127.0.0.1:{port}{route.decode('ascii')}"
    finally:
        server.close()
        pending = list(clients)
        for task in pending:
            task.cancel()
        await asyncio.gather(*pending, return_exceptions=True)
        await server.wait_closed()
