// files 命令（tasks/fs.py 移植）：12 种文件操作 + 分片读写。
// 授权边界与 Python 版一致：以受控端所属账户的 Windows ACL 为边界；
// file_write_enabled 只约束 write（服务端配置下发，App 原子门控）。
package command

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	// MaxListEntries 单次目录列表上限（fs.py:40）。
	MaxListEntries = 5000
	// MaxSearchResults 单次搜索结果上限。
	MaxSearchResults = 500
	// MaxReadBytes 单次 files read 的原始字节上限（base64 后留在 1MiB 信封内）。
	MaxReadBytes = 700 * 1024
	// MaxWriteBytes 单次 files write 的原始字节上限（与服务端 MAX_CHUNK_BYTES 对齐）。
	MaxWriteBytes = 1024 * 1024
	// MaxWriteSpanBytes 稀疏文件防护：offset 最多超出现有大小这么多字节。
	MaxWriteSpanBytes = 64 * 1024 * 1024
)

var fileErrorText = map[int]string{
	2:   "找不到文件",
	3:   "找不到路径",
	5:   "拒绝访问",
	32:  "文件正被占用",
	80:  "文件已存在",
	112: "磁盘空间不足",
	123: "文件名不合法",
	206: "文件名或扩展名过长",
	267: "目录名无效",
}

type fileOpError struct{ msg string }

func (e *fileOpError) Error() string { return e.msg }

// describeFileError 把 OSError/Windows 错误码翻成中文（fs.py:105-124）。
func describeFileError(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if text, ok := fileErrorText[int(errno)]; ok {
			return fmt.Sprintf("%s（%d）", text, int(errno))
		}
	}
	return err.Error()
}

var percentEnvRE = regexp.MustCompile(`%([^%]+)%`)

// expandPathVars 只展开 %VAR%（Windows 版 os.path.expandvars 不展开 $VAR，
// 避免 C:\C$\... 这类路径被吃掉）。
func expandPathVars(text string) string {
	return percentEnvRE.ReplaceAllStringFunc(text, func(match string) string {
		name := match[1 : len(match)-1]
		if value, ok := os.LookupEnv(name); ok {
			return value
		}
		return match
	})
}

// resolveFilePath 展开（%VAR% / ~）与去引号；空路径与 NUL 拒绝（fs.py:127-139）。
func resolveFilePath(raw any) (string, error) {
	text, _ := raw.(string)
	text = strings.TrimSpace(strings.Trim(strings.TrimSpace(text), "\""))
	if text == "" {
		return "", &fileOpError{"缺少路径"}
	}
	if strings.ContainsRune(text, 0) {
		return "", &fileOpError{"路径包含非法字符"}
	}
	text = expandPathVars(text)
	if text == "~" || strings.HasPrefix(text, "~/") || strings.HasPrefix(text, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			text = home + text[1:]
		}
	}
	return filepath.Clean(text), nil
}

func fileAttributesOf(path string) uint32 {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return 0
	}
	return attrs
}

func isReparsePoint(path string) bool {
	return fileAttributesOf(path)&0x400 != 0 // FILE_ATTRIBUTE_REPARSE_POINT
}

// fileEntry 构造成 ./list/stat/search 通用的条目 DTO（fs.py:208-225）。
func fileEntry(path string, info os.FileInfo) map[string]any {
	isDir := false
	var size int64
	var mtime int64
	if info != nil {
		isDir = info.IsDir()
		if !isDir {
			size = info.Size()
		}
		mtime = info.ModTime().UnixMilli()
	}
	name := filepath.Base(path)
	if name == "." || name == "" || name == string(filepath.Separator) {
		name = path
	}
	attrs := fileAttributesOf(path)
	return map[string]any{
		"name":     name,
		"path":     path,
		"is_dir":   isDir,
		"size":     size,
		"mtime_ms": mtime,
		"hidden":   attrs&(0x2|0x4) != 0, // HIDDEN | SYSTEM
		"drive":    filepath.VolumeName(path),
	}
}

func winFiletimeMS(ft syscall.Filetime) int64 {
	if ft.Nanoseconds() == 0 {
		return 0
	}
	return time.Unix(0, ft.Nanoseconds()).UnixMilli()
}

func listDir(path string) (map[string]any, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("找不到路径（3）：%s", path)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("不是目录：%s", path)
	}
	dirEntries, err := os.ReadDir(path)
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	entries := make([]map[string]any, 0, min(len(dirEntries), MaxListEntries))
	truncated := false
	for _, de := range dirEntries {
		if len(entries) >= MaxListEntries {
			truncated = true
			break
		}
		full := filepath.Join(path, de.Name())
		itemInfo, err := os.Stat(full) // follow symlink（对齐 Python DirEntry.stat 默认）
		if err != nil {
			continue
		}
		entries = append(entries, fileEntry(full, itemInfo))
	}
	sort.SliceStable(entries, func(i, j int) bool {
		di, _ := entries[i]["is_dir"].(bool)
		dj, _ := entries[j]["is_dir"].(bool)
		if di != dj {
			return di
		}
		ni, _ := entries[i]["name"].(string)
		nj, _ := entries[j]["name"].(string)
		return strings.ToLower(ni) < strings.ToLower(nj)
	})
	parent := filepath.Dir(path)
	var parentValue any = parent
	if parent == path {
		parentValue = nil
	}
	return map[string]any{
		"path":      path,
		"parent":    parentValue,
		"entries":   entries,
		"truncated": truncated,
		"drives":    nil,
	}, nil
}

// isReadOnlyPath 判断当前 token 是否实际不可写（fs.py:352 的 os.access(path, W_OK)
// 语义）：目录回退只读属性位；文件用 CreateFile(GENERIC_WRITE) 实际探测，
// 成功即关闭（不带 TRUNCATE，不改内容），ACCESS_DENIED 视为只读。
func isReadOnlyPath(path string, info os.FileInfo) bool {
	if info != nil && info.IsDir() {
		return fileAttributesOf(path)&0x1 != 0 // FILE_ATTRIBUTE_READONLY
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fileAttributesOf(path)&0x1 != 0
	}
	handle, err := windows.CreateFile(
		ptr,
		windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err == nil {
		_ = windows.CloseHandle(handle)
		return false
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return true
	}
	// 其他错误（共享冲突/竞态删除等）：回退只读属性位。
	return fileAttributesOf(path)&0x1 != 0
}

func statFilePath(path string) (map[string]any, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("找不到文件或路径（2）：%s", path)
	}
	entry := fileEntry(path, info)
	attrs := fileAttributesOf(path)
	entry["attributes"] = int(attrs)
	entry["created_ms"] = int64(0)
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		entry["created_ms"] = winFiletimeMS(data.CreationTime)
	}
	entry["readonly"] = isReadOnlyPath(path, info)
	return entry, nil
}

func mkdirPath(path string) (map[string]any, error) {
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("已存在：%s", path)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, errors.New(describeFileError(err))
	}
	return map[string]any{"path": path}, nil
}

func isLinkLike(path string) bool {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir() && isReparsePoint(path)
}

// removeTreeNoFollow 递归删除目录树，但不跟随符号链接/junction/reparse point：
// 链接子项只删除链接本身，绝不进入目标（防子目录 junction 删穿外部目录）。
func removeTreeNoFollow(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || isReparsePoint(path) {
		return os.Remove(path)
	}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := removeTreeNoFollow(filepath.Join(path, entry.Name())); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
		}
	}
	return os.Remove(path)
}

func deletePath(path string, recursive bool) (map[string]any, error) {
	if _, err := os.Lstat(path); err != nil {
		return nil, fmt.Errorf("找不到文件或路径（2）：%s", path)
	}
	linkLike := isLinkLike(path)
	info, statErr := os.Stat(path)
	isDir := statErr == nil && info.IsDir()
	var err error
	switch {
	case linkLike:
		// 符号链接/junction 只删链接本身，绝不递归进目标（fs.py:368-388）。
		err = os.Remove(path)
	case isDir && recursive:
		// 自实现递归删除：子目录里的 junction/reparse point 只删链接本身，
		// 不能直接用 os.RemoveAll 以防删穿外部目标。
		err = removeTreeNoFollow(path)
	default:
		err = os.Remove(path)
	}
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	return map[string]any{"path": path}, nil
}

func resolveTargetPath(source, target string) (string, error) {
	text := strings.TrimSpace(strings.Trim(strings.TrimSpace(target), "\""))
	if text == "" {
		return "", &fileOpError{"缺少目标路径"}
	}
	if !filepath.IsAbs(text) {
		text = filepath.Join(filepath.Dir(source), text)
	}
	return filepath.Clean(text), nil
}

func renamePath(path, target string) (map[string]any, error) {
	destination, err := resolveTargetPath(path, target)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(path, destination); err != nil {
		return nil, errors.New(describeFileError(err))
	}
	return map[string]any{"path": path, "target": destination}, nil
}

func copyFileContents(source, destination string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chtimes(destination, info.ModTime(), info.ModTime())
	return nil
}

func copyTree(source, destination string) error {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		src := filepath.Join(source, entry.Name())
		dst := filepath.Join(destination, entry.Name())
		info, err := os.Stat(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if info.IsDir() {
			if err := copyTree(src, dst); err != nil {
				return err
			}
		} else if err := copyFileContents(src, dst); err != nil {
			return err
		}
	}
	return nil
}

func copyPath(path, target string) (map[string]any, error) {
	destination, err := resolveTargetPath(path, target)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	if info.IsDir() && !isLinkLike(path) {
		err = copyTree(path, destination)
	} else {
		actual := destination
		// 对齐 shutil.copy2：目标是已存在目录时复制到 目录/源文件名。
		if dstInfo, statErr := os.Stat(destination); statErr == nil && dstInfo.IsDir() {
			actual = filepath.Join(destination, filepath.Base(path))
		}
		if mkErr := os.MkdirAll(filepath.Dir(actual), 0o755); mkErr != nil {
			err = mkErr
		} else {
			err = copyFileContents(path, actual)
		}
	}
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	return map[string]any{"path": path, "target": destination}, nil
}

func movePath(path, target string) (map[string]any, error) {
	destination, err := resolveTargetPath(path, target)
	if err != nil {
		return nil, err
	}
	realDst := destination
	// 对齐 shutil.move：目标是已存在目录时移入 目录/源文件名；realDst 已存在
	// 时明确报错，绝不静默覆盖。
	if dstInfo, statErr := os.Stat(destination); statErr == nil && dstInfo.IsDir() {
		realDst = filepath.Join(destination, filepath.Base(path))
		if _, existsErr := os.Lstat(realDst); existsErr == nil {
			return nil, &fileOpError{fmt.Sprintf("目标已存在：%s", realDst)}
		}
	}
	if mkErr := os.MkdirAll(filepath.Dir(realDst), 0o755); mkErr != nil {
		return nil, errors.New(describeFileError(mkErr))
	}
	if err := os.Rename(path, realDst); err != nil {
		var errno syscall.Errno
		if !(errors.As(err, &errno) && int(errno) == 17) { // ERROR_NOT_SAME_DEVICE
			return nil, errors.New(describeFileError(err))
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			return nil, errors.New(describeFileError(statErr))
		}
		if info.IsDir() && !isLinkLike(path) {
			if err := copyTree(path, realDst); err != nil {
				return nil, errors.New(describeFileError(err))
			}
		} else if err := copyFileContents(path, realDst); err != nil {
			return nil, errors.New(describeFileError(err))
		}
		// 复制全部成功后才删除源（shutil.move 语义）；递归删除不跟随 junction。
		if info.IsDir() && !isLinkLike(path) {
			if err := removeTreeNoFollow(path); err != nil {
				return nil, errors.New(describeFileError(err))
			}
		} else if err := os.Remove(path); err != nil {
			return nil, errors.New(describeFileError(err))
		}
	}
	// Python fs.py move 返回解析后的 destination（而非 realDst）。
	return map[string]any{"path": path, "target": destination}, nil
}

func searchFiles(base, pattern string, recursive bool) (map[string]any, error) {
	info, err := os.Stat(base)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("不是目录：%s", base)
	}
	needle := strings.ToLower(strings.Trim(pattern, "*"))
	if needle == "" {
		needle = "*"
	}
	glob := strings.ReplaceAll("*"+needle+"*", "[!", "[^") // fnmatch 取反字符类 → path.Match
	results := make([]map[string]any, 0)
	truncated := false

	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if truncated {
				return
			}
			full := filepath.Join(dir, entry.Name())
			isDir := entry.IsDir()
			if isDir && isReparsePoint(full) {
				continue // 剪掉 junction/reparse point，避免环无限递归（fs.py:440）
			}
			matched := false
			if !isDir || !isReparsePoint(full) {
				if ok, _ := path.Match(glob, strings.ToLower(entry.Name())); ok {
					matched = true
				}
			}
			if matched {
				if itemInfo, statErr := os.Stat(full); statErr == nil {
					results = append(results, fileEntry(full, itemInfo))
					if len(results) >= MaxSearchResults {
						truncated = true
						return
					}
				}
			}
			if recursive && isDir {
				walk(full)
			}
		}
	}
	walk(base)
	return map[string]any{"path": base, "entries": results, "truncated": truncated}, nil
}

func readChunk(path string, offset, length int64) (map[string]any, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("找不到文件（2）：%s", path)
	}
	size := info.Size()
	want := int64(MaxReadBytes)
	if length > 0 && length < want {
		want = length
	}
	if want < 1 {
		want = 1
	}
	start := offset
	if start < 0 {
		start = 0
	}
	if start > size {
		start = size
	}
	handle, err := os.Open(path)
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	defer handle.Close()
	buf := make([]byte, want)
	n, readErr := handle.ReadAt(buf, start)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, errors.New(describeFileError(readErr))
	}
	data := buf[:n]
	return map[string]any{
		"offset": start,
		"length": n,
		"size":   size,
		"eof":    start+int64(n) >= size,
		"data":   base64.StdEncoding.EncodeToString(data),
	}, nil
}

// fileWriteLocks 按规范化路径（小写 Clean）分锁：并发写同一文件串行，
// 不同文件互不阻塞（Python fs.py _WRITE_LOCKS 同语义）。
var (
	fileWriteLocksMu sync.Mutex
	fileWriteLocks   = map[string]*sync.Mutex{}
)

func fileWriteLockFor(path string) *sync.Mutex {
	key := strings.ToLower(filepath.Clean(path))
	fileWriteLocksMu.Lock()
	defer fileWriteLocksMu.Unlock()
	lock := fileWriteLocks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		fileWriteLocks[key] = lock
	}
	return lock
}

func writeChunk(path string, offset int64, data []byte, truncate, allowWrite bool) (map[string]any, error) {
	if !allowWrite {
		return nil, &fileOpError{"服务器已禁用文件写入"}
	}
	if len(data) > MaxWriteBytes {
		return nil, &fileOpError{fmt.Sprintf("单个分片超过 %dMiB", MaxWriteBytes/(1024*1024))}
	}
	if offset < 0 {
		return nil, &fileOpError{"写入 offset 非法"}
	}
	if truncate && offset > MaxWriteSpanBytes {
		// truncate 后仍按 offset 定位写入；允许任意大 offset 可在磁盘上凭空造出
		// 巨大稀疏洞，绕过下面的稀疏防护，因此同样限制绝对跨度。
		return nil, &fileOpError{fmt.Sprintf(
			"truncate 写入 offset %d 超过 %dMiB 上限",
			offset, MaxWriteSpanBytes/(1024*1024),
		)}
	}
	lock := fileWriteLockFor(path)
	lock.Lock()
	defer lock.Unlock()
	var currentSize int64
	if info, err := os.Stat(path); err == nil {
		currentSize = info.Size()
	}
	if !truncate && offset > currentSize+MaxWriteSpanBytes {
		return nil, &fileOpError{fmt.Sprintf(
			"写入 offset %d 超过现有大小 %d + %dMiB（稀疏文件防护）；如需重建文件请携带 truncate",
			offset, currentSize, MaxWriteSpanBytes/(1024*1024),
		)}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, errors.New(describeFileError(err))
	}
	_, statErr := os.Stat(path)
	exists := statErr == nil
	var flags int
	switch {
	case truncate:
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	case exists:
		flags = os.O_WRONLY
	case offset == 0:
		flags = os.O_WRONLY | os.O_CREATE
	default:
		return nil, &fileOpError{fmt.Sprintf("分片续写要求文件已存在：%s", path)}
	}
	handle, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	if offset > 0 {
		if _, err := handle.Seek(offset, io.SeekStart); err != nil {
			_ = handle.Close()
			return nil, errors.New(describeFileError(err))
		}
	}
	if n, err := handle.Write(data); err != nil {
		_ = handle.Close()
		return nil, errors.New(describeFileError(err))
	} else if n != len(data) {
		_ = handle.Close()
		return nil, fmt.Errorf("写入不完整：仅写入 %d/%d 字节", n, len(data))
	}
	if err := handle.Close(); err != nil {
		return nil, errors.New(describeFileError(err))
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	return map[string]any{
		"path":    path,
		"offset":  offset,
		"written": len(data),
		"size":    info.Size(),
	}, nil
}

func hashFilePath(path string) (map[string]any, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("找不到文件（2）：%s", path)
	}
	handle, err := os.Open(path)
	if err != nil {
		return nil, errors.New(describeFileError(err))
	}
	defer handle.Close()
	digest := sha256.New()
	buf := make([]byte, 1024*1024)
	if _, err := io.CopyBuffer(digest, handle, buf); err != nil {
		return nil, errors.New(describeFileError(err))
	}
	return map[string]any{
		"path":      path,
		"sha256":    hex.EncodeToString(digest.Sum(nil)),
		"size":      info.Size(),
		"algorithm": "sha256",
	}, nil
}

func volumeInfo(rootPtr *uint16) (string, string) {
	labelBuf := make([]uint16, 261)
	fsBuf := make([]uint16, 261)
	err := windows.GetVolumeInformation(
		rootPtr,
		&labelBuf[0], uint32(len(labelBuf)),
		nil, nil, nil,
		&fsBuf[0], uint32(len(fsBuf)),
	)
	if err != nil {
		return "", ""
	}
	return windows.UTF16ToString(labelBuf), windows.UTF16ToString(fsBuf)
}

func drivesInfo() (map[string]any, error) {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil, &fileOpError{"枚举驱动器失败: " + describeFileError(err)}
	}
	typeNames := map[uint32]string{2: "可移动磁盘", 3: "本地磁盘", 4: "网络驱动器", 5: "光驱", 6: "RAM 磁盘"}
	items := make([]map[string]any, 0)
	for index := 0; index < 26; index++ {
		if mask&(1<<uint(index)) == 0 {
			continue
		}
		root := string(rune('A'+index)) + ":\\"
		rootPtr, ptrErr := windows.UTF16PtrFromString(root)
		if ptrErr != nil {
			continue
		}
		driveType := windows.GetDriveType(rootPtr)
		if driveType == 1 { // DRIVE_NO_ROOT_DIR
			continue
		}
		label, filesystem := volumeInfo(rootPtr)
		var total, free uint64
		var freeToCaller uint64
		if err := windows.GetDiskFreeSpaceEx(rootPtr, &freeToCaller, &total, &free); err == nil {
			free = freeToCaller
		} else {
			total, free = 0, 0
		}
		typeName := typeNames[driveType]
		if typeName == "" {
			typeName = "驱动器"
		}
		display := typeName
		if label != "" {
			display = label
		}
		items = append(items, map[string]any{
			"name":       fmt.Sprintf("%s (%s)", display, root[:2]),
			"path":       root,
			"is_dir":     true,
			"size":       total,
			"mtime_ms":   0,
			"hidden":     false,
			"drive":      root[:2],
			"free":       free,
			"filesystem": filesystem,
		})
	}
	return map[string]any{"drives": items, "server_time_ms": 0}, nil
}

func int64Field(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

func boolField(m map[string]any, key string) bool {
	switch v := m[key].(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	}
	return false
}

func performFileOp(op string, payload map[string]any, allowWrite bool) (map[string]any, error) {
	switch op {
	case "drives", "list", "stat", "mkdir", "delete", "rename", "copy", "move", "search", "read", "write", "hash":
	default:
		return nil, &fileOpError{fmt.Sprintf("不支持的操作: %s", op)}
	}
	if !allowWrite {
		switch op {
		case "mkdir", "delete", "rename", "copy", "move", "write":
			return nil, &fileOpError{"服务器已禁用文件写入"}
		}
	}
	pathValue := payload["path"]
	switch op {
	case "drives":
		return drivesInfo()
	case "list":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return listDir(resolved)
	case "stat":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return statFilePath(resolved)
	case "mkdir":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return mkdirPath(resolved)
	case "delete":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return deletePath(resolved, boolField(payload, "recursive"))
	case "rename":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return renamePath(resolved, stringField(payload, "target"))
	case "copy":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return copyPath(resolved, stringField(payload, "target"))
	case "move":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return movePath(resolved, stringField(payload, "target"))
	case "search":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return searchFiles(resolved, stringField(payload, "pattern"), boolField(payload, "recursive"))
	case "read":
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return readChunk(resolved, int64Field(payload, "offset"), int64Field(payload, "length"))
	case "write":
		rawData, present := payload["data"]
		if !present {
			return nil, &fileOpError{"写入命令缺少 data 字段（base64）"}
		}
		rawText, _ := rawData.(string)
		decoded, decodeErr := base64.StdEncoding.DecodeString(rawText)
		if decodeErr != nil {
			return nil, &fileOpError{"写入数据不是合法 base64"}
		}
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return writeChunk(
			resolved,
			int64Field(payload, "offset"),
			decoded,
			boolField(payload, "truncate"),
			allowWrite,
		)
	default: // hash
		resolved, err := resolveFilePath(pathValue)
		if err != nil {
			return nil, err
		}
		return hashFilePath(resolved)
	}
}

// FileWriteEnabled 门控函数（服务层注入：读 settings["file_write_enabled"]）。
type FileWriteEnabled func() bool

// RegisterFiles 注册 files 处理器；回执载荷与 Python perform() 逐字段一致
// （ok/op/data/error/elapsed_ms，data 内附 server_time_ms）。
func RegisterFiles(d *Dispatcher, writeEnabled FileWriteEnabled) {
	d.Register("files", func(cmd *Command) *Result {
		allowWrite := true
		if writeEnabled != nil {
			allowWrite = writeEnabled()
		}
		op := stringField(cmd.Payload, "op")
		started := time.Now().UnixMilli()
		data, err := performFileOp(op, cmd.Payload, allowWrite)
		if err != nil {
			return &Result{OK: false, Error: err.Error(), ErrorCode: ERROR_BAD_REQUEST}
		}
		data["server_time_ms"] = time.Now().UnixMilli()
		return &Result{OK: true, Result: map[string]any{
			"ok":         true,
			"op":         op,
			"data":       data,
			"error":      nil,
			"elapsed_ms": time.Now().UnixMilli() - started,
		}}
	})
}
