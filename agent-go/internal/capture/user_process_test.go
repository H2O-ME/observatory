package capture

import (
	"bytes"
	"os"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestReadAllLimitedDrainsBeyondLimit(t *testing.T) {
	payload := bytes.Repeat([]byte("ab"), 2048)
	reader := bytes.NewReader(payload)
	got, err := readAllLimited(reader, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 100 {
		t.Fatalf("返回长度应为上限 100，实际 %d", len(got))
	}
	if reader.Len() != 0 {
		t.Fatalf("到达上限后应继续 drain 到 EOF，剩余 %d 字节", reader.Len())
	}
}

func TestUserProcessAbortStdinUnblocksBlockedWrite(t *testing.T) {
	sa := windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	var r, w windows.Handle
	if err := windows.CreatePipe(&r, &w, &sa, 0); err != nil {
		t.Fatal(err)
	}
	reader := os.NewFile(uintptr(r), "probe-r")
	defer reader.Close()
	writer := os.NewFile(uintptr(w), "probe-w")
	defer writer.Close()
	proc := &UserProcess{Stdin: writer, stdinHandle: w}

	writeDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := writer.Write(buf); err != nil {
				writeDone <- err
				return
			}
		}
	}()
	// 等管道写满、写协程确实阻塞后取消 I/O。
	time.Sleep(100 * time.Millisecond)
	proc.AbortStdin()
	select {
	case <-writeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("AbortStdin 未能解除阻塞的 stdin 写入")
	}
}
