package cloudflare

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID              = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWriteFrameSize   = 32768
	defaultDialTimeout  = 15 * time.Second
	defaultKeepAlive    = 30 * time.Second
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xA
)

// Config configures a client-side Cloudflare Tunnel WebSocket connection.
type Config struct {
	Hostname           string
	AccessClientID     string
	AccessClientSecret string
	DialTimeout        time.Duration
	KeepAliveInterval  time.Duration
	TLSConfig          *tls.Config
	UsePlainHTTP       bool
}

// ParseTarget parses a hostname or URL (wss://, https://, ws://, http://) into
// dial address (host:port), HTTP Host header, request path, and TLS flag.
func ParseTarget(raw string) (dialAddr, hostHeader, reqPath string, useTLS bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", false, errors.New("cloudflare hostname is empty")
	}

	rawURL := trimmed
	hasScheme := strings.Contains(trimmed, "://")
	if !hasScheme {
		rawURL = "wss://" + trimmed
	}

	u, parseErr := url.Parse(rawURL)
	if parseErr != nil {
		return "", "", "", false, fmt.Errorf("invalid cloudflare target %q: %w", raw, parseErr)
	}

	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		useTLS = true
	case "ws", "http":
		useTLS = false
	default:
		return "", "", "", false, fmt.Errorf("unsupported cloudflare scheme %q", u.Scheme)
	}

	host := u.Hostname()
	if host == "" {
		return "", "", "", false, fmt.Errorf("missing host in cloudflare target %q", raw)
	}

	port := u.Port()
	defaultPort := "443"
	if !useTLS {
		defaultPort = "80"
	}
	if port == "" {
		port = defaultPort
	}

	dialAddr = net.JoinHostPort(host, port)
	if port == defaultPort {
		if strings.Contains(host, ":") {
			hostHeader = "[" + host + "]"
		} else {
			hostHeader = host
		}
	} else {
		hostHeader = net.JoinHostPort(host, port)
	}

	reqPath = u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}

	return dialAddr, hostHeader, reqPath, useTLS, nil
}

// Dial opens a Cloudflare Tunnel WebSocket connection and returns it as a net.Conn.
func Dial(ctx context.Context, cfg Config) (net.Conn, error) {
	dialAddr, hostHeader, reqPath, useTLS, err := ParseTarget(cfg.Hostname)
	if err != nil {
		return nil, err
	}
	if cfg.UsePlainHTTP {
		useTLS = false
	}

	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}

	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 15 * time.Second,
	}

	rawConn, err := dialer.DialContext(ctx, "tcp", dialAddr)
	if err != nil {
		return nil, fmt.Errorf("cloudflare dial %s failed: %w", dialAddr, err)
	}

	conn := rawConn
	bareHost, _, splitErr := net.SplitHostPort(dialAddr)
	if splitErr != nil {
		bareHost = dialAddr
	}

	if useTLS {
		var tlsCfg *tls.Config
		if cfg.TLSConfig != nil {
			tlsCfg = cfg.TLSConfig.Clone()
		} else {
			tlsCfg = &tls.Config{}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = bareHost
		}
		// Force HTTP/1.1 so ALPN does not negotiate HTTP/2, which breaks HTTP/1.1 WebSocket Upgrade.
		tlsCfg.NextProtos = []string{"http/1.1"}

		tlsConn := tls.Client(rawConn, tlsCfg)
		if hsErr := tlsConn.HandshakeContext(ctx); hsErr != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("cloudflare TLS handshake to %s failed: %w", dialAddr, hsErr)
		}
		conn = tlsConn
	}

	deadline := time.Now().Add(dialTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to generate websocket key: %w", err)
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	originScheme := "https"
	if !useTLS {
		originScheme = "http"
	}

	var reqBuilder strings.Builder
	fmt.Fprintf(&reqBuilder, "GET %s HTTP/1.1\r\n", reqPath)
	fmt.Fprintf(&reqBuilder, "Host: %s\r\n", hostHeader)
	reqBuilder.WriteString("User-Agent: cloudflared/pac\r\n")
	reqBuilder.WriteString("Upgrade: websocket\r\n")
	reqBuilder.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuilder, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuilder.WriteString("Sec-WebSocket-Version: 13\r\n")
	fmt.Fprintf(&reqBuilder, "Origin: %s://%s\r\n", originScheme, hostHeader)
	if id := strings.TrimSpace(cfg.AccessClientID); id != "" {
		fmt.Fprintf(&reqBuilder, "CF-Access-Client-Id: %s\r\n", id)
	}
	if secret := strings.TrimSpace(cfg.AccessClientSecret); secret != "" {
		fmt.Fprintf(&reqBuilder, "CF-Access-Client-Secret: %s\r\n", secret)
	}
	reqBuilder.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuilder.String()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("cloudflare websocket upgrade write failed: %w", err)
	}

	br := bufio.NewReaderSize(conn, 32*1024)
	dummyReq, _ := http.NewRequest(http.MethodGet, originScheme+"://"+hostHeader+reqPath, nil)
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("cloudflare websocket upgrade read failed: %w", err)
	}
	if resp.Body != nil {
		defer resp.Body.Close()
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, formatUpgradeError(resp)
	}

	expectedAccept := computeAcceptKey(wsKey)
	actualAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept"))
	if actualAccept != expectedAccept {
		_ = conn.Close()
		return nil, fmt.Errorf("cloudflare websocket handshake mismatch: invalid Sec-WebSocket-Accept")
	}

	// Clear handshake deadline for long-lived tunnel stream.
	_ = conn.SetDeadline(time.Time{})

	keepAlive := cfg.KeepAliveInterval
	if keepAlive == 0 {
		keepAlive = defaultKeepAlive
	}

	wc := &WSConn{
		conn: conn,
		br:   br,
		done: make(chan struct{}),
	}
	if keepAlive > 0 {
		go wc.pingLoop(keepAlive)
	}
	return wc, nil
}

func formatUpgradeError(resp *http.Response) error {
	loc := resp.Header.Get("Location")
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if strings.Contains(strings.ToLower(loc), "cloudflareaccess.com") {
			return fmt.Errorf("Cloudflare Access authentication required (redirected to Access login); configure CF-Access-Client-Id and CF-Access-Client-Secret")
		}
		return fmt.Errorf("cloudflare tunnel unexpected redirect (%s) to %s", resp.Status, loc)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("cloudflare access denied (%s): check Service Token or Access policy", resp.Status)
	case http.StatusBadGateway, http.StatusServiceUnavailable, 530:
		return fmt.Errorf("cloudflare tunnel unavailable (%s): origin cloudflared may be offline", resp.Status)
	default:
		return fmt.Errorf("cloudflare websocket upgrade failed with HTTP %s", resp.Status)
	}
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// WSConn adapts an RFC 6455 client-side WebSocket connection to net.Conn.
type WSConn struct {
	conn net.Conn
	br   *bufio.Reader

	readMu    sync.Mutex
	remaining int64
	masked    bool
	maskKey   [4]byte
	maskIdx   int

	writeMu sync.Mutex

	closed    atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

// Read reads raw stream bytes from incoming WebSocket data frames.
func (w *WSConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	w.readMu.Lock()
	defer w.readMu.Unlock()

	for {
		if w.remaining > 0 {
			toRead := int64(len(p))
			if toRead > w.remaining {
				toRead = w.remaining
			}
			n, err := w.br.Read(p[:toRead])
			if n > 0 {
				if w.masked {
					for i := 0; i < n; i++ {
						p[i] ^= w.maskKey[w.maskIdx&3]
						w.maskIdx++
					}
				}
				w.remaining -= int64(n)
			}
			if n > 0 {
				return n, err
			}
			if err != nil {
				return 0, err
			}
			continue
		}

		fin, opcode, masked, payloadLen, maskKey, err := readFrameHeader(w.br)
		if err != nil {
			if w.closed.Load() {
				return 0, io.EOF
			}
			return 0, err
		}
		_ = fin

		switch opcode {
		case opPing:
			payload, err := readMaskedPayload(w.br, masked, payloadLen, maskKey)
			if err != nil {
				return 0, err
			}
			_ = w.writeFrame(opPong, payload)
			continue

		case opPong:
			if _, err := readMaskedPayload(w.br, masked, payloadLen, maskKey); err != nil {
				return 0, err
			}
			continue

		case opClose:
			_, _ = readMaskedPayload(w.br, masked, payloadLen, maskKey)
			w.sendCloseFrame()
			_ = w.closeInternal()
			return 0, io.EOF

		case opBinary, opText, opContinuation:
			if payloadLen == 0 {
				continue
			}
			w.remaining = payloadLen
			w.masked = masked
			w.maskKey = maskKey
			w.maskIdx = 0

		default:
			if _, err := readMaskedPayload(w.br, masked, payloadLen, maskKey); err != nil {
				return 0, err
			}
		}
	}
}

// Write sends p as one or more masked RFC 6455 binary frames without mutating p.
func (w *WSConn) Write(p []byte) (int, error) {
	if w.closed.Load() {
		return 0, net.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}

	written := 0
	for written < len(p) {
		end := written + maxWriteFrameSize
		if end > len(p) {
			end = len(p)
		}
		if err := w.writeFrame(opBinary, p[written:end]); err != nil {
			return written, err
		}
		written = end
	}
	return written, nil
}

func (w *WSConn) writeFrame(opcode byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	if w.closed.Load() && opcode != opClose {
		return net.ErrClosed
	}

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}

	headerLen := 2 + 4
	payloadLen := len(payload)
	if payloadLen >= 126 && payloadLen <= 65535 {
		headerLen += 2
	} else if payloadLen > 65535 {
		headerLen += 8
	}

	frame := make([]byte, headerLen+payloadLen)
	frame[0] = 0x80 | (opcode & 0x0F) // FIN=1
	idx := 2
	switch {
	case payloadLen < 126:
		frame[1] = 0x80 | byte(payloadLen) // MASK=1
	case payloadLen <= 65535:
		frame[1] = 0x80 | 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(payloadLen))
		idx = 4
	default:
		frame[1] = 0x80 | 127
		binary.BigEndian.PutUint64(frame[2:10], uint64(payloadLen))
		idx = 10
	}

	copy(frame[idx:idx+4], maskKey[:])
	idx += 4

	for i := 0; i < payloadLen; i++ {
		frame[idx+i] = payload[i] ^ maskKey[i&3]
	}

	for len(frame) > 0 {
		n, err := w.conn.Write(frame)
		if err != nil {
			return err
		}
		frame = frame[n:]
	}
	return nil
}

func (w *WSConn) pingLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			if w.closed.Load() {
				return
			}
			if err := w.writeFrame(opPing, []byte("pac")); err != nil {
				return
			}
		}
	}
}

func (w *WSConn) sendCloseFrame() {
	_ = w.conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	_ = w.writeFrame(opClose, nil)
}

func (w *WSConn) closeInternal() error {
	var err error
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		close(w.done)
		err = w.conn.Close()
	})
	return err
}

// Close sends a best-effort RFC 6455 close frame and closes the underlying socket.
func (w *WSConn) Close() error {
	if !w.closed.Load() {
		w.sendCloseFrame()
	}
	return w.closeInternal()
}

func (w *WSConn) LocalAddr() net.Addr                { return w.conn.LocalAddr() }
func (w *WSConn) RemoteAddr() net.Addr               { return w.conn.RemoteAddr() }
func (w *WSConn) SetDeadline(t time.Time) error      { return w.conn.SetDeadline(t) }
func (w *WSConn) SetReadDeadline(t time.Time) error  { return w.conn.SetReadDeadline(t) }
func (w *WSConn) SetWriteDeadline(t time.Time) error { return w.conn.SetWriteDeadline(t) }

func readFrameHeader(r io.Reader) (fin bool, opcode byte, masked bool, payloadLen int64, maskKey [4]byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return false, 0, false, 0, maskKey, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	masked = (hdr[1] & 0x80) != 0
	l := int64(hdr[1] & 0x7F)

	switch l {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, false, 0, maskKey, err
		}
		payloadLen = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, false, 0, maskKey, err
		}
		u := binary.BigEndian.Uint64(ext[:])
		if u > (1<<63)-1 {
			return false, 0, false, 0, maskKey, errors.New("websocket frame length overflow")
		}
		payloadLen = int64(u)
	default:
		payloadLen = l
	}

	if masked {
		if _, err = io.ReadFull(r, maskKey[:]); err != nil {
			return false, 0, false, 0, maskKey, err
		}
	}
	return fin, opcode, masked, payloadLen, maskKey, nil
}

func readMaskedPayload(r io.Reader, masked bool, payloadLen int64, maskKey [4]byte) ([]byte, error) {
	if payloadLen <= 0 {
		return nil, nil
	}
	const maxControlOrSkip = 16 * 1024 * 1024
	if payloadLen > maxControlOrSkip {
		return nil, fmt.Errorf("websocket payload too large: %d", payloadLen)
	}
	buf := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if masked {
		for i := range buf {
			buf[i] ^= maskKey[i&3]
		}
	}
	return buf, nil
}
