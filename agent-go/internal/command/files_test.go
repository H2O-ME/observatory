package command

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func callFiles(t *testing.T, op string, payload map[string]any, allowWrite bool) *Result {
	t.Helper()
	d := NewDispatcher(8)
	RegisterFiles(d, func() bool { return allowWrite })
	payload["op"] = op
	return d.Dispatch(&Command{ID: "f-" + op + "-" + t.Name(), Type: "files", Payload: payload})
}

func filesData(t *testing.T, res *Result) map[string]any {
	t.Helper()
	if !res.OK || res.Result == nil {
		t.Fatalf("files op 失败: %+v", res)
	}
	data, ok := res.Result["data"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 data: %+v", res.Result)
	}
	return data
}

func TestFilesWriteReadHashAndStat(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	content := []byte("hello observatory go files")
	res := callFiles(t, "write", map[string]any{
		"path": target, "data": base64.StdEncoding.EncodeToString(content), "truncate": true,
	}, true)
	data := filesData(t, res)
	if data["written"] != len(content) || data["size"] != int64(len(content)) {
		t.Fatalf("write 返回异常: %+v", data)
	}

	read := filesData(t, callFiles(t, "read", map[string]any{"path": target, "offset": 0, "length": 5}, true))
	if read["eof"].(bool) || read["length"].(int) != 5 {
		t.Fatalf("分片读取异常: %+v", read)
	}
	raw, _ := base64.StdEncoding.DecodeString(read["data"].(string))
	if string(raw) != "hello" {
		t.Fatalf("读取内容不对: %q", raw)
	}
	tail := filesData(t, callFiles(t, "read", map[string]any{"path": target, "offset": 5, "length": 1024}, true))
	tailRaw, _ := base64.StdEncoding.DecodeString(tail["data"].(string))
	if string(tailRaw) != " observatory go files" || !tail["eof"].(bool) {
		t.Fatalf("尾部读取异常: %+v", tail)
	}

	sum := sha256.Sum256(content)
	hash := filesData(t, callFiles(t, "hash", map[string]any{"path": target}, true))
	if hash["sha256"] != hex.EncodeToString(sum[:]) || hash["algorithm"] != "sha256" {
		t.Fatalf("hash 不对: %+v", hash)
	}

	stat := filesData(t, callFiles(t, "stat", map[string]any{"path": target}, true))
	if stat["is_dir"].(bool) || stat["size"] != int64(len(content)) || stat["name"] != "a.txt" {
		t.Fatalf("stat 异常: %+v", stat)
	}
	if _, ok := stat["created_ms"]; !ok {
		t.Fatalf("stat 缺少 created_ms: %+v", stat)
	}
}

func TestFilesChunkAppendAndTruncateAndSparseGuard(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "chunk.bin")
	filesData(t, callFiles(t, "write", map[string]any{
		"path": target, "offset": 0, "data": base64.StdEncoding.EncodeToString([]byte("abc")), "truncate": true,
	}, true))
	filesData(t, callFiles(t, "write", map[string]any{
		"path": target, "offset": 3, "data": base64.StdEncoding.EncodeToString([]byte("def")),
	}, true))
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "abcdef" {
		t.Fatalf("续写结果 %q err=%v", got, err)
	}
	// offset > 0 且文件不存在 → 拒绝。
	res := callFiles(t, "write", map[string]any{
		"path": filepath.Join(dir, "missing.bin"), "offset": 5,
		"data": base64.StdEncoding.EncodeToString([]byte("x")),
	}, true)
	if res.OK {
		t.Fatalf("offset>0 续写缺失文件应失败: %+v", res)
	}
	// 稀疏文件防护。
	res = callFiles(t, "write", map[string]any{
		"path": target, "offset": MaxWriteSpanBytes + 100,
		"data": base64.StdEncoding.EncodeToString([]byte("x")),
	}, true)
	if res.OK || !strings.Contains(res.Error, "稀疏文件防护") {
		t.Fatalf("超跨度写入应被拒: %+v", res)
	}
	// file_write_enabled=false 拒绝写。
	res = callFiles(t, "write", map[string]any{
		"path": target, "data": base64.StdEncoding.EncodeToString([]byte("x")), "truncate": true,
	}, false)
	if res.OK || res.ErrorCode != ERROR_BAD_REQUEST {
		t.Fatalf("写禁用时应 BAD_REQUEST: %+v", res)
	}
	// truncate=true 同样不能靠超大 offset 制造稀疏洞。
	sparse := filepath.Join(dir, "trunc-sparse.bin")
	res = callFiles(t, "write", map[string]any{
		"path": sparse, "offset": MaxWriteSpanBytes + 1,
		"data": base64.StdEncoding.EncodeToString([]byte("x")), "truncate": true,
	}, true)
	if res.OK || !strings.Contains(res.Error, "truncate") {
		t.Fatalf("truncate 超大 offset 应被拒: %+v", res)
	}
	if _, err := os.Stat(sparse); !os.IsNotExist(err) {
		t.Fatalf("被拒的写入不应创建文件: %v", err)
	}
}

func TestFilesJunctionDeleteOnlyRemovesLinkAndSearchSkipsIt(t *testing.T) {
	root := t.TempDir()
	targetDir := t.TempDir()
	outside := filepath.Join(targetDir, "inside.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, targetDir).CombinedOutput(); err != nil {
		t.Skipf("当前环境无法创建 junction: %v (%s)", err, out)
	}
	defer func() { _ = os.Remove(link) }()

	// search 递归不得穿过 junction（否则环形链接会无限递归，且越界列出目标）。
	found := filesData(t, callFiles(t, "search", map[string]any{
		"path": root, "pattern": "inside", "recursive": true,
	}, true))
	if entries, _ := found["entries"].([]map[string]any); len(entries) != 0 {
		t.Fatalf("search 不应进入 junction 目标: %+v", entries)
	}

	// delete recursive=true 只删 junction 链接本身，目标目录内容必须原样保留。
	filesData(t, callFiles(t, "delete", map[string]any{"path": link, "recursive": true}, true))
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("junction 目标内容被误删: %v", err)
	}
	if _, err := os.Lstat(link); err == nil {
		t.Fatal("junction 链接应已删除")
	}
}

func TestFilesListMkdirSearchRenameCopyMoveDelete(t *testing.T) {
	root := t.TempDir()
	filesData(t, callFiles(t, "mkdir", map[string]any{"path": filepath.Join(root, "sub", "deep")}, true))
	// mkdir 已存在 → 失败。
	if res := callFiles(t, "mkdir", map[string]any{"path": filepath.Join(root, "sub")}, true); res.OK {
		t.Fatalf("已存在目录 mkdir 应失败: %+v", res)
	}
	filesData(t, callFiles(t, "write", map[string]any{
		"path": filepath.Join(root, "b.log"), "data": base64.StdEncoding.EncodeToString([]byte("log")), "truncate": true,
	}, true))
	filesData(t, callFiles(t, "write", map[string]any{
		"path": filepath.Join(root, "sub", "a.txt"), "data": base64.StdEncoding.EncodeToString([]byte("txt")), "truncate": true,
	}, true))

	list := filesData(t, callFiles(t, "list", map[string]any{"path": root}, true))
	entries := list["entries"].([]map[string]any)
	if len(entries) != 2 || entries[0]["name"] != "sub" || !entries[0]["is_dir"].(bool) || entries[1]["name"] != "b.log" {
		t.Fatalf("list 排序/内容不对: %+v", entries)
	}

	search := filesData(t, callFiles(t, "search", map[string]any{"path": root, "pattern": "*.txt", "recursive": true}, true))
	found := search["entries"].([]map[string]any)
	if len(found) != 1 || found[0]["name"] != "a.txt" {
		t.Fatalf("search 结果不对: %+v", found)
	}

	// rename / copy / move
	filesData(t, callFiles(t, "rename", map[string]any{"path": filepath.Join(root, "b.log"), "target": "c.log"}, true))
	filesData(t, callFiles(t, "copy", map[string]any{"path": filepath.Join(root, "c.log"), "target": filepath.Join(root, "sub", "c-copy.log")}, true))
	filesData(t, callFiles(t, "move", map[string]any{"path": filepath.Join(root, "sub", "c-copy.log"), "target": "c-moved.log"}, true))
	if _, err := os.Stat(filepath.Join(root, "sub", "c-moved.log")); err != nil {
		t.Fatalf("move 目标未出现: %v", err)
	}

	// 非空目录非递归删除失败；递归成功。
	if res := callFiles(t, "delete", map[string]any{"path": filepath.Join(root, "sub")}, true); res.OK {
		t.Fatalf("非空目录非递归删除应失败")
	}
	filesData(t, callFiles(t, "delete", map[string]any{"path": filepath.Join(root, "sub"), "recursive": true}, true))
	if _, err := os.Stat(filepath.Join(root, "sub")); !os.IsNotExist(err) {
		t.Fatalf("递归删除后目录仍存在: %v", err)
	}
}

func TestFilesDrivesAndUnsupportedOp(t *testing.T) {
	drives := filesData(t, callFiles(t, "drives", map[string]any{}, true))
	items, _ := drives["drives"].([]map[string]any)
	if len(items) == 0 {
		t.Fatalf("应至少枚举到一个驱动器: %+v", drives)
	}
	for _, item := range items {
		if p, _ := item["path"].(string); !strings.HasSuffix(p, ":\\") {
			t.Fatalf("驱动器 path 形态异常: %+v", item)
		}
	}
	if res := callFiles(t, "nope", map[string]any{}, true); res.OK || res.ErrorCode != ERROR_BAD_REQUEST {
		t.Fatalf("未知 op 应 BAD_REQUEST: %+v", res)
	}
	// 缺少 data 字段。
	if res := callFiles(t, "write", map[string]any{"path": filepath.Join(t.TempDir(), "x")}, true); res.OK {
		t.Fatalf("缺 data 应失败: %+v", res)
	}
}

func TestExpandPathVarsOnlyExpandsPercentVars(t *testing.T) {
	t.Setenv("OBS_TEST_VAR", "expanded")
	got := expandPathVars(`C:\C$\$OBS_TEST_VAR\%OBS_TEST_VAR%\tail`)
	want := `C:\C$\$OBS_TEST_VAR\expanded\tail`
	if got != want {
		t.Fatalf("expandPathVars 只应展开 %%VAR%%: got %q want %q", got, want)
	}
	// 未知 %VAR% 保持原样。
	if got := expandPathVars(`%OBS_UNKNOWN_VAR_XYZ%\x`); got != `%OBS_UNKNOWN_VAR_XYZ%\x` {
		t.Fatalf("未知变量应保持原样: %q", got)
	}
}

func TestFilesCopyFileIntoExistingDir(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src.txt")
	if err := os.WriteFile(src, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(root, "dest")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filesData(t, callFiles(t, "copy", map[string]any{"path": src, "target": destDir}, true))
	if data["target"] != destDir {
		t.Fatalf("copy 返回 target 应对齐 Python（解析后的 destination）: %+v", data)
	}
	raw, err := os.ReadFile(filepath.Join(destDir, "src.txt"))
	if err != nil || string(raw) != "payload" {
		t.Fatalf("文件未复制到目标目录下同名文件: raw=%q err=%v", raw, err)
	}
}

func TestFilesMoveIntoExistingDirAndRejectsOverwrite(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "m.txt")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(root, "dest")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filesData(t, callFiles(t, "move", map[string]any{"path": src, "target": destDir}, true))
	if data["target"] != destDir {
		t.Fatalf("move 返回 target 应对齐 Python（解析后的 destination）: %+v", data)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("move 后源文件应消失: %v", err)
	}
	moved := filepath.Join(destDir, "m.txt")
	if raw, err := os.ReadFile(moved); err != nil || string(raw) != "new" {
		t.Fatalf("文件未移动到目标目录下: raw=%q err=%v", raw, err)
	}
	// realDst 已存在：明确报错且不覆盖既有文件。
	src2 := filepath.Join(root, "m2.txt")
	if err := os.WriteFile(src2, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(destDir, "m2.txt")
	if err := os.WriteFile(existing, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := callFiles(t, "move", map[string]any{"path": src2, "target": destDir}, true)
	if res.OK || !strings.Contains(res.Error, "已存在") {
		t.Fatalf("目标已存在应失败: %+v", res)
	}
	if raw, _ := os.ReadFile(existing); string(raw) != "keep" {
		t.Fatalf("既有目标被覆盖: %q", raw)
	}
	if _, err := os.Stat(src2); err != nil {
		t.Fatalf("失败时源文件应保留: %v", err)
	}
}

func TestFilesSearchFnmatchNegatedClass(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"xay.txt", "xby.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data := filesData(t, callFiles(t, "search", map[string]any{
		"path": root, "pattern": "x[!a]y", "recursive": false,
	}, true))
	entries, _ := data["entries"].([]map[string]any)
	if len(entries) != 1 || entries[0]["name"] != "xby.txt" {
		t.Fatalf("fnmatch 取反字符类应只匹配 xby.txt: %+v", entries)
	}
}

func TestFilesDeleteRecursiveDoesNotFollowNestedJunction(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "normal.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(nested, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outsideDir).CombinedOutput(); err != nil {
		t.Skipf("当前环境无法创建 junction: %v (%s)", err, out)
	}
	defer func() { _ = os.Remove(link) }()

	filesData(t, callFiles(t, "delete", map[string]any{"path": root, "recursive": true}, true))
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("递归删除不应跟随子目录 junction 删穿目标: %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("递归删除后根目录仍存在: %v", err)
	}
}

func TestFilesStatReadonlyUsesEffectiveWriteAccess(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ro.txt")
	if err := os.WriteFile(target, []byte("immutable"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o444); err != nil {
		t.Fatalf("设置只读失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o644) })

	stat := filesData(t, callFiles(t, "stat", map[string]any{"path": target}, true))
	if stat["readonly"] != true {
		t.Fatalf("只读文件 stat readonly 应为 true: %+v", stat)
	}
	if raw, err := os.ReadFile(target); err != nil || string(raw) != "immutable" {
		t.Fatalf("stat 不应修改文件内容: raw=%q err=%v", raw, err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	stat = filesData(t, callFiles(t, "stat", map[string]any{"path": target}, true))
	if stat["readonly"] != false {
		t.Fatalf("可写文件 stat readonly 应为 false: %+v", stat)
	}
}

func TestFileWriteLocksArePerNormalizedPath(t *testing.T) {
	a := fileWriteLockFor(`C:\Tmp\Dir\File.TXT`)
	b := fileWriteLockFor(`c:\tmp\dir\file.txt`)
	if a != b {
		t.Fatal("大小写/规范化后相同的路径应共享同一把写锁")
	}
	c := fileWriteLockFor(`C:\Tmp\Dir\other.txt`)
	if a == c {
		t.Fatal("不同路径应使用不同写锁")
	}
}
