// Minimal RFC 6455 client (pure stdlib) for persistent outbound control + media
// channels. Only supports wss:// to a domain we explicitly configure.
package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type wsConn struct {
	conn   net.Conn
	reader *bufio.Reader
	wmu    sync.Mutex
	closed bool
}

func dialWS(ctx context.Context, rawURL string, headers map[string]string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "wss" {
		return nil, fmt.Errorf("only wss:// allowed, got %s", u.Scheme)
	}
	host := u.Hostname()
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") {
		return nil, fmt.Errorf("invalid relay host")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	tconn := tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	_ = tconn.SetDeadline(time.Now().Add(12 * time.Second))
	if err := tconn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, u.Host, key)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(tconn, b.String()); err != nil {
		tconn.Close()
		return nil, err
	}
	br := bufio.NewReader(tconn)
	req := &http.Request{Method: "GET", Header: make(http.Header)}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		tconn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		tconn.Close()
		return nil, fmt.Errorf("ws upgrade failed: %d", resp.StatusCode)
	}
	sum := sha1.Sum(append([]byte(key), []byte("258EAFA5-E914-47DA-95CA-C5AB0DC85B11")...))
	expectAccept := base64.StdEncoding.EncodeToString(sum[:])
	if resp.Header.Get("Sec-WebSocket-Accept") != expectAccept {
		tconn.Close()
		return nil, errors.New("bad Sec-WebSocket-Accept")
	}
	_ = tconn.SetDeadline(time.Time{})
	return &wsConn{conn: tconn, reader: br}, nil
}

func (c *wsConn) writeFrame(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return errors.New("closed")
	}
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|op) // FIN + opcode
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	defer c.conn.SetWriteDeadline(time.Time{})
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

func (c *wsConn) WriteText(s string) error   { return c.writeFrame(0x1, []byte(s)) }
func (c *wsConn) WriteBinary(b []byte) error { return c.writeFrame(0x2, b) }

func (c *wsConn) WritePing() error { return c.writeFrame(0x9, []byte("hb")) }

func (c *wsConn) ReadMessage() (byte, []byte, error) {
	var msg []byte
	firstOp := byte(0)
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(c.reader, hdr); err != nil {
			return 0, nil, err
		}
		fin := hdr[0]&0x80 != 0
		op := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		if length == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
				return 0, nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		} else if length == 127 {
			var ext [8]byte
			if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
				return 0, nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		if length > 64*1024*1024 || uint64(len(msg))+length > 64*1024*1024 {
			return 0, nil, errors.New("frame too large")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.reader, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.reader, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8: // close
			_ = c.writeFrame(0x8, nil)
			return 0, nil, errors.New("ws close received")
		case 0x9: // protocol ping -> pong
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2:
			firstOp = op
			msg = append(msg, payload...)
		case 0x0:
			msg = append(msg, payload...)
		default:
			continue
		}
		if fin {
			// Text-level keepalive ("ping" raw text or {"cmd":"ping"}) is answered
			// by handleControl so every lane can respond with pong.
			if firstOp == 0 {
				firstOp = 0x1
			}
			return firstOp, msg, nil
		}
	}
}

func (c *wsConn) Close() {
	c.wmu.Lock()
	c.closed = true
	c.wmu.Unlock()
	_ = c.conn.Close()
}
