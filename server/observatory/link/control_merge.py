"""服务端控制流队列的增量容器合并（0.3.45）。

服务端不能直接 import ``observatory_agent``（镜像只打包 server/），这里放一份
轻量自包含的 OBSF 容器补丁合并：作用只有一个——**在服务端队列里绝不抽掉
增量链的中间一环**，而是在队列满时把新补丁合并进队里最后一帧（保持原
``base`` 不变），或在新帧是 FULL（自含整帧基底）时重置为最新基底。
"""

from __future__ import annotations

import json
import struct

_MAGIC = b"OBSF"
_FORMAT_VERSION = 1
_FLAG_FULL = 0x01
_PREFIX = struct.Struct(">4sBBI")


def is_obsf(payload: bytes) -> bool:
    return len(payload) >= _PREFIX.size and payload[:4] == _MAGIC


def _parse(payload: bytes) -> tuple[dict, int, bytes] | None:
    if not is_obsf(payload) or payload[4] != _FORMAT_VERSION:
        return None
    header_len = struct.unpack_from(">I", payload, 6)[0]
    if header_len <= 0 or header_len > 64 * 1024 or len(payload) < _PREFIX.size + header_len:
        return None
    body_start = _PREFIX.size + header_len
    try:
        header = json.loads(payload[_PREFIX.size : body_start].decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return None
    if not isinstance(header, dict) or header.get("v") != _FORMAT_VERSION:
        return None
    body = payload[body_start:]
    fl = int(header.get("fl") or 0)
    if fl < 0 or fl > len(body):
        return None
    return header, fl, body


def _pack(*, seq: int, base: int, width: int, height: int, ts_ms: int, full: bytes, tiles: list[list]) -> bytes | None:
    header = {
        "v": _FORMAT_VERSION,
        "seq": int(seq),
        "base": 0 if full else int(base),
        "w": int(width),
        "h": int(height),
        "ts_ms": int(ts_ms),
        "fl": len(full),
        "tiles": [entry[:6] for entry in tiles],
    }
    raw = json.dumps(header, separators=(",", ":")).encode("utf-8")
    if len(raw) > 64 * 1024:
        return None
    flags = _FLAG_FULL if full else 0
    return _PREFIX.pack(_MAGIC, _FORMAT_VERSION, flags, len(raw)) + raw + full + b"".join(t[6] for t in tiles)


def merge_queue_frame(pending: bytes, incoming: bytes) -> bytes | None:
    """合并队列里尚未发出的 ``pending`` 与刚到的 ``incoming``。

    - ``incoming`` 是 FULL（自含整帧）：直接用它替换 pending（调用方把队列清到只剩它）；
    - 两者都是容器且 ``incoming.base == pending.seq``：合并补丁、保留 pending 的
      ``base``（链条不破，浏览器照常从自己的 lastSeq 接上）；
    - 其它情况返回 ``None``（无法安全合并，调用方按最新帧替换并靠 keyframe 自愈）。
    """

    parsed_new = _parse(incoming)
    if parsed_new is None:
        return None
    new_header, new_fl, new_body = parsed_new
    new_is_full = bool(incoming[5] & _FLAG_FULL)
    if new_is_full:
        return incoming

    parsed_old = _parse(pending)
    if parsed_old is None:
        return None
    old_header, old_fl, old_body = parsed_old
    try:
        if int(new_header["w"]) != int(old_header["w"]) or int(new_header["h"]) != int(old_header["h"]):
            return None
        if int(new_header["base"]) != int(old_header["seq"]):
            return None
    except (KeyError, TypeError, ValueError):
        return None

    # 时间序合并：旧补丁在前、新补丁在后；同矩形旧补丁丢弃、被更晚补丁完整覆盖的旧补丁剪掉。
    raw_entries: list[list] = []
    for src_header, fl, body, entries_out in ((old_header, old_fl, old_body, raw_entries), (new_header, new_fl, new_body, raw_entries)):
        for item in src_header.get("tiles") or []:
            if not isinstance(item, list) or len(item) != 6:
                continue
            x, y, w, h, offset, length = (int(v) for v in item)
            if length <= 0 or offset < fl or offset + length > len(body):
                continue
            entries_out.append([x, y, w, h, offset, length, body[offset : offset + length]])

    # 先按“同矩形只留最后一份”去重，再过滤被后续更宽补丁覆盖的条目。
    last_index_by_rect: dict[tuple[int, int, int, int], int] = {}
    for idx, e in enumerate(raw_entries):
        last_index_by_rect[(e[0], e[1], e[2], e[3])] = idx
    ordered = [e for idx, e in enumerate(raw_entries) if last_index_by_rect[(e[0], e[1], e[2], e[3])] == idx]
    dedup: list[list] = []
    for i, e in enumerate(ordered):
        covered = any(
            l[0] <= e[0] and l[1] <= e[1] and l[0] + l[2] >= e[0] + e[2] and l[1] + l[3] >= e[1] + e[3]
            for l in ordered[i + 1 :]
        )
        if not covered:
            dedup.append(e)

    full_bytes = old_body[:old_fl] if old_fl > 0 and (pending[5] & _FLAG_FULL) else b""
    # 重新计算 offset（偏移相对 body 起点，整帧在前所以补丁起点为 len(full_bytes)）。
    out_entries: list[list] = []
    offset = len(full_bytes)
    for e in dedup:
        length = len(e[6])
        out_entries.append([e[0], e[1], e[2], e[3], offset, length, e[6]])
        offset += length
    if not full_bytes and not out_entries:
        return None
    try:
        seq = int(new_header["seq"])
        base = int(old_header["base"])
        width = int(old_header["w"])
        height = int(old_header["h"])
        ts_ms = int(new_header.get("ts_ms") or 0)
    except (KeyError, TypeError, ValueError):
        return None
    return _pack(seq=seq, base=base, width=width, height=height, ts_ms=ts_ms, full=full_bytes, tiles=out_entries)
