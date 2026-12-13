package cloudflare

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestParseTarget(t *testing.T) {
	tests := []struct {
		raw        string
		dialAddr   string
		hostHeader string
		reqPath    string
		useTLS     bool
		wantErr    bool
	}{
		{"ssh-mini1900.ansy.us", "ssh-mini1900.ansy.us:443", "ssh-mini1900.ansy.us", "/", true, false},
		{"wss://ssh.example.com", "ssh.example.com:443", "ssh.example.com", "/", true, false},
		{"https://ssh.example.com/ws?a=1", "ssh.example.com:443", "ssh.example.com", "/ws?a=1", true, false},
		{"ssh.example.com:8443", "ssh.example.com:8443", "ssh.example.com:8443", "/", true, false},
		{"ws://127.0.0.1:8080/ssh", "127.0.0.1:8080", "127.0.0.1:8080", "/ssh", false, false},
		{"http://localhost", "localhost:80", "localhost", "/", false, false},
		{"   ", "", "", "", false, true},
		{"ftp://example.com", "", "", "", false, true},
	}

	for _, tc := range tests {
		dialAddr, hostHeader, reqPath, useTLS, err := ParseTarget(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseTarget(%q): expected error, got nil", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseTarget(%q): unexpected error: %v", tc.raw, err)
			continue
		}
		if dialAddr != tc.dialAddr || hostHeader != tc.hostHeader || reqPath != tc.reqPath || useTLS != tc.useTLS {
			t.Errorf("ParseTarget(%q) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
				tc.raw, dialAddr, hostHeader, reqPath, useTLS,
				tc.dialAddr, tc.hostHeader, tc.reqPath, tc.useTLS)
		}
	}
}

func makeSelfSignedTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
		NextProtos: []string{"http/1.1"},
	}
}

func writeServerFrame(w io.Writer, opcode byte, payload []byte) error {
	header := []byte{0x80 | opcode}
	l := len(payload)
	switch {
	case l < 126:
		header = append(header, byte(l))
	case l <= 65535:
		header = append(header, 126, byte(l>>8), byte(l))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(l))
		header = append(header, 127)
		header = append(header, ext[:]...)
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func startMockWSServer(t *testing.T, useTLS bool, handler func(conn net.Conn, br *bufio.Reader, req *http.Request)) (string, func()) {
	t.Helper()
	var ln net.Listener
	var err error
	if useTLS {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", makeSelfSignedTLSConfig(t))
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				handler(conn, br, req)
			}(c)
		}
	}()

	return ln.Addr().String(), func() { _ = ln.Close() }
}

func TestDialAndBidirectionalStream(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	gotPong := make(chan string, 1)

	addr, stop := startMockWSServer(t, true, func(conn net.Conn, br *bufio.Reader, req *http.Request) {
		gotHeaders <- req.Header.Clone()
		key := req.Header.Get("Sec-WebSocket-Key")
		accept := computeAcceptKey(key)
		_, _ = fmt.Fprintf(conn,
			"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			accept)

		// Send a server ping right after upgrade; client must automatically reply with pong.
		_ = writeServerFrame(conn, opPing, []byte("hb"))

		for {
			_, opcode, masked, payloadLen, maskKey, err := readFrameHeader(br)
			if err != nil {
				return
			}
			payload, err := readMaskedPayload(br, masked, payloadLen, maskKey)
			if err != nil {
				return
			}
			switch opcode {
			case opPong:
				gotPong <- string(payload)
			case opBinary:
				_ = writeServerFrame(conn, opBinary, payload)
			case opClose:
				_ = writeServerFrame(conn, opClose, nil)
				return
			}
		}
	})
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wc, err := Dial(ctx, Config{
		Hostname:           "wss://" + addr + "/tunnel",
		AccessClientID:     "cid-123",
		AccessClientSecret: "csec-456",
		TLSConfig:          &tls.Config{InsecureSkipVerify: true},
		KeepAliveInterval:  -1,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer wc.Close()

	hdr := <-gotHeaders
	if hdr.Get("CF-Access-Client-Id") != "cid-123" || hdr.Get("CF-Access-Client-Secret") != "csec-456" {
		t.Fatalf("missing CF-Access headers: %+v", hdr)
	}
	if !strings.EqualFold(hdr.Get("Upgrade"), "websocket") {
		t.Fatalf("missing Upgrade: websocket header")
	}

	// Small message & immutability check
	small := []byte("SSH-2.0-OpenSSH_9.0\r\n")
	orig := append([]byte(nil), small...)
	if _, err := wc.Write(small); err != nil {
		t.Fatalf("Write small failed: %v", err)
	}
	if !bytes.Equal(small, orig) {
		t.Fatalf("Write mutated caller slice!")
	}
	buf := make([]byte, len(small))
	if _, err := io.ReadFull(wc, buf); err != nil {
		t.Fatalf("Read small failed: %v", err)
	}
	if !bytes.Equal(buf, orig) {
		t.Fatalf("echo mismatch: got %q, want %q", buf, orig)
	}

	select {
	case pong := <-gotPong:
		if pong != "hb" {
			t.Fatalf("expected pong payload 'hb', got %q", pong)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for automatic pong reply")
	}

	// Large multi-frame (>100KB) bidirectional check
	large := make([]byte, 128*1024)
	for i := range large {
		large[i] = byte(i * 31)
	}
	largeCopy := append([]byte(nil), large...)
	errCh := make(chan error, 1)
	go func() {
		_, wErr := wc.Write(large)
		errCh <- wErr
	}()
	echoLarge := make([]byte, len(large))
	if _, err := io.ReadFull(wc, echoLarge); err != nil {
		t.Fatalf("Read large failed: %v", err)
	}
	if wErr := <-errCh; wErr != nil {
		t.Fatalf("Write large failed: %v", wErr)
	}
	if !bytes.Equal(echoLarge, largeCopy) {
		t.Fatalf("large echo payload mismatch")
	}
}

func TestDialAccessRedirectAndErrors(t *testing.T) {
	cases := []struct {
		name     string
		response string
		wantSub  string
	}{
		{
			name:     "access redirect",
			response: "HTTP/1.1 302 Found\r\nLocation: https://team.cloudflareaccess.com/cdn-cgi/access/login\r\nContent-Length: 0\r\n\r\n",
			wantSub:  "Cloudflare Access",
		},
		{
			name:     "forbidden",
			response: "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n",
			wantSub:  "access denied",
		},
		{
			name:     "tunnel offline 530",
			response: "HTTP/1.1 530 Origin DNS Error\r\nContent-Length: 0\r\n\r\n",
			wantSub:  "unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr, stop := startMockWSServer(t, false, func(conn net.Conn, _ *bufio.Reader, _ *http.Request) {
				_, _ = io.WriteString(conn, tc.response)
			})
			defer stop()

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			_, err := Dial(ctx, Config{
				Hostname:          "ws://" + addr,
				UsePlainHTTP:      true,
				KeepAliveInterval: -1,
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestStartLocalProxy(t *testing.T) {
	addr, stop := startMockWSServer(t, false, func(conn net.Conn, br *bufio.Reader, req *http.Request) {
		accept := computeAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
		_, _ = fmt.Fprintf(conn,
			"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			accept)
		for {
			_, opcode, masked, payloadLen, maskKey, err := readFrameHeader(br)
			if err != nil {
				return
			}
			payload, err := readMaskedPayload(br, masked, payloadLen, maskKey)
			if err != nil {
				return
			}
			if opcode == opBinary {
				_ = writeServerFrame(conn, opBinary, payload)
			}
		}
	})
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ln, port, err := StartLocalProxy(ctx, Config{
		Hostname:          "ws://" + addr,
		UsePlainHTTP:      true,
		KeepAliveInterval: -1,
	})
	if err != nil {
		t.Fatalf("StartLocalProxy failed: %v", err)
	}
	defer ln.Close()

	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer c.Close()

	msg := []byte("hello-cloudflare-proxy")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("proxy echo mismatch: got %q, want %q", got, msg)
	}
}
