"""0.3.17：控制帧必须有独立的（更小的）分辨率上限。

为什么值得单独测：控制流在 1600 宽 JPEG（150-250KB/帧）下会把 1-2Mbps 的
上行塞死——合并发送让它不断流，但每帧在 TCP 上队头阻塞输入事件，"点击无
响应"就是这么来的。这条链路的关键契约是：**控制帧的编码宽度只跟
``control_max_width`` 走，与周期采集的 ``max_width`` 互不影响**——否则改时间
线画质会悄悄改变实时流体积，反之亦然。用假 source 出 1920×1080 图，不碰真桌面。
"""

from __future__ import annotations

import threading

from PIL import Image, ImageDraw
import pytest

from observatory_agent.core.control_frame import Tile, decode_container, encode_container, merge_containers
from observatory_agent.tasks.capture import (
    DEFAULT_CONTROL_MAX_WIDTH,
    DEFAULT_CONTROL_QUALITY,
    CaptureEngine,
    CaptureSettings,
)

pytestmark = pytest.mark.unit

_BIG = (1920, 1080)


class _FakeSource:
    """返回固定 1920×1080 渐变图的假抓屏源（FrameSource 协议的最小子集）。"""

    def __init__(self) -> None:
        self.lock = threading.Lock()
        image = Image.new("RGB", _BIG)
        for x in range(0, _BIG[0], 64):
            for y in range(0, _BIG[1], 64):
                image.putpixel((x, y), (x % 256, y % 256, (x + y) % 256))
        self._image = image

    def grab(self, _display: int) -> Image.Image:
        with self.lock:
            return self._image.copy()

    def monitors(self) -> list[dict[str, int]]:
        return [{"index": 0, "width": _BIG[0], "height": _BIG[1]}]


def _engine(**settings: object) -> CaptureEngine:
    return CaptureEngine(source=_FakeSource(), settings=dict(settings), clock=lambda: 1_700_000_000_000)


def test_control_defaults_are_smaller_than_timeline() -> None:
    resolved = CaptureSettings.from_mapping({})
    assert resolved.control_max_width == DEFAULT_CONTROL_MAX_WIDTH == 1024
    assert resolved.control_quality == DEFAULT_CONTROL_QUALITY == 40
    # 控制流上限必须真的比时间线小，否则这次修复没有意义
    assert resolved.control_max_width < resolved.max_width


def test_control_frame_is_encoded_at_control_max_width() -> None:
    engine = _engine()  # 默认：max_width=1600 / control_max_width=1024
    frame = engine.capture_control_frame()
    assert frame.width == 1024, "控制帧宽度必须走 control_max_width，而不是 max_width"
    assert frame.kind == "control"
    assert 1600 < 1920, "保证假源确实大于两个上限（测试有效性前提）"


def test_control_max_width_is_independent_from_timeline_max_width() -> None:
    engine = _engine(max_width=1600, control_max_width=640)
    control = engine.capture_control_frame()
    assert control.width == 640
    timeline = engine.capture_now()
    assert timeline.width == 1600, "改控制流上限不得影响时间线出图"


def test_control_max_width_clamps_and_survives_bad_values() -> None:
    assert CaptureSettings.from_mapping({"control_max_width": 100}).control_max_width == 320
    assert CaptureSettings.from_mapping({"control_max_width": 99999}).control_max_width == 3840
    assert CaptureSettings.from_mapping({"control_max_width": "abc"}).control_max_width == 1024


def test_agent_fallback_settings_carry_the_new_keys() -> None:
    from observatory_agent.core.config import DEFAULT_SETTINGS

    assert DEFAULT_SETTINGS["control_max_width"] == 1024
    assert DEFAULT_SETTINGS["control_quality"] == 40


def test_control_frame_bytes_shrink_beyond_ratio() -> None:
    """同源同质下，1024 宽控制帧的体积应显著小于 1600 宽（像素比 0.41）。"""

    engine = _engine(control_quality=55)
    small = engine.capture_control_frame().payload
    engine.apply_settings({"control_max_width": 1600, "control_quality": 55})
    big = engine.capture_control_frame().payload
    assert len(small) < len(big) * 0.6, f"降宽后体积没有按比例下降: {len(small)} vs {len(big)}"


class _MutableSource:
    def __init__(self, size=(640, 360)) -> None:
        self.lock = threading.Lock()
        self._image = Image.new("RGB", size, (30, 60, 90))

    def grab(self, _display: int) -> Image.Image:
        with self.lock:
            return self._image.copy()

    def monitors(self) -> list[dict[str, int]]:
        return [{"index": 0, "width": self._image.width, "height": self._image.height}]

    def draw_box(self, box: tuple[int, int, int, int]) -> None:
        with self.lock:
            draw = ImageDraw.Draw(self._image)
            draw.rectangle(box, fill=(250, 250, 250))


def test_delta_control_frame_sends_only_changed_tiles() -> None:
    """0.3.43：首帧整帧，静止返回 None，局部变化只传脏格子，keyframe 强制整帧。"""

    source = _MutableSource()
    engine = CaptureEngine(
        source=source,
        settings={"control_max_width": 640, "control_quality": 40},
        clock=lambda: 1_700_000_000_000,
    )
    first = engine.capture_control_frame(delta=True)
    assert first is not None
    full = decode_container(first.payload)
    assert full.is_full and full.seq == 1 and full.width == 640 and full.height == 360

    assert engine.capture_control_frame(delta=True) is None, "画面没变不应占上行带宽"

    source.draw_box((10, 10, 40, 40))
    delta_frame = engine.capture_control_frame(delta=True)
    assert delta_frame is not None
    delta = decode_container(delta_frame.payload)
    assert delta.seq == 2 and delta.base == 1
    assert not delta.is_full
    assert [(tile.x, tile.y, tile.w, tile.h) for tile in delta.tiles] == [(0, 0, 64, 64)]
    assert len(delta_frame.payload) < len(first.payload), "单格补丁应远小于整帧"

    engine.force_control_keyframe()
    keyframe = engine.capture_control_frame(delta=True)
    assert keyframe is not None
    forced = decode_container(keyframe.payload)
    assert forced.is_full and forced.seq == 3


def test_control_min_quality_allows_abr_down_to_16() -> None:
    """0.3.46：控制流编码允许 quality=16（不再被时间线的 30 下限悄悄抬回去）。"""

    engine = CaptureEngine(
        source=_MutableSource(),
        settings={"control_max_width": 640, "control_quality": 40},
        clock=lambda: 1_700_000_000_000,
    )
    low = engine.capture_control_frame(quality=16, delta=False)
    high = engine.capture_control_frame(quality=55, delta=False)
    assert low is not None and high is not None
    assert low.quality == 16
    assert len(low.payload) < len(high.payload), f"q16 整帧应小于 q55: {len(low.payload)} vs {len(high.payload)}"


def test_merge_containers_keeps_full_base_and_overlays_tiles() -> None:
    old = encode_container(
        seq=1, base=0, width=128, height=64, ts_ms=1, full=b"FULL"
    )
    new = encode_container(
        seq=2,
        base=1,
        width=128,
        height=64,
        ts_ms=2,
        tiles=[Tile(0, 0, 64, 64, b"PATCH")],
    )
    merged_payload = merge_containers(old, new)
    assert merged_payload is not None
    merged = decode_container(merged_payload)
    assert merged.seq == 2 and merged.base == 0
    assert merged.full == b"FULL"
    assert [tile.data for tile in merged.tiles] == [b"PATCH"]


def test_delta_control_frame_merges_horizontal_dirty_run() -> None:
    """0.3.44：同一行水平相邻的脏格合成一条带——少 N-1 份 JPEG 表头（实测省 ~32%）。"""

    source = _MutableSource()
    engine = CaptureEngine(
        source=source,
        settings={"control_max_width": 640, "control_quality": 40},
        clock=lambda: 1_700_000_000_000,
    )
    assert engine.capture_control_frame(delta=True) is not None  # 首帧整帧
    # 矩形横跨第 0 行的 0/64/128/192 四个格子列（x 10..200）。
    source.draw_box((10, 10, 200, 60))
    delta_frame = engine.capture_control_frame(delta=True)
    assert delta_frame is not None
    delta = decode_container(delta_frame.payload)
    assert not delta.is_full
    assert [(tile.x, tile.y, tile.w, tile.h) for tile in delta.tiles] == [(0, 0, 256, 64)]


def test_merge_containers_orders_newer_tiles_last_and_prunes_contained() -> None:
    """0.3.44：条带场景的合并必须保时间序——新补丁永远后画；被完整覆盖的旧格剪掉。"""

    # 旧补丁是两个散格，新补丁是一条覆盖两者的条带：旧格被完整覆盖必须剪掉，
    # 否则浏览器后画的旧格会把新条带用过期像素盖掉。
    old = encode_container(
        seq=2,
        base=1,
        width=192,
        height=64,
        ts_ms=2,
        tiles=[Tile(64, 0, 64, 64, b"OLD-B"), Tile(128, 0, 64, 64, b"OLD-C")],
    )
    new = encode_container(
        seq=3,
        base=2,
        width=192,
        height=64,
        ts_ms=3,
        tiles=[Tile(64, 0, 128, 64, b"NEW-STRIP")],
    )
    merged = decode_container(merge_containers(old, new))
    assert merged.seq == 3 and merged.base == 1
    assert [(tile.x, tile.y, tile.w, tile.h, tile.data) for tile in merged.tiles] == [
        (64, 0, 128, 64, b"NEW-STRIP")
    ]

    # 新补丁只盖住旧条带左半：两个都得发，且新的必须排在旧的后面（后画=生效）。
    old2 = encode_container(
        seq=2,
        base=1,
        width=192,
        height=64,
        ts_ms=2,
        tiles=[Tile(0, 0, 128, 64, b"OLD-STRIP")],
    )
    new2 = encode_container(
        seq=3,
        base=2,
        width=192,
        height=64,
        ts_ms=3,
        tiles=[Tile(64, 0, 64, 64, b"NEW-CELL")],
    )
    merged2 = decode_container(merge_containers(old2, new2))
    assert [tile.data for tile in merged2.tiles] == [b"OLD-STRIP", b"NEW-CELL"]
