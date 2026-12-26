package update

import (
	"path/filepath"
	"testing"
)

func TestExtractPayloadRejectsPythonPackage(t *testing.T) {
	cases := []map[string]string{
		{ExeName: "fake-exe", "_internal/base_library.zip": "py"},
		{ExeName: "fake-exe", "bundle/_internal/python312.dll": "py"},
		{ExeName: "fake-exe", "python311.dll": "py"},
		{ExeName: "fake-exe", "win32api.pyd": "py"},
	}
	for i, files := range cases {
		archive := makeZip(t, files)
		if _, err := ExtractPayload(archive, filepath.Join(t.TempDir(), "p"), 100, 1<<20); err == nil {
			t.Fatalf("case %d: 必须拒绝包含 Python 运行时的安装包", i)
		}
	}
}

func TestExtractPayloadAcceptsGoPackageWithMarker(t *testing.T) {
	archive := makeZip(t, map[string]string{
		ExeName:     "fake-go-exe",
		VersionFile: "0.3.54",
		"GOAGENT":   "observatory-goagent\n",
	})
	root, err := ExtractPayload(archive, filepath.Join(t.TempDir(), "p"), 100, 1<<20)
	if err != nil {
		t.Fatalf("Go 安装包不应被拒绝: %v", err)
	}
	if root == "" {
		t.Fatal("解压返回目录不能为空")
	}
}
