package dpapi

import (
	"bytes"
	"testing"
)

func TestProtectUnprotectRoundtrip(t *testing.T) {
	plain := []byte("https://example.test,https://b.example.test")
	blob, err := Protect(plain)
	if err != nil {
		t.Fatalf("Protect: %v", err)
	}
	got, err := Unprotect(blob)
	if err != nil {
		t.Fatalf("Unprotect: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("roundtrip mismatch: got %q want %q", got, plain)
	}
}
