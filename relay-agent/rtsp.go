package main

// Pure-stdlib RTSP over TCP (interleaved RTP) client and RTP depayloader.
// No ffmpeg, no subprocesses, no cgo: packets are forwarded as raw H.264
// Annex-B (kind=10) or raw audio (kind=11) for server-side packaging.

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	rtspDefaultTimeout  = 5 * time.Second
	rtspReadTimeout     = 25 * time.Second
	rtspKeepalivePeriod = 20 * time.Second
	rtspMaxBody         = 4 * 1024 * 1024

	audioCodecOther = 0 // s16le passthrough
	audioCodecAlaw  = 1
	audioCodecUlaw  = 2
	audioCodecAAC   = 3
)

type rtspTrack struct {
	media     string // video | audio
	pt        uint8
	encoding  string // H264, PCMA, PCMU, MP4A-LATM, ...
	clockRate int
	control   string
	fmtp      string
	audioTag  byte
}

type sdpInfo struct {
	sessionControl string
	tracks         []rtspTrack
	videoIdx       int // index into tracks, -1 if none
	audioIdx       int // index into tracks, -1 if none
}

// parseSDP extracts m= sections with rtpmap, control and fmtp attributes.
func parseSDP(sdp string) sdpInfo {
	info := sdpInfo{videoIdx: -1, audioIdx: -1}
	var cur *rtspTrack
	flush := func() {
		if cur == nil {
			return
		}
		if cur.clockRate == 0 {
			cur.clockRate = 90000
		}
		up := strings.ToUpper(cur.encoding)
		switch up {
		case "PCMA":
			cur.audioTag = audioCodecAlaw
			if cur.clockRate == 0 {
				cur.clockRate = 8000
			}
		case "PCMU":
			cur.audioTag = audioCodecUlaw
		case "MP4A-LATM", "MPEG4-GENERIC":
			cur.audioTag = audioCodecAAC
		default:
			cur.audioTag = audioCodecOther
		}
		idx := len(info.tracks)
		info.tracks = append(info.tracks, *cur)
		if cur.media == "video" && info.videoIdx < 0 {
			info.videoIdx = idx
		}
		if cur.media == "audio" && info.audioIdx < 0 {
			info.audioIdx = idx
		}
		cur = nil
	}

	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		switch {
		case strings.HasPrefix(line, "a=control:"):
			ctl := strings.TrimSpace(strings.TrimPrefix(line, "a=control:"))
			if cur != nil {
				cur.control = ctl
			} else {
				info.sessionControl = ctl
			}
		case strings.HasPrefix(line, "m="):
			flush()
			parts := strings.Fields(strings.TrimPrefix(line, "m="))
			if len(parts) < 4 {
				continue
			}
			media := strings.ToLower(parts[0])
			pt, err := strconv.Atoi(parts[3])
			if err != nil || pt < 0 || pt > 127 {
				continue
			}
			cur = &rtspTrack{media: media, pt: uint8(pt), clockRate: 90000}
			if media == "audio" && (uint8(pt) == 8 || uint8(pt) == 0) {
				// Static RTP payload types without explicit rtpmap.
				if uint8(pt) == 8 {
					cur.encoding, cur.clockRate, cur.audioTag = "PCMA", 8000, audioCodecAlaw
				} else {
					cur.encoding, cur.clockRate, cur.audioTag = "PCMU", 8000, audioCodecUlaw
				}
			}
		case strings.HasPrefix(line, "a=rtpmap:") && cur != nil:
			rest := strings.TrimSpace(strings.TrimPrefix(line, "a=rtpmap:"))
			fields := strings.Fields(rest)
			if len(fields) < 2 {
				continue
			}
			pt, err := strconv.Atoi(fields[0])
			if err != nil || uint8(pt) != cur.pt {
				continue
			}
			ep := strings.Split(fields[1], "/")
			cur.encoding = strings.ToUpper(ep[0])
			if len(ep) >= 2 {
				if cr, err := strconv.Atoi(ep[1]); err == nil && cr > 0 {
					cur.clockRate = cr
				}
			}
		case strings.HasPrefix(line, "a=fmtp:") && cur != nil:
			rest := strings.TrimSpace(strings.TrimPrefix(line, "a=fmtp:"))
			sp := strings.IndexByte(rest, ' ')
			if sp > 0 {
				if pt, err := strconv.Atoi(rest[:sp]); err == nil && uint8(pt) == cur.pt {
					cur.fmtp = strings.TrimSpace(rest[sp+1:])
				}
			}
		}
	}
	flush()
	return info
}

func resolveRTSPURL(base, control string) string {
	if control == "" {
		return base
	}
	if strings.HasPrefix(control, "rtsp://") {
		return control
	}
	bu, err := url.Parse(base)
	if err != nil {
		return base
	}
	if strings.HasPrefix(control, "*") {
		return base
	}
	cu, err := url.Parse(control)
	if err != nil {
		return base
	}
	return bu.ResolveReference(cu).String()
}

// rtspResponse is a parsed RTSP response message.
type rtspResponse struct {
	status  int
	headers map[string]string
	body    []byte
}

// interleavedFrame is a $-framed RTP/RTCP packet received inside the RTSP TCP stream.
type interleavedFrame struct {
	channel byte
	data    []byte
}

func readInterleavedFrame(br *bufio.Reader) (interleavedFrame, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return interleavedFrame{}, err
	}
	if hdr[0] != '$' {
		return interleavedFrame{}, fmt.Errorf("expected interleaved '$' frame, got 0x%02x", hdr[0])
	}
	n := int(binary.BigEndian.Uint16(hdr[2:4]))
	if n == 0 || n > 65535 {
		return interleavedFrame{}, fmt.Errorf("invalid interleaved payload size %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return interleavedFrame{}, err
	}
	return interleavedFrame{channel: hdr[1], data: buf}, nil
}

func readRTSPMessage(br *bufio.Reader) (*rtspResponse, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "RTSP/") {
		return nil, fmt.Errorf("invalid RTSP status line")
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("malformed RTSP status line")
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("invalid RTSP status code")
	}
	resp := &rtspResponse{status: code, headers: map[string]string{}}
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		h = strings.TrimRight(h, "\r\n")
		if h == "" {
			break
		}
		ci := strings.IndexByte(h, ':')
		if ci <= 0 {
			continue
		}
		resp.headers[strings.ToLower(strings.TrimSpace(h[:ci]))] = strings.TrimSpace(h[ci+1:])
	}
	clen := 0
	if v, ok := resp.headers["content-length"]; ok {
		clen, _ = strconv.Atoi(v)
	}
	if clen < 0 || clen > rtspMaxBody {
		return nil, fmt.Errorf("invalid RTSP Content-Length %d", clen)
	}
	if clen > 0 {
		resp.body = make([]byte, clen)
		if _, err := io.ReadFull(br, resp.body); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

type rtspSession struct {
	conn   net.Conn
	br     *bufio.Reader
	wmu    sync.Mutex
	cseq   int
	uri    string
	sessID string

	videoPT     uint8
	hasVideoPT  bool
	audioPT     uint8
	audioTag    byte
	hasAudioPT  bool
	trackChans  map[int]int // channel -> track index in sdp
	sdp         sdpInfo
	readTimeout time.Duration
	earlyFrames []interleavedFrame
}

// newRTSPSessionWithConn runs the RTSP handshake over an already-established TCP conn.
func newRTSPSessionWithConn(conn net.Conn, rawURL string) (*rtspSession, error) {
	s := &rtspSession{
		conn: conn, br: bufio.NewReaderSize(conn, 128*1024),
		uri: rawURL, cseq: 1, trackChans: map[int]int{},
		readTimeout: rtspReadTimeout,
	}
	if err := s.handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

func dialRTSPSession(ctx context.Context, rawURL string, timeout time.Duration) (*rtspSession, error) {
	if timeout <= 0 {
		timeout = rtspDefaultTimeout
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		// Never wrap url.Parse errors: they echo the raw URL which may contain ?token=.
		return nil, errors.New("invalid rtsp url")
	}
	host, port := u.Hostname(), u.Port()
	if host == "" {
		return nil, errors.New("rtsp url missing host")
	}
	if port == "" {
		port = "554"
	}
	d := &net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	return newRTSPSessionWithConn(conn, rawURL)
}

// request sends one RTSP request and reads messages until its CSeq response arrives,
// returning any interleaved RTP packets that arrived in between via onFrame.
func (s *rtspSession) request(ctx context.Context, method, uri string, headers map[string]string) (*rtspResponse, []interleavedFrame, error) {
	s.wmu.Lock()
	cseq := s.cseq
	s.cseq++
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s RTSP/1.0\r\nCSeq: %d\r\nUser-Agent: ObservatoryRelay/1.0\r\n", method, uri, cseq)
	if s.sessID != "" {
		fmt.Fprintf(&b, "Session: %s\r\n", s.sessID)
	}
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	_ = s.conn.SetWriteDeadline(time.Now().Add(rtspDefaultTimeout))
	_, werr := io.WriteString(s.conn, b.String())
	_ = s.conn.SetWriteDeadline(time.Time{})
	s.wmu.Unlock()
	if werr != nil {
		return nil, nil, werr
	}

	var pending []interleavedFrame
	deadline := time.Now().Add(rtspReadTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	for {
		_ = s.conn.SetReadDeadline(deadline)
		// Peek 1 byte to distinguish interleaved '$' frames from RTSP replies.
		peek, err := s.br.Peek(1)
		if err != nil {
			return nil, pending, err
		}
		if peek[0] == '$' {
			f, err := readInterleavedFrame(s.br)
			if err != nil {
				return nil, pending, err
			}
			pending = append(pending, f)
			continue
		}
		resp, err := readRTSPMessage(s.br)
		if err != nil {
			return nil, pending, err
		}
		rc := 0
		_, _ = fmt.Sscanf(resp.headers["cseq"], "%d", &rc)
		if rc != cseq {
			continue
		}
		return resp, pending, nil
	}
}

func (s *rtspSession) handshake() error {
	ctx := context.Background()
	resp, _, err := s.request(ctx, "OPTIONS", s.uri, nil)
	if err != nil {
		return fmt.Errorf("rtsp OPTIONS: %w", err)
	}
	if resp.status >= 300 {
		return fmt.Errorf("rtsp OPTIONS status %d", resp.status)
	}

	resp, _, err = s.request(ctx, "DESCRIBE", s.uri, map[string]string{"Accept": "application/sdp"})
	if err != nil {
		return fmt.Errorf("rtsp DESCRIBE: %w", err)
	}
	if resp.status != http.StatusOK {
		return fmt.Errorf("rtsp DESCRIBE status %d", resp.status)
	}
	s.sdp = parseSDP(string(resp.body))
	if s.sdp.videoIdx < 0 && s.sdp.audioIdx < 0 {
		return errors.New("rtsp SDP has no supported audio/video track")
	}

	// Track selection + SETUP + PLAY are done in setupAndPlay(mode).
	return nil
}

// setupAndPlay sets up the chosen tracks ("video", "audio", or "all") and PLAYs.
func (s *rtspSession) setupAndPlay(ctx context.Context, mode string) error {
	var selected []int
	if (mode == "mp4" || mode == "mjpeg") && s.sdp.videoIdx >= 0 {
		selected = append(selected, s.sdp.videoIdx)
	} else if mode == "audio" {
		if s.sdp.audioIdx >= 0 {
			selected = append(selected, s.sdp.audioIdx)
		} else if s.sdp.videoIdx >= 0 {
			selected = append(selected, s.sdp.videoIdx)
		}
	} else if s.sdp.videoIdx >= 0 {
		selected = append(selected, s.sdp.videoIdx)
	}
	if len(selected) == 0 {
		return errors.New("rtsp no matching track for mode")
	}

	nextCh := byte(0)
	for _, idx := range selected {
		tr := s.sdp.tracks[idx]
		ctlURI := resolveRTSPURL(s.uri, tr.control)
		if ctlURI == "" {
			ctlURI = resolveRTSPURL(s.uri, s.sdp.sessionControl)
		}
		transport := fmt.Sprintf("RTP/AVP/TCP;unicast;interleaved=%d-%d", nextCh, nextCh+1)
		resp, early, err := s.request(ctx, "SETUP", ctlURI, map[string]string{"Transport": transport})
		if err != nil {
			return fmt.Errorf("rtsp SETUP: %w", err)
		}
		s.earlyFrames = append(s.earlyFrames, early...)
		if resp.status >= 300 {
			return fmt.Errorf("rtsp SETUP status %d", resp.status)
		}
		if sid := resp.headers["session"]; sid != "" {
			// Strip optional ";timeout=..." parameter.
			s.sessID = strings.TrimSpace(strings.Split(sid, ";")[0])
		}
		actualCh := nextCh
		if trField := resp.headers["transport"]; trField != "" {
			for _, part := range strings.Split(trField, ";") {
				part = strings.TrimSpace(part)
				if strings.HasPrefix(strings.ToLower(part), "interleaved=") {
					v := strings.TrimSpace(part[len("interleaved="):])
					p := strings.Split(v, "-")
					if ch, err := strconv.Atoi(p[0]); err == nil && ch >= 0 && ch <= 255 {
						actualCh = byte(ch)
					}
				}
			}
		}
		s.trackChans[int(actualCh)] = idx
		nextCh += 2
		if tr.media == "video" && strings.EqualFold(tr.encoding, "H264") {
			s.videoPT, s.hasVideoPT = tr.pt, true
		} else if tr.media == "audio" {
			s.audioPT, s.audioTag, s.hasAudioPT = tr.pt, tr.audioTag, true
		}
	}

	playURI := s.uri
	if s.sdp.sessionControl != "" {
		playURI = resolveRTSPURL(s.uri, s.sdp.sessionControl)
	}
	resp, early, err := s.request(ctx, "PLAY", playURI, map[string]string{"Range": "npt=0.000-"})
	s.earlyFrames = append(s.earlyFrames, early...)
	if err != nil {
		return fmt.Errorf("rtsp PLAY: %w", err)
	}
	if resp.status >= 300 {
		return fmt.Errorf("rtsp PLAY status %d", resp.status)
	}
	return nil
}

func (s *rtspSession) close() {
	if s.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	_, _, _ = s.request(ctx, "TEARDOWN", s.uri, nil)
	cancel()
	_ = s.conn.Close()
}

// run pumps interleaved RTP from the RTSP socket into the mode-appropriate
// Annex-B / audio callbacks. Blocks on socket reads with 25s read deadline and
// sends an RTSP OPTIONS keepalive every 20s on the same loop (non-blocking peek
// style via short read deadlines is avoided: keepalive runs in a separate ticker
// goroutine with write lock, while socket read has its own 25s deadline).
func (s *rtspSession) run(ctx context.Context, mode string, onVideo func([]byte), onAudio func(byte, []byte)) (int64, error) {
	var total int64
	// Single per-stream helper goroutine: combines keepalive (20s OPTIONS write under
	// write lock) and ctx cancellation (closes TCP socket to unblock read). Together
	// with the caller's runStream goroutine this keeps exactly 2 goroutines per stream.
	go func() {
		t := time.NewTicker(rtspKeepalivePeriod)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = s.conn.Close()
				return
			case <-t.C:
				s.wmu.Lock()
				_ = s.conn.SetWriteDeadline(time.Now().Add(rtspDefaultTimeout))
				s.cseq++
				cseq := s.cseq
				_, err := fmt.Fprintf(s.conn, "OPTIONS %s RTSP/1.0\r\nCSeq: %d\r\nSession: %s\r\n\r\n", s.uri, cseq, s.sessID)
				_ = s.conn.SetWriteDeadline(time.Time{})
				s.wmu.Unlock()
				if err != nil {
					_ = s.conn.Close()
					return
				}
			}
		}
	}()

	audioBuf := []byte{}
	audioTagCur := byte(0)
	audioLastFlush := time.Now()
	flushAudio := func(force bool) {
		if len(audioBuf) == 0 || onAudio == nil {
			audioBuf = audioBuf[:0]
			return
		}
		if force || len(audioBuf) >= 800 || time.Since(audioLastFlush) >= 80*time.Millisecond {
			b := make([]byte, len(audioBuf))
			copy(b, audioBuf)
			audioBuf = audioBuf[:0]
			audioLastFlush = time.Now()
			onAudio(audioTagCur, b)
		}
	}

	depay := newH264Depayloader()
	defer flushAudio(true)
	emitRTP := func(channel byte, pkt []byte) {
		h, ok := parseRTPHeader(pkt)
		if !ok {
			return
		}
		total += int64(len(pkt))
		trIdx, hasTrack := int(-1), false
		if idx, ok := s.trackChans[int(channel)]; ok {
			trIdx, hasTrack = idx, true
		}
		isVideo := (hasTrack && s.sdp.tracks[trIdx].media == "video") || (!hasTrack && s.hasVideoPT && h.PT == s.videoPT)
		isAudio := (hasTrack && s.sdp.tracks[trIdx].media == "audio") || (!hasTrack && s.hasAudioPT && h.PT == s.audioPT)
		if isVideo {
			if s.hasVideoPT && h.PT != s.videoPT && !hasTrack {
				return
			}
			annexB, _ := depay.PushSeq(h.Seq, h.Marker, h.Payload)
			if len(annexB) > 0 && onVideo != nil {
				onVideo(annexB)
			}
		} else if isAudio {
			if len(h.Payload) > 0 && onAudio != nil {
				if len(audioBuf) > 0 && audioTagCur != s.audioTag {
					flushAudio(true)
				}
				audioTagCur = s.audioTag
				audioBuf = append(audioBuf, h.Payload...)
				if s.audioTag == audioCodecOther {
					flushAudio(true)
				} else {
					flushAudio(false)
				}
			}
		}
	}

	for _, f := range s.earlyFrames {
		emitRTP(f.channel, f.data)
	}
	s.earlyFrames = nil

	readTimeout := s.readTimeout
	if readTimeout <= 0 {
		readTimeout = rtspReadTimeout
	}
	for {
		select {
		case <-ctx.Done():
			flushAudio(true)
			return total, ctx.Err()
		default:
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(readTimeout))
		peek, err := s.br.Peek(1)
		if err != nil {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			return total, err
		}
		if peek[0] == '$' {
			f, err := readInterleavedFrame(s.br)
			if err != nil {
				return total, err
			}
			emitRTP(f.channel, f.data)
			flushAudio(false)
			continue
		}
		// Async RTSP reply (OPTIONS keepalive response etc.) — drain it.
		if _, err := readRTSPMessage(s.br); err != nil {
			return total, err
		}
	}
}

// ---- RTP header & H.264 Annex-B depayloader ----

type rtpHeader struct {
	Version   byte
	Padding   bool
	Ext       bool
	Marker    bool
	PT        uint8
	Seq       uint16
	Timestamp uint32
	Payload   []byte
}

func parseRTPHeader(pkt []byte) (rtpHeader, bool) {
	if len(pkt) < 12 {
		return rtpHeader{}, false
	}
	h := rtpHeader{
		Version:   pkt[0] >> 6,
		Padding:   pkt[0]&0x20 != 0,
		Ext:       pkt[0]&0x10 != 0,
		Marker:    pkt[1]&0x80 != 0,
		PT:        pkt[1] & 0x7F,
		Seq:       binary.BigEndian.Uint16(pkt[2:4]),
		Timestamp: binary.BigEndian.Uint32(pkt[4:8]),
	}
	if h.Version != 2 {
		return h, false
	}
	cc := int(pkt[0] & 0x0F)
	off := 12 + 4*cc
	if off > len(pkt) {
		return h, false
	}
	if h.Ext {
		if off+4 > len(pkt) {
			return h, false
		}
		extLen := int(binary.BigEndian.Uint16(pkt[off+2:off+4])) * 4
		off += 4 + extLen
		if off > len(pkt) {
			return h, false
		}
	}
	end := len(pkt)
	if h.Padding {
		pad := int(pkt[len(pkt)-1])
		if pad == 0 || pad > end-off {
			return h, false
		}
		end -= pad
	}
	h.Payload = pkt[off:end]
	return h, true
}

type h264Depayloader struct {
	frame    []byte // NALUs of current picture accumulating in Annex-B
	fuBuf    []byte // in-progress FU-A reconstruction (starts with 00 00 00 01 + nalHdr)
	inFU     bool
	lastSeq  uint16
	haveLast bool
}

func newH264Depayloader() *h264Depayloader {
	return &h264Depayloader{}
}

var annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}

// Push feeds one RTP payload. Returns (annexBChunk, completedPicture) when a
// frame boundary (RTP marker=1) is reached, or (nil, false) otherwise. Parameter
// sets arriving outside a picture flush any pending partial picture cleanly.
func (d *h264Depayloader) PushSeq(seq uint16, marker bool, payload []byte) ([]byte, bool) {
	if len(payload) == 0 {
		return nil, false
	}
	nalType := payload[0] & 0x1F
	switch {
	case nalType >= 1 && nalType <= 23:
		if d.inFU {
			// Previous FU-A lost its end marker — discard incomplete fragment.
			d.fuBuf = nil
			d.inFU = false
		}
		d.frame = append(d.frame, annexBStartCode...)
		d.frame = append(d.frame, payload...)

	case nalType == 24: // STAP-A
		if d.inFU {
			d.fuBuf = nil
			d.inFU = false
		}
		off := 1
		for off+2 <= len(payload) {
			sz := int(binary.BigEndian.Uint16(payload[off : off+2]))
			off += 2
			if sz == 0 || off+sz > len(payload) {
				break
			}
			d.frame = append(d.frame, annexBStartCode...)
			d.frame = append(d.frame, payload[off:off+sz]...)
			off += sz
		}

	case nalType == 28: // FU-A
		if len(payload) < 2 {
			return nil, false
		}
		fuHeader := payload[1]
		start := fuHeader&0x80 != 0
		end := fuHeader&0x40 != 0
		if start {
			nalHdr := (payload[0] & 0xE0) | (fuHeader & 0x1F)
			d.fuBuf = d.fuBuf[:0]
			d.fuBuf = append(d.fuBuf, annexBStartCode...)
			d.fuBuf = append(d.fuBuf, nalHdr)
			d.fuBuf = append(d.fuBuf, payload[2:]...)
			d.inFU = true
		} else if d.inFU {
			if d.haveLast && seq != d.lastSeq+1 {
				// Lost a FU-A fragment: drop the partial NALU to avoid corrupt bitstream.
				d.fuBuf = nil
				d.inFU = false
			} else {
				d.fuBuf = append(d.fuBuf, payload[2:]...)
			}
		}
		if end && d.inFU {
			d.frame = append(d.frame, d.fuBuf...)
			d.fuBuf = nil
			d.inFU = false
		}
	}
	d.lastSeq = seq
	d.haveLast = true

	if marker && len(d.frame) > 0 {
		out := make([]byte, len(d.frame))
		copy(out, d.frame)
		d.frame = d.frame[:0]
		return out, true
	}
	return nil, false
}

// splitAnnexBChunks splits a buffer into <= maxBytes chunks on Annex-B start-code
// boundaries so NAL units are never sliced in half.
func splitAnnexBChunks(data []byte, maxBytes int) [][]byte {
	if len(data) <= maxBytes || maxBytes <= 0 {
		return [][]byte{data}
	}
	// Find all 4-byte start code offsets.
	type nalSpan struct{ start, end int }
	var starts []int
	for i := 0; i+4 <= len(data); i++ {
		if data[i] == 0 && data[i+1] == 0 && data[i+2] == 0 && data[i+3] == 1 {
			starts = append(starts, i)
			i += 3
		}
	}
	if len(starts) == 0 {
		var out [][]byte
		for off := 0; off < len(data); off += maxBytes {
			end := minInt(len(data), off+maxBytes)
			out = append(out, data[off:end])
		}
		return out
	}
	starts = append(starts, len(data))
	var out [][]byte
	cur := []byte{}
	for i := 0; i+1 < len(starts); i++ {
		nal := data[starts[i]:starts[i+1]]
		if len(cur) > 0 && len(cur)+len(nal) > maxBytes {
			out = append(out, cur)
			cur = nil
		}
		cur = append(cur, nal...)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
