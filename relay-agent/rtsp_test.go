package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func buildRTP(seq uint16, ts uint32, pt uint8, marker bool, payload []byte) []byte {
	b := make([]byte, 12, 12+len(payload))
	b[0] = 0x80 // V=2, no P/X/CC
	b[1] = pt
	if marker {
		b[1] |= 0x80
	}
	binary.BigEndian.PutUint16(b[2:4], seq)
	binary.BigEndian.PutUint32(b[4:8], ts)
	b = append(b, payload...)
	return b
}

func TestParseSDP(t *testing.T) {
	sdp := "v=0\r\n" +
		"o=- 0 0 IN IP4 172.16.3.2\r\n" +
		"s=Stream\r\n" +
		"a=control:rtsp://172.16.3.2/Streaming/Channels/101\r\n" +
		"m=video 0 RTP/AVP 96\r\n" +
		"a=rtpmap:96 H264/90000\r\n" +
		"a=fmtp:96 packetization-mode=1;profile-level-id=640028;sprop-parameter-sets=Z2QAKKzZQFAFuhAAAAMAIAAAMAo,aOvNshA=\r\n" +
		"a=control:trackID=1\r\n" +
		"m=audio 0 RTP/AVP 8\r\n" +
		"a=rtpmap:8 PCMA/8000\r\n" +
		"a=control:trackID=2\r\n"
	info := parseSDP(sdp)
	if info.videoIdx != 0 || info.audioIdx != 1 || len(info.tracks) != 2 {
		t.Fatalf("unexpected track indices: %+v", info)
	}
	v := info.tracks[0]
	if v.pt != 96 || v.encoding != "H264" || v.clockRate != 90000 || v.control != "trackID=1" || !strings.Contains(v.fmtp, "packetization-mode=1") {
		t.Fatalf("bad video track: %+v", v)
	}
	a := info.tracks[1]
	if a.pt != 8 || a.encoding != "PCMA" || a.audioTag != audioCodecAlaw || a.clockRate != 8000 {
		t.Fatalf("bad audio track: %+v", a)
	}

	u := resolveRTSPURL("rtsp://172.16.3.2:554/Streaming/Channels/101?token=abc", "trackID=1")
	if u != "rtsp://172.16.3.2:554/Streaming/Channels/trackID=1?token=abc" && u != "rtsp://172.16.3.2:554/Streaming/Channels/trackID=1" {
		t.Fatalf("unexpected resolved control URL: %s", u)
	}
	u2 := resolveRTSPURL("rtsp://h/live/0", "rtsp://other:554/abs")
	if u2 != "rtsp://other:554/abs" {
		t.Fatalf("absolute control URL not kept: %s", u2)
	}

	// Dynamic audio payload types via rtpmap.
	sdp2 := "m=audio 0 RTP/AVP 0 97 8\n" +
		"a=rtpmap:97 MP4A-LATM/16000\n"
	info2 := parseSDP(sdp2)
	// First m= line only makes one track; verify PCMU dynamic mapping via explicit rtpmap.
	sdp3 := "m=audio 0 RTP/AVP 97\n" +
		"a=rtpmap:97 PCMU/8000\n" +
		"m=audio 0 RTP/AVP 0\n"
	info3 := parseSDP(sdp3)
	if info3.tracks[0].audioTag != audioCodecUlaw || info3.tracks[1].audioTag != audioCodecUlaw {
		t.Fatalf("PCMU tags wrong: %+v", info3.tracks)
	}
	_ = info2
}

func TestRTPDepayloaderSingleSTAPAandFUA(t *testing.T) {
	d := newH264Depayloader()

	// Single NALU SPS (type 7) -> not marker -> buffered, no flush yet.
	out, done := d.PushSeq(1, false, []byte{0x67, 0x42, 0x00, 0x1e})
	if len(out) != 0 || done {
		t.Fatalf("expected buffered SPS, got %x", out)
	}
	// STAP-A with SPS-like + PPS (type 8): two NALUs 0x67,0xAA and 0x68,0xBB,0xCC
	stap := []byte{24, 0, 2, 0x67, 0xAA, 0, 3, 0x68, 0xBB, 0xCC}
	out, done = d.PushSeq(2, false, stap)
	if len(out) != 0 || done {
		t.Fatalf("expected buffered STAP-A, got %x", out)
	}

	// FU-A of IDR NALU type 5 (nalHeader 0x65), indicator 0x7C, 3 fragments
	fuInd := byte(0x7C)
	out, _ = d.PushSeq(3, false, append([]byte{fuInd, 0x80 | 0x05}, []byte("AAA")...))   // start
	out, _ = d.PushSeq(4, false, append([]byte{fuInd, 0x05}, []byte("BBB")...))          // middle (marker false)
	out, done = d.PushSeq(5, true, append([]byte{fuInd, 0x40 | 0x05}, []byte("CCC")...)) // end marker
	if !done {
		t.Fatal("expected picture flush on FU-A end with marker")
	}
	wantNAL := []byte{0x65, 'A', 'A', 'A', 'B', 'B', 'B', 'C', 'C', 'C'}
	want := append(append(append(append([]byte{}, annexBStartCode...), []byte{0x67, 0x42, 0x00, 0x1e}...), annexBStartCode...), []byte{0x67, 0xAA}...)
	_ = want
	// Check all 4 expected NALUs appear with start codes in sequence.
	idx := bytes.Index(out, append(annexBStartCode, 0x67, 0x42, 0x00, 0x1e))
	if idx != 0 {
		t.Fatalf("SPS start code missing: %x", out)
	}
	ppsStap := append(annexBStartCode, 0x67, 0xAA)
	if !bytes.Contains(out, ppsStap) {
		t.Fatalf("first STAP-A NAL missing: %x", out)
	}
	idrFull := append(annexBStartCode, wantNAL...)
	if !bytes.Contains(out, idrFull) {
		t.Fatalf("reassembled FU-A IDR NALU not found in %x (want subsequence %x)", out, idrFull)
	}
	// Count start codes: SPS(1) + STAP-A(2) + IDR(1) = 4
	cnt := 0
	for i := 0; i+4 <= len(out); i++ {
		if bytes.Equal(out[i:i+4], annexBStartCode) {
			cnt++
			i += 3
		}
	}
	if cnt != 4 {
		t.Fatalf("expected 4 NALUs, found %d start codes in %x", cnt, out)
	}

	// Lost FU-A middle fragment -> incomplete FU dropped.
	d2 := newH264Depayloader()
	d2.PushSeq(10, false, []byte{0x7C, 0x85, 1, 2})
	out, _ = d2.PushSeq(12, true, []byte{0x7C, 0x45, 5, 6}) // seq jumped 10->12
	if len(out) != 0 {
		t.Fatalf("incomplete FU-A with seq gap must be discarded, got %x", out)
	}

	// RTP header with CSRC + extension + padding
	pkt := make([]byte, 0, 32)
	pkt = append(pkt, 0x81|0x10|0x20) // V=2, P=1, X=1, CC=1
	pkt = append(pkt, 0x80|96)        // marker + PT 96
	pkt = binary.BigEndian.AppendUint16(pkt, 7)
	pkt = binary.BigEndian.AppendUint32(pkt, 12345)
	pkt = binary.BigEndian.AppendUint32(pkt, 0x11223344)              // SSRC
	pkt = binary.BigEndian.AppendUint32(pkt, 0xCAFE0001)              // 1 CSRC
	pkt = append(pkt, 0xBE, 0xDE, 0x00, 0x01, 0xAA, 0xBB, 0xCC, 0xDD) // ext header + 4B ext
	payloadWant := []byte{0x65, 9, 9, 9}
	pkt = append(pkt, payloadWant...)
	pkt = append(pkt, 0, 0, 0, 4) // 4 bytes padding, last byte = pad count
	h, ok := parseRTPHeader(pkt)
	if !ok || !h.Marker || h.PT != 96 || h.Seq != 7 || !bytes.Equal(h.Payload, payloadWant) {
		t.Fatalf("parseRTPHeader ext/padding failed: %+v %x ok=%v", h, h.Payload, ok)
	}

	// splitAnnexBChunks splits on NALU boundaries
	bigNAL1 := append(append([]byte{}, annexBStartCode...), bytes.Repeat([]byte{1}, 300)...)
	bigNAL2 := append(append([]byte{}, annexBStartCode...), bytes.Repeat([]byte{2}, 300)...)
	chunks := splitAnnexBChunks(append(append([]byte{}, bigNAL1...), bigNAL2...), 350)
	if len(chunks) != 2 || !bytes.Equal(chunks[0], bigNAL1) || !bytes.Equal(chunks[1], bigNAL2) {
		t.Fatalf("splitAnnexBChunks split mid-NAL: lens=%d", len(chunks))
	}
}

func TestReadInterleavedFrameAndRTSPResponse(t *testing.T) {
	// 2-byte BE length framing, two frames back-to-back plus an RTSP response with Content-Length body.
	f1 := []byte{0x80, 96, 0, 1}
	f2 := bytes.Repeat([]byte{0xAA}, 300)
	raw := []byte{'$', 0, 0, byte(len(f1))}
	raw = append(raw, f1...)
	raw = append(raw, '$', 2, byte(len(f2)>>8), byte(len(f2)))
	raw = append(raw, f2...)
	raw = append(raw, []byte("RTSP/1.0 200 OK\r\nCSeq: 9\r\nContent-Length: 13\r\n\r\nhello sdp 123")...)

	br := bufio.NewReader(bytes.NewReader(raw))
	got1, err := readInterleavedFrame(br)
	if err != nil || got1.channel != 0 || !bytes.Equal(got1.data, f1) {
		t.Fatalf("frame1 parse failed: %v %v", err, got1)
	}
	got2, err := readInterleavedFrame(br)
	if err != nil || got2.channel != 2 || !bytes.Equal(got2.data, f2) {
		t.Fatalf("frame2 parse failed: %v", err)
	}
	resp, err := readRTSPMessage(br)
	if err != nil || resp.status != 200 || resp.headers["cseq"] != "9" || string(resp.body) != "hello sdp 123" {
		t.Fatalf("rtsp response parse failed: %+v body=%q err=%v", resp, resp.body, err)
	}
}

// fakeRTSPServer is a minimal in-memory RTSP-over-TCP server for tests.
type fakeRTSPServer struct {
	ln          net.Listener
	mode        string // "h264" or "alaw"
	interleave  byte   // server-chosen starting interleaved channel (override)
	closeAfter  bool   // close TCP right after sending RTP frames (triggers reconnect/end)
	mu          sync.Mutex
	methods     []string
	connections int
}

func startFakeRTSP(t *testing.T, mode string, interleave byte, closeAfter bool) *fakeRTSPServer {
	s := &fakeRTSPServer{mode: mode, interleave: interleave, closeAfter: closeAfter}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake rtsp: %v", err)
	}
	s.ln = ln
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.connections++
			s.mu.Unlock()
			go s.serveConn(c)
		}
	}()
	return s
}

func (s *fakeRTSPServer) addr() string { return s.ln.Addr().String() }

func (s *fakeRTSPServer) serveConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	ch := s.interleave
	videoPT := byte(96)
	audioPT := byte(8)
	sdp := "v=0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=control:trackID=1\r\n" +
		"m=audio 0 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\na=control:trackID=2\r\n"

	for {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		parts := strings.Fields(strings.TrimSpace(line))
		if len(parts) < 2 {
			return
		}
		method := parts[0]
		headers := map[string]string{}
		for {
			h, err := br.ReadString('\n')
			if err != nil {
				return
			}
			h = strings.TrimSpace(h)
			if h == "" {
				break
			}
			if i := strings.IndexByte(h, ':'); i > 0 {
				headers[strings.ToLower(h[:i])] = strings.TrimSpace(h[i+1:])
			}
		}
		s.mu.Lock()
		s.methods = append(s.methods, method)
		s.mu.Unlock()
		cseq := headers["cseq"]
		switch method {
		case "OPTIONS":
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nPublic: OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN\r\n\r\n", cseq)
		case "DESCRIBE":
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", cseq, len(sdp), sdp)
		case "SETUP":
			// Deliberately override interleaved channel requested by client.
			respTr := fmt.Sprintf("RTP/AVP/TCP;unicast;interleaved=%d-%d", ch, ch+1)
			if strings.Contains(headers["transport"], fmt.Sprintf("interleaved=%d", ch+2)) {
				respTr = fmt.Sprintf("RTP/AVP/TCP;unicast;interleaved=%d-%d", ch+2, ch+3)
			}
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: fakeSession123;timeout=60\r\nTransport: %s\r\n\r\n", cseq, respTr)
		case "PLAY":
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: fakeSession123\r\n\r\n", cseq)
			if s.mode == "alaw" {
				// Audio channel is ch+2 (since video was SETUP only in audio mode? No:
				// audio mode SETUPs audio first, so server assigned ch; scan response transport
				// fallback: audio SETUP asked for ch..ch+1 on fresh session).
				for seq := uint16(1); seq <= 25; seq++ {
					pkt := buildRTP(seq, uint32(seq)*160, audioPT, seq%5 == 0, bytes.Repeat([]byte{0xD5}, 80))
					frame := append([]byte{'$', ch, byte(len(pkt) >> 8), byte(len(pkt))}, pkt...)
					if _, err := c.Write(frame); err != nil {
						return
					}
				}
				// Flush marker batch for tail bytes
				extra := buildRTP(99, 99999, audioPT, true, []byte{0xD5, 0xD5})
				_, _ = c.Write(append([]byte{'$', ch, 0, byte(len(extra))}, extra...))
			} else {
				// SPS+PPS STAP-A then IDR via FU-A (marker on end packet), plus stray RTCP on ch+1
				sdpFrame := []byte{24, 0, 3, 0x67, 0x64, 0x1E, 0, 2, 0x68, 0xEE}
				sendInterleaved(c, ch, buildRTP(1, 1000, videoPT, false, sdpFrame))
				// Non-track RTCP packet on ch+1 must be ignored cleanly.
				sendInterleaved(c, ch+1, []byte{0x80, 200, 0, 6, 0, 0, 0, 0, 0, 0, 0, 0})
				fuInd := byte(0x7C)
				sendInterleaved(c, ch, buildRTP(2, 1000, videoPT, false, append([]byte{fuInd, 0x80 | 0x05}, []byte("PAYLOAD_")...)))
				sendInterleaved(c, ch, buildRTP(3, 1000, videoPT, false, append([]byte{fuInd, 0x05}, []byte("PART2")...)))
				sendInterleaved(c, ch, buildRTP(4, 1000, videoPT, true, append([]byte{fuInd, 0x40 | 0x05}, []byte("END")...)))
			}
			if s.closeAfter {
				time.Sleep(30 * time.Millisecond)
				return
			}
			// Hold connection open (simulates continuous stream silence <25s); loop handles OPTIONS keepalive.
		case "TEARDOWN":
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", cseq)
			return
		default:
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", cseq)
		}
	}
}

func sendInterleaved(c net.Conn, ch byte, pkt []byte) {
	hdr := []byte{'$', ch, byte(len(pkt) >> 8), byte(len(pkt))}
	_, _ = c.Write(append(hdr, pkt...))
}

func TestRunRTSPOnceProducesKind10AnnexB(t *testing.T) {
	srv := startFakeRTSP(t, "h264", 4, true) // server overrides interleaved to ch=4
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	app := newRelayApp(&config{RelayURL: "wss://example.com/x", Lanes: 1})
	k := streamKey{cid: testCID(1000001), mode: "mp4", quality: "low"}
	s := &schoolStream{key: k, ctx: ctx, done: make(chan struct{})}

	type outFrame struct {
		kind byte
		data []byte
	}
	var frames []outFrame
	_, err := app.runRTSPOnce(ctx, s, "rtsp://"+srv.addr()+"/Streaming/Channels/101?token=t1", 2, func(kind byte, payload []byte) {
		frames = append(frames, outFrame{kind, payload})
	})
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("runRTSPOnce returned unexpected error: %v", err)
	}
	if len(frames) == 0 {
		t.Fatal("expected kind=10 frames from fake RTSP server")
	}
	var joined []byte
	for _, f := range frames {
		if f.kind != 10 {
			t.Fatalf("expected kind=10 for mp4 raw stream, got %d", f.kind)
		}
		joined = append(joined, f.data...)
	}
	if !bytes.Contains(joined, append(annexBStartCode, 0x67, 0x64, 0x1E)) ||
		!bytes.Contains(joined, append(annexBStartCode, 0x65, 'P', 'A', 'Y', 'L', 'O', 'A', 'D', '_', 'P', 'A', 'R', 'T', '2', 'E', 'N', 'D')) {
		t.Fatalf("unexpected Annex-B output: %x", joined)
	}

	// mjpeg mode must ALSO emit kind=10 H264 Annex-B (server-side transcode).
	kMJ := streamKey{cid: testCID(1000001), mode: "mjpeg", quality: "hd"}
	sMJ := &schoolStream{key: kMJ, ctx: ctx, done: make(chan struct{})}
	var mjKinds []byte
	_, err = app.runRTSPOnce(ctx, sMJ, "rtsp://"+srv.addr()+"/Streaming/Channels/101", 1, func(kind byte, payload []byte) {
		mjKinds = append(mjKinds, kind)
	})
	if (err != nil && !errors.Is(err, io.EOF)) || len(mjKinds) == 0 {
		t.Fatalf("mjpeg runRTSPOnce failed: %v frames=%d", err, len(mjKinds))
	}
	for _, kk := range mjKinds {
		if kk != 10 {
			t.Fatalf("mjpeg mode must send kind=10, got %d", kk)
		}
	}
}

func TestRunRTSPOnceAudioProducesKind11WithCodecTag(t *testing.T) {
	srv := startFakeRTSP(t, "alaw", 6, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	app := newRelayApp(&config{RelayURL: "wss://example.com/x", Lanes: 1})
	k := streamKey{cid: testCID(1000002), mode: "audio", quality: "mid"}
	s := &schoolStream{key: k, ctx: ctx, done: make(chan struct{})}

	var payloads [][]byte
	_, err := app.runRTSPOnce(ctx, s, "rtsp://"+srv.addr()+"/live", 2, func(kind byte, payload []byte) {
		if kind != 11 {
			t.Errorf("expected kind=11 for audio, got %d", kind)
		}
		payloads = append(payloads, payload)
	})
	if (err != nil && !errors.Is(err, io.EOF)) || len(payloads) == 0 {
		t.Fatalf("audio runRTSPOnce failed: %v payloads=%d", err, len(payloads))
	}
	totalBytes := 0
	for _, p := range payloads {
		if len(p) < 2 || p[0] != audioCodecAlaw {
			t.Fatalf("bad audio payload header: %x", p[:minInt(len(p), 8)])
		}
		totalBytes += len(p) - 1
	}
	// 25 * 80 + 2 = 2002 alaw bytes total.
	if totalBytes != 25*80+2 {
		t.Fatalf("expected %d alaw bytes delivered, got %d", 25*80+2, totalBytes)
	}
}

func TestRunStreamEndToEndFakeRTSPAndEndFrameSemantics(t *testing.T) {
	rtspSrv := startFakeRTSP(t, "h264", 0, true)

	// DSS StartVideo mock recording streamType, returning LAN RTSP URL.
	var mu sync.Mutex
	stSeen := []int{}
	dssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/API/accounts/authorize":
			var ab map[string]any
			_ = json.NewDecoder(r.Body).Decode(&ab)
			if ab["randomKey"] != nil {
				_, _ = io.WriteString(w, `{"code":1000,"token":"tok-e2e","duration":30}`)
			} else {
				_, _ = io.WriteString(w, `{"code":1000,"randomKey":"rk","realm":"DSS"}`)
			}
		case "/admin/API/MTS/Video/StartVideo":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			st := 0
			if data, ok := body["data"].(map[string]any); ok {
				st = int(data["streamType"].(float64))
			}
			mu.Lock()
			stSeen = append(stSeen, st)
			mu.Unlock()
			if st == 2 {
				// Substream rejected -> client must fall back to streamType=1.
				_, _ = io.WriteString(w, `{"code":1010,"desc":"substream unsupported"}`)
				return
			}
			_, _ = io.WriteString(w, fmt.Sprintf(`{"code":1000,"data":{"url":%q,"token":"rtok"}}`, "rtsp://172.16.3.2:554/Streaming/Channels/101?token=abc"))
		default:
			_, _ = io.WriteString(w, `{"code":1000}`)
		}
	}))
	defer dssSrv.Close()

	cfg := &config{RelayURL: "wss://example.com/x", BaseURL: dssSrv.URL, Lanes: 1}
	app := newRelayApp(cfg)
	app.maxStreamRetries = 1 // server closes immediately after RTP -> runStream ends -> kind=5
	cl := newTestDSS(dssSrv.URL, accountCfg{Username: "u1", Password: "p1"}, dssSrv.Client().Transport)
	cl.rtspHost = rtspSrv.addr()
	app.clients["u1"] = cl

	laneCh := make(chan frameMsg, 64)
	app.peer.lanes[0] = laneCh

	k := streamKey{cid: testCID(1000009), mode: "mp4", quality: "mid"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &schoolStream{key: k, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	app.streams[k] = s

	doneRun := make(chan struct{})
	go func() {
		app.runStream(ctx, s)
		close(doneRun)
	}()

	// Collect until kind=5 (natural termination) or timeout.
	var sawKind10, sawKind5 bool
	timeout := time.After(6 * time.Second)
	for !(sawKind10 && sawKind5) {
		select {
		case m := <-laneCh:
			if len(m.data) >= 7 && m.data[0] == 0xD5 {
				if m.data[2] == 10 {
					sawKind10 = true
					if string(m.data[7:11]) != "mp4m" {
						// check mode field below
					}
					modeLen := int(m.data[6])
					if modeLen != len(k.mode) || string(m.data[7:7+modeLen]) != k.mode {
						t.Errorf("bad mode in frame header: %q", m.data[7:7+modeLen])
					}
					cidLen := int(m.data[4])<<8 | int(m.data[5])
					if string(m.data[7+modeLen:7+modeLen+cidLen]) != k.cid {
						t.Errorf("bad cid in frame header")
					}
				} else if m.data[2] == 5 {
					sawKind5 = true
				}
			}
		case <-timeout:
			cancel()
			t.Fatalf("timeout waiting for frames: kind10=%v kind5=%v", sawKind10, sawKind5)
		}
	}
	<-doneRun

	mu.Lock()
	gotST := append([]int(nil), stSeen...)
	mu.Unlock()
	// Substream (2) rejected on first attempt -> fallback streamType=1 succeeded.
	if len(gotST) == 0 || gotST[0] != 2 {
		t.Fatalf("expected mid quality to request sub streamType=2 first, got %v", gotST)
	}
	hasMain := false
	for _, st := range gotST {
		if st == 1 {
			hasMain = true
		}
	}
	if !hasMain {
		t.Fatalf("expected fallback to main streamType=1 after sub rejection, got %v", gotST)
	}
	if streamTypeForQuality("low") != 2 || streamTypeForQuality("mid") != 2 || streamTypeForQuality("hd") != 1 {
		t.Fatal("streamTypeForQuality mapping wrong")
	}
}

func TestCloudConfigFetchAndHotUpdateNoRace(t *testing.T) {
	var current atomic.Value // string (JSON body)
	current.Store(`{"relay_url":"wss://control.example.com/api/v1/dss-relay/ingest","base_url":"https://172.16.3.2","accounts":[{"username":"alice","password":"pw1","label":"F1"}],"lanes":4,"ttl_seconds":300}`)
	var badToken atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Token") != "secret-relay-tok" {
			badToken.Store(true)
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, current.Load().(string))
	}))
	defer srv.Close()

	cfg := &config{
		RelayURL: "wss://example.com/ingest", RelayToken: "secret-relay-tok",
		CloudConfigURL: srv.URL, BaseURL: "https://172.16.3.2", Lanes: 4,
	}
	app := newRelayApp(cfg)
	var rootCancel context.CancelFunc
	app.kaRootCtx, rootCancel = context.WithCancel(context.Background())
	defer rootCancel() // keepalive goroutines exit when test ends

	ctx := context.Background()
	cc, err := app.fetchCloudConfig(ctx)
	if err != nil {
		t.Fatalf("fetchCloudConfig failed: %v", err)
	}
	if badToken.Load() {
		t.Fatal("missing X-Relay-Token header on cloud config request")
	}
	if cc.TTLSeconds != 300 || cc.RelayURL == "" || cc.BaseURL != "https://172.16.3.2" || len(cc.Accounts) != 1 {
		t.Fatalf("cloud config fields mismatch: %+v", cc)
	}
	if clampTTL(5) != 5*time.Minute || clampTTL(1000) != 900*time.Second {
		t.Fatalf("clampTTL bounds wrong: %v %v", clampTTL(5), clampTTL(1000))
	}

	app.applyAccounts(cc.Accounts, cc.BaseURL)
	clAlice := app.getClient("alice")
	if clAlice == nil {
		t.Fatal("alice client missing after applyAccounts")
	}
	// Seed a cached token on alice: unchanged account must preserve client instance + token.
	clAlice.tok = "cached-token-keep"
	clAlice.tokUntil = time.Now().Add(30 * time.Minute)

	// Concurrent readers hammering every client map read path while hot updates churn.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				app.handleControl([]byte(`{"cmd":"hello"}`))
				_ = app.ownerClient(testCID(1000001))
				_ = app.candidateClients(testCID(1000001), nil)
				_ = app.clientsByLabel("F1")
				_ = app.clientsSnapshot()
			}
		}()
	}

	for round := 0; round < 20; round++ {
		body := fmt.Sprintf(`{"accounts":[{"username":"alice","password":"pw1","label":"F1"},{"username":"bob","password":"pw2","label":"F2"}],"ttl_seconds":300}`)
		if round%3 == 1 {
			// Bob removed (keep alice unchanged)
			body = `{"accounts":[{"username":"alice","password":"pw1","label":"F1"}],"ttl_seconds":300}`
		} else if round%3 == 2 {
			// Alice password changed -> replace alice client, keep nothing stale
			body = `{"accounts":[{"username":"alice","password":"pw9","label":"F1"}],"ttl_seconds":300}`
			app.applyAccounts(cc.Accounts[:0:0], cc.BaseURL) // empty must be ignored (never wipe!)
			app.applyAccounts([]accountCfg{
				{Username: "alice", Password: "pw9", Label: "F1"},
			}, cc.BaseURL)
			current.Store(body)
			continue
		}
		current.Store(body)
		cc2, err := app.fetchCloudConfig(ctx)
		if err != nil {
			t.Fatalf("fetch round %d: %v", round, err)
		}
		app.applyAccounts(cc2.Accounts, cc2.BaseURL)
	}
	close(stop)
	wg.Wait()

	// Empty account list never wipes existing accounts.
	app.applyAccounts(nil, "")
	if app.clientCount() == 0 {
		t.Fatal("empty accounts response wiped existing clients")
	}

	// Final state check: alice has pw1 (unchanged preserved client instance at end) or restored cleanly.
	app.applyAccounts([]accountCfg{{Username: "alice", Password: "pw1", Label: "F1"}}, "https://172.16.3.2")
	if app.clientCount() != 1 || app.getClient("bob") != nil {
		t.Fatalf("final account set mismatch: count=%d bob=%v", app.clientCount(), app.getClient("bob") != nil)
	}
}

func TestCloudConfigPreservesUnchangedClientToken(t *testing.T) {
	app := newRelayApp(&config{BaseURL: "https://172.16.3.2"})
	accts := []accountCfg{
		{Username: "u1", Password: "p1", Label: "A"},
		{Username: "u2", Password: "p2", Label: "B"},
	}
	app.applyAccounts(accts, "https://172.16.3.2")
	c1Before := app.getClient("u1")
	c1Before.tok = "keep-me"
	c1Before.tokUntil = time.Now().Add(time.Hour)

	// Same accounts in different order -> same client instances preserved.
	app.applyAccounts([]accountCfg{accts[1], accts[0]}, "https://172.16.3.2")
	if app.getClient("u1") != c1Before || app.getClient("u1").tok != "keep-me" {
		t.Fatal("unchanged account client instance/token was replaced")
	}
	// Password change replaces instance.
	app.applyAccounts([]accountCfg{accts[1], {Username: "u1", Password: "p1-new", Label: "A"}}, "https://172.16.3.2")
	if app.getClient("u1") == c1Before {
		t.Fatal("changed password must create a new client instance")
	}
}

func TestEnvConfigPriorityAndOwnersDefaultMemoryOnly(t *testing.T) {
	// Default: ownersPath() empty and saveOwners writes nothing.
	t.Setenv("OBS_RELAY_OWNERS_FILE", "")
	app := newRelayApp(&config{RelayURL: "wss://example.com/x", BaseURL: "https://172.16.3.2", Lanes: 4})
	if app.ownersPath() != "" {
		t.Fatalf("ownersPath must be empty by default, got %q", app.ownersPath())
	}
	app.cidOwner[testCID(1000001)] = "u1"
	app.saveOwners() // no-op, must not panic or write

	// Env config overrides file config when OBS_RELAY_URL present.
	t.Setenv("OBS_RELAY_URL", "wss://relay.example.com/api/v1/dss-relay/ingest")
	t.Setenv("OBS_RELAY_TOKEN", "tok-env")
	t.Setenv("OBS_RELAY_LANES", "99") // capped to 8
	t.Setenv("OBS_DSS_BASE_URL", "https://172.16.3.2")
	t.Setenv("RELAY_CONFIG", filepath.Join(t.TempDir(), "nonexistent.json"))
	c, src, err := loadConfig()
	if err != nil || src != "env" {
		t.Fatalf("loadConfig env failed: src=%s err=%v", src, err)
	}
	if c.Lanes != 8 || c.RelayToken != "tok-env" || c.BaseURL != "https://172.16.3.2" {
		t.Fatalf("env config fields wrong: %+v", c)
	}
	wantCloud := "https://relay.example.com/api/v1/dss-relay/config"
	if c.CloudConfigURL != wantCloud {
		t.Fatalf("derived cloud config URL = %q, want %q", c.CloudConfigURL, wantCloud)
	}

	// Without OBS_RELAY_URL and without file -> falls back to file error, caller uses env fallback.
	t.Setenv("OBS_RELAY_URL", "")
	if _, _, err := loadConfig(); err == nil {
		t.Fatal("expected missing relay-config.json error when OBS_RELAY_URL unset")
	}
}
