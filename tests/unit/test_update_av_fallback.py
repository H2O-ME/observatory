"""360 文件防护拦截 staging 时的自动回退策略。

真机实测（DESKTOP-UMDVESO，2026-12）：更新解压在 ProgramData 下新建
``api-ms-win-*.dll`` 报 PermissionError，用户 Temp 允许；从用户 Temp 用
``os.replace`` 整目录改名进安装目录成功。本文件锁定：
1. 探针正确识别被拦目录、PermissionError 判别（含 winerror=5）；
2. 回退目录只取与安装目录同卷的候选；
3. ``stage_update`` 在主 staging 解压被拦时回退到可写候选；
4. 非 Windows 不改变原行为（不生成回退目录、不探测）。
"""

from __future__ import annotations

import asyncio
from pathlib import Path

import pytest

from observatory_agent.tasks import update as upd

pytestmark = pytest.mark.unit

_SHA = "a" * 64  # validate_sha256 只校验 64 位十六进制，不校内容


def test_probe_staging_writable_detects_blocked_dir(tmp_path: Path, monkeypatch) -> None:
    """探针写被拦的 API-set DLL 名；主目录拒绝→False，用户 Temp→True。"""
    blocked = tmp_path / "blocked"
    blocked.mkdir()
    original_write = Path.write_bytes

    def fake_write(self: Path, data: bytes):
        if self.name == upd._AV_PROBE_NAME and self.parent == blocked:
            raise PermissionError(13, "denied", str(self))
        return original_write(self, data)

    monkeypatch.setattr(Path, "write_bytes", fake_write)
    assert upd._probe_staging_writable(blocked) is False
    assert not (blocked / upd._AV_PROBE_NAME).exists(), "探针失败后不得留下残file"


def test_probe_staging_writable_creates_dir_and_cleans_probe(tmp_path: Path) -> None:
    target = tmp_path / "nested" / "staging"
    assert upd._probe_staging_writable(target) is True
    assert target.is_dir()
    assert not (target / upd._AV_PROBE_NAME).exists(), "成功探针后必须删掉探针文件"


def test_is_permission_error_covers_winerror5(monkeypatch) -> None:
    monkeypatch.setattr(upd, "_IS_WINDOWS", True)
    assert upd._is_permission_error(PermissionError(13, "denied")) is True
    assert upd._is_permission_error(OSError(5, "access denied")) is True  # winerror 场景 errno=5
    assert upd._is_permission_error(OSError(28, "no space")) is False
    # 非 Windows 上 errno=5 是 EIO，不能当权限错误。
    monkeypatch.setattr(upd, "_IS_WINDOWS", False)
    assert upd._is_permission_error(OSError(5, "access denied")) is False


def test_fallback_dirs_same_volume_only(tmp_path: Path, monkeypatch) -> None:
    """回退目录必须与安装目录同卷；跨卷候选不能进列表（os.replace 不可跨卷）。"""
    monkeypatch.setattr(upd, "_IS_WINDOWS", True)
    temp = tmp_path / "temp"
    temp.mkdir()

    # 平台无关的盘符解析：POSIX 上 splitdrive 恒为空串，无法测同卷约束。
    def fake_splitdrive(path):
        text = str(path)
        if len(text) >= 2 and text[1] == ":":
            return text[:2], text[2:]
        return "", text

    monkeypatch.setattr(upd.os.path, "splitdrive", fake_splitdrive)
    monkeypatch.setenv("TEMP", str(temp))
    monkeypatch.setenv("TMP", str(temp))
    monkeypatch.setenv("LOCALAPPDATA", str(temp))
    monkeypatch.delenv("SystemDrive", raising=False)

    # 跨卷 install：temp 候选不得入选（盘符不同）。
    cross = upd._fallback_staging_dirs(Path("Z:\\primary"), Path("Z:\\install"))
    assert (temp / "Observatory-staging") not in cross, "跨卷候选不得进入回退列表"
    # 同卷 install：temp 候选必须入选。
    same = upd._fallback_staging_dirs(tmp_path / "primary", tmp_path / "install")
    assert (temp / "Observatory-staging") in same


def test_fallback_dirs_empty_off_windows(monkeypatch) -> None:
    monkeypatch.setattr(upd, "_IS_WINDOWS", False)
    assert upd._fallback_staging_dirs(Path("C:\\primary"), Path("C:\\install")) == []


def test_stage_update_falls_back_when_extract_blocked(tmp_path: Path, monkeypatch) -> None:
    """主 staging 解压被 PermissionError 时，回退到候选目录完成解压。"""
    monkeypatch.setattr(upd, "_IS_WINDOWS", True)
    primary = tmp_path / "primary"
    fallback = tmp_path / "fallback"
    fallback.mkdir()
    archive = primary / "observatory-agent-9.9.9.zip"
    archive.parent.mkdir(parents=True, exist_ok=True)
    archive.write_bytes(b"payload")

    # 探针：主目录判定可写（避免探针先把 staging 换成 fallback），解压阶段才拦。
    monkeypatch.setattr(upd, "_probe_staging_writable", lambda d: True)
    # 回退候选只给 fallback（install_dir 同卷由该函数保证，这里直接打桩）。
    monkeypatch.setattr(upd, "_fallback_staging_dirs", lambda p, i: [fallback])
    monkeypatch.setattr(upd, "validate_sha256", lambda value: value)
    monkeypatch.setattr(upd, "verify_package", lambda path, checksum: None)

    async def fake_fetch(dest: Path) -> None:
        dest.write_bytes(b"payload")

    def fake_extract(src: Path, destination: Path) -> Path:
        if destination.parent == primary:
            raise PermissionError(13, "denied", str(destination))
        destination.mkdir(parents=True, exist_ok=True)
        return destination

    monkeypatch.setattr(upd, "extract_payload", fake_extract)

    payload = asyncio.run(
        upd.stage_update(
            version="9.9.9",
            sha256=_SHA,
            fetch=fake_fetch,
            staging_dir=primary,
            install_dir=tmp_path / "install",
        )
    )
    assert payload.parent == fallback, "解压必须回退到用户 Temp 候选目录"
    assert (payload / "VERSION").read_text(encoding="utf-8").strip() == "9.9.9"


def test_stage_update_all_blocked_raises_update_failed(tmp_path: Path, monkeypatch) -> None:
    """所有候选都被拦时抛 UpdateFailed（带取证信息），而不是静默成功。"""
    monkeypatch.setattr(upd, "_IS_WINDOWS", True)
    primary = tmp_path / "primary"
    primary.mkdir()
    monkeypatch.setattr(upd, "_probe_staging_writable", lambda d: True)
    monkeypatch.setattr(upd, "_fallback_staging_dirs", lambda p, i: [])
    monkeypatch.setattr(upd, "validate_sha256", lambda value: value)
    monkeypatch.setattr(upd, "verify_package", lambda path, checksum: None)

    async def fake_fetch(dest: Path) -> None:
        dest.write_bytes(b"payload")

    def fake_extract(src: Path, destination: Path) -> Path:
        raise PermissionError(13, "denied", str(destination))

    monkeypatch.setattr(upd, "extract_payload", fake_extract)

    with pytest.raises(upd.UpdateFailed, match="解压被文件防护持续拦截"):
        asyncio.run(
            upd.stage_update(
                version="9.9.9",
                sha256=_SHA,
                fetch=fake_fetch,
                staging_dir=primary,
                install_dir=tmp_path / "install",
            )
        )
