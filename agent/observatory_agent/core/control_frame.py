"""实时控制帧增量容器（分块脏区 JPEG，0.3.43）。

低上行链路下整帧 JPEG 每帧 20KB+ 会把带宽吃满，而桌面绝大多数时间只有
光标/小窗口在变。这里定义一种**可透传的二进制容器**：受控端把画面切成
64px 小格，只编码变化的格子；浏览器用 Canvas 把补丁叠到上一帧。

线格式（``payload`` 内部，外层仍是 v3 二进制控制帧）::

    "OBSF" | version(1) | flags(1) | header_len(4 BE) | header JSON | body

``flags`` bit0 = FULL：本帧自身含整帧 JPEG（body 前 ``fl`` 字节），浏览器可
直接作为新基底；否则是只含变化格子的 delta，``base`` 必须是浏览器当前序号。

``header JSON``::

    {"v":1,"seq":12,"base":11,"w":640,"h":360,"ts_ms":...,
     "fl":20512,"tiles":[[x,y,w,h,offset,length],...]}

``offset`` 相对 body 起点。旧版受控端仍发裸 JPEG（以 ``FF D8`` 开头，不含
``OBSF``），服务端与浏览器据此走旧的全量路径。

本模块是纯逻辑：不碰 IO/时钟/图像编码，方便 Python 与 Go 两端对照测试，
也方便链路合并器按 ``seq/base`` 合并尚未写出的增量补丁。

0.3.44：横向连续脏格会在编码端合并成条带（tile 的 ``w`` 不再恒等于 64），
``overlay_tiles`` 相应改为时间序合并（见其 docstring）。
"""

from __future__ import annotations

import json
import struct
from dataclasses import dataclass
from typing import Final, Iterable

MAGIC: Final[bytes] = b"OBSF"
FORMAT_VERSION: Final[int] = 1
FLAG_FULL: Final[int] = 0x01
_PREFIX: Final[struct.Struct] = struct.Struct(">4sBBI")
MAX_HEADER_BYTES: Final[int] = 64 * 1024
MAX_TILES: Final[int] = 4096

#: 每个脏格/整帧 JPEG 的尺寸（像素）。64 在 640-1024 宽桌面上是 10-16 列，
#: 光标移动通常只脏 1-2 格；再小则 JPEG 头开销与 tile 数量上升。
TILE_SIZE: Final[int] = 64


class ControlFrameError(ValueError):
    """增量容器损坏/不合法。"""


@dataclass(frozen=True, slots=True)
class Tile:
    x: int
    y: int
    w: int
    h: int
    data: bytes


@dataclass(frozen=True, slots=True)
class ControlContainer:
    seq: int
    base: int
    width: int
    height: int
    ts_ms: int
    full: bytes | None
    tiles: tuple[Tile, ...]

    @property
    def is_full(self) -> bool:
        return self.full is not None


def is_container(payload: bytes | bytearray) -> bool:
    """载荷是否像增量容器（旧版裸 JPEG 必须以 FF D8 开头、绝无 OBSF 前缀）。"""

    return len(payload) >= _PREFIX.size and bytes(payload[:4]) == MAGIC


def encode_container(
    *,
    seq: int,
    base: int,
    width: int,
    height: int,
    ts_ms: int,
    full: bytes | None = None,
    tiles: Iterable[Tile] = (),
) -> bytes:
    """组装一个 FULL 或 delta 容器；``full`` 存在时忽略 ``base`` 并置 FULL 位。"""

    if width <= 0 or height <= 0:
        raise ControlFrameError(f"画面尺寸非法：{width}x{height}")
    tile_list = list(tiles)
    if full is None and not tile_list:
        raise ControlFrameError("delta 容器没有任何变化格子")
    if len(tile_list) > MAX_TILES:
        raise ControlFrameError(f"格子数量过多：{len(tile_list)}")
    body_parts: list[bytes] = []
    offset = 0
    if full is not None:
        body_parts.append(full)
        offset = len(full)
    entries: list[list[int]] = []
    for tile in tile_list:
        if tile.w <= 0 or tile.h <= 0 or tile.x < 0 or tile.y < 0:
            raise ControlFrameError(f"格子几何非法：{tile.x},{tile.y},{tile.w}x{tile.h}")
        if not tile.data:
            continue
        entries.append([int(tile.x), int(tile.y), int(tile.w), int(tile.h), offset, len(tile.data)])
        body_parts.append(tile.data)
        offset += len(tile.data)
    if full is None and not entries:
        raise ControlFrameError("delta 容器没有任何有效格子数据")
    header = {
        "v": FORMAT_VERSION,
        "seq": int(seq),
        "base": 0 if full is not None else int(base),
        "w": int(width),
        "h": int(height),
        "ts_ms": int(ts_ms),
        "fl": len(full) if full is not None else 0,
        "tiles": entries,
    }
    raw_header = json.dumps(header, separators=(",", ":")).encode("utf-8")
    if len(raw_header) > MAX_HEADER_BYTES:
        raise ControlFrameError(f"容器头过大：{len(raw_header)}")
    flags = FLAG_FULL if full is not None else 0
    return _PREFIX.pack(MAGIC, FORMAT_VERSION, flags, len(raw_header)) + raw_header + b"".join(body_parts)


def decode_container(payload: bytes | bytearray) -> ControlContainer:
    """解析容器；格式不对抛 :class:`ControlFrameError`（不静默猜测）。"""

    data = bytes(payload)
    if not is_container(data):
        raise ControlFrameError("不是 OBSF 增量容器")
    magic, version, flags, header_len = _PREFIX.unpack_from(data, 0)
    if magic != MAGIC or version != FORMAT_VERSION:
        raise ControlFrameError(f"容器版本不支持：{version}")
    if header_len <= 0 or header_len > MAX_HEADER_BYTES or len(data) < _PREFIX.size + header_len:
        raise ControlFrameError(f"容器头长度非法：{header_len}")
    header_start = _PREFIX.size
    body_start = header_start + header_len
    try:
        header = json.loads(data[header_start:body_start].decode("utf-8"))
    except (UnicodeDecodeError, ValueError) as exc:
        raise ControlFrameError(f"容器头不是合法 JSON: {exc}") from exc
    if not isinstance(header, dict) or header.get("v") != FORMAT_VERSION:
        raise ControlFrameError("容器头结构非法")
    try:
        seq = int(header["seq"])
        base = int(header["base"])
        width = int(header["w"])
        height = int(header["h"])
        ts_ms = int(header.get("ts_ms") or 0)
        full_len = int(header.get("fl") or 0)
    except (KeyError, TypeError, ValueError) as exc:
        raise ControlFrameError(f"容器头字段缺失/类型错: {exc}") from exc
    body = data[body_start:]
    if width <= 0 or height <= 0 or full_len < 0 or full_len > len(body):
        raise ControlFrameError("容器尺寸或整帧长度非法")
    has_full = bool(flags & FLAG_FULL) or full_len > 0
    full = body[:full_len] if has_full and full_len > 0 else None
    raw_tiles = header.get("tiles") or []
    if not isinstance(raw_tiles, list) or len(raw_tiles) > MAX_TILES:
        raise ControlFrameError("容器格子列表非法")
    tiles: list[Tile] = []
    for entry in raw_tiles:
        if not isinstance(entry, list) or len(entry) != 6:
            raise ControlFrameError("容器格子条目非法")
        try:
            x, y, w, h, offset, length = (int(value) for value in entry)
        except (TypeError, ValueError) as exc:
            raise ControlFrameError(f"容器格子数值非法: {exc}") from exc
        if x < 0 or y < 0 or w <= 0 or h <= 0 or x + w > width or y + h > height:
            raise ControlFrameError(f"容器格子越界：{x},{y},{w}x{h}")
        if offset < full_len or length <= 0 or offset + length > len(body):
            raise ControlFrameError("容器格子数据偏移越界")
        tiles.append(Tile(x=x, y=y, w=w, h=h, data=body[offset : offset + length]))
    if full is None and not tiles:
        raise ControlFrameError("容器既无整帧也无格子")
    return ControlContainer(
        seq=seq,
        base=base,
        width=width,
        height=height,
        ts_ms=ts_ms,
        full=full,
        tiles=tuple(tiles),
    )


def overlay_tiles(base_tiles: Iterable[Tile], patch: Iterable[Tile]) -> list[Tile]:
    """把旧补丁与新补丁合成一组，保持**时间序**（旧在前、新在后）。

    浏览器按列表顺序逐格绘制（后画的覆盖先画的），所以正确语义是"新补丁永远
    排在旧补丁之后"——0.3.43 的按 ``(x, y)`` 键覆盖在纯 64px 网格下恰好等价
    （同键必同矩形），0.3.44 引入横向合并条带后不再成立：旧格 (128,0) 与新
    条带 (64,0,128x64) 键不同但区域被后者完整覆盖，若旧格仍排后面就会把新
    条带的右半用**过期像素**盖掉。因此这里改为：

    1. 精确同矩形的旧补丁丢弃（新版本取代）；
    2. 新补丁一律追加到末尾（后画 = 生效）；
    3. 被任何一个**更晚**补丁完整覆盖的旧补丁剪掉（纯粹省字节，不影响画面）。
    """

    patch_list = list(patch)
    patch_rects = {(tile.x, tile.y, tile.w, tile.h) for tile in patch_list}
    out: list[Tile] = [
        tile for tile in base_tiles if (tile.x, tile.y, tile.w, tile.h) not in patch_rects
    ]
    out.extend(patch_list)
    kept: list[Tile] = []
    for index, tile in enumerate(out):
        covered = any(
            later.x <= tile.x
            and later.y <= tile.y
            and later.x + later.w >= tile.x + tile.w
            and later.y + later.h >= tile.y + tile.h
            for later in out[index + 1 :]
        )
        if not covered:
            kept.append(tile)
    return kept


def merge_containers(old_payload: bytes, new_payload: bytes) -> bytes | None:
    """把尚未写出的旧容器与刚到的新容器合并成一个等价容器。

    仅处理可链接的 delta：
    - 新帧是 FULL：直接返回 ``new_payload``（自包含重置）；
    - 新旧都是容器且 ``new.base == old.seq``：合并补丁格子；旧 FULL 保留整帧
      基底，旧 delta 保留原 ``base``（浏览器仍从它已有的序号接上）；
    - 其它情况（旧版裸 JPEG、链断裂、尺寸变化）：返回 ``None`` 由调用方按
      "新帧替换旧帧"处理，浏览器发现 base 对不上会请求关键帧恢复。
    """

    if not (is_container(old_payload) and is_container(new_payload)):
        return None
    try:
        old = decode_container(old_payload)
        new = decode_container(new_payload)
    except ControlFrameError:
        return None
    if new.is_full:
        return bytes(new_payload)
    if old.width != new.width or old.height != new.height:
        return None
    if new.base != old.seq:
        return None
    tiles = overlay_tiles(old.tiles, new.tiles)
    try:
        return encode_container(
            seq=new.seq,
            base=old.base,
            width=new.width,
            height=new.height,
            ts_ms=new.ts_ms,
            full=old.full,
            tiles=tiles,
        )
    except ControlFrameError:
        return None


__all__ = [
    "ControlContainer",
    "ControlFrameError",
    "FLAG_FULL",
    "FORMAT_VERSION",
    "MAGIC",
    "TILE_SIZE",
    "Tile",
    "decode_container",
    "encode_container",
    "is_container",
    "merge_containers",
    "overlay_tiles",
]
