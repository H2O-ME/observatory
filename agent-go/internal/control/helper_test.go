package control

import (
	"bytes"
	"io"
	"testing"
	"time"
)

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type slowReader struct {
	ch     chan string
	buffer []byte
	closed chan struct{}
}

func newSlowReader() *slowReader {
	return &slowReader{ch: make(chan string, 8), closed: make(chan struct{})}
}

func (s *slowReader) Read(p []byte) (int, error) {
	for len(s.buffer) == 0 {
		select {
		case line, ok := <-s.ch:
			if !ok {
				return 0, io.EOF
			}
			s.buffer = []byte(line + "\n")
		case <-s.closed:
			return 0, io.EOF
		}
	}
	n := copy(p, s.buffer)
	s.buffer = s.buffer[n:]
	return n, nil
}

func TestRunHelperPadModeStopsOnEOF(t *testing.T) {
	reader := newSlowReader()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- RunHelper(HelperOptions{FPS: 8, Quality: 40, MaxWidth: 1024, Video: false, LeaseMS: 60000}, reader, io.Discard, stderr)
	}()
	reader.ch <- `{"kind":"nope"}`
	select {
	case err := <-done:
		t.Fatalf("helper 不应在 stdin 关闭前退出: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(reader.ch)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stdin EOF 后 helper 应正常退出: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stdin EOF 后 helper 未退出")
	}
}

func TestRunHelperStopsOnLeaseExpiry(t *testing.T) {
	reader := newSlowReader()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- RunHelper(HelperOptions{FPS: 8, Quality: 40, MaxWidth: 1024, Video: false, LeaseMS: 120}, reader, io.Discard, stderr)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("租约到期退出应为 nil: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("租约到期后 helper 未退出")
	}
	close(reader.ch)
}
