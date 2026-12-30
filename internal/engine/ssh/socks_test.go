package ssh

import (
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"testing"
)

func TestSOCKS5Proxy_EchoRoundTrip(t *testing.T) {
	// Start local echo server as target
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen failed: %v", err)
	}
	defer echoLn.Close()

	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	proxy, err := StartSOCKS5(func(network, addr string) (net.Conn, error) {
		return net.Dial(network, addr)
	})
	if err != nil {
		t.Fatalf("StartSOCKS5 failed: %v", err)
	}
	defer proxy.Close()

	conn, err := net.Dial("tcp", proxy.Addr())
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()

	// SOCKS5 greeting
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil || resp[0] != 0x05 || resp[1] != 0x00 {
		t.Fatalf("unexpected greeting response: %v %v", resp, err)
	}

	// CONNECT to echoLn using DOMAINNAME "localhost"
	_, portStr, _ := net.SplitHostPort(echoLn.Addr().String())
	portNum, _ := strconv.Atoi(portStr)
	dom := "localhost"
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(dom))}
	req = append(req, []byte(dom)...)
	var pbuf [2]byte
	binary.BigEndian.PutUint16(pbuf[:], uint16(portNum))
	req = append(req, pbuf[:]...)
	_, _ = conn.Write(req)

	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("unexpected CONNECT reply: %v %v", reply, err)
	}

	// Verify data echo through SOCKS5
	msg := "hello-through-socks5"
	_, _ = conn.Write([]byte(msg))
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read echo failed: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("expected %q, got %q", msg, string(got))
	}
}
