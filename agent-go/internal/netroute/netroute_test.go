package netroute

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestExtractECHFromSVCB(t *testing.T) {
	raw := []byte{0x00, 0x06, 0xfe, 0x0d, 0x01, 0x02}
	enc := base64.StdEncoding.EncodeToString(raw)
	cases := []struct {
		in   string
		want string
	}{
		{`1 . alpn="h3,h2" ech="` + enc + `" ipv4hint="1.1.1.1"`, string(raw)},
		{"1 . ech=" + enc + " alpn=h2", string(raw)},
		{`1 . alpn="h3,h2"`, ""},
		{`ech=""`, ""},
	}
	for _, tc := range cases {
		got := ExtractECHFromSVCB(tc.in)
		if string(got) != tc.want {
			t.Fatalf("ExtractECHFromSVCB(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDefaultsAndParse(t *testing.T) {
	if NormalizeECHMode("bogus") != ECHModeAuto || NormalizeECHMode("OFF") != ECHModeOff {
		t.Fatal("ECH mode default must be auto")
	}
	if got := ParseList("a.example, b.example;a.example"); strings.Join(got, ",") != "a.example,b.example" {
		t.Fatalf("ParseList=%v", got)
	}
	ips := orderCandidates([]string{"1.1.1.1", "2.2.2.2", "3.3.3.3"}, []string{"3.3.3.3"})
	if strings.Join(ips, ",") != "3.3.3.3,1.1.1.1,2.2.2.2" {
		t.Fatalf("orderCandidates 不应丢弃后备 IP: %v", ips)
	}
}
