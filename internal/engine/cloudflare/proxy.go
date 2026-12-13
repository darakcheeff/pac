package cloudflare

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
)

// StartLocalProxy binds a loopback TCP listener on 127.0.0.1:0 and forwards each
// accepted connection over a Cloudflare Tunnel WebSocket connection.
func StartLocalProxy(ctx context.Context, cfg Config) (net.Listener, int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create local cloudflare proxy listener: %w", err)
	}
	port := l.Addr().(*net.TCPAddr).Port

	go func() {
		for {
			localConn, acceptErr := l.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				remoteConn, dialErr := Dial(ctx, cfg)
				if dialErr != nil {
					log.Printf("[CLOUDFLARE] Local proxy dial failed for %s: %v", cfg.Hostname, dialErr)
					return
				}
				defer remoteConn.Close()

				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(remoteConn, c)
					done <- struct{}{}
				}()
				go func() {
					_, _ = io.Copy(c, remoteConn)
					done <- struct{}{}
				}()
				<-done
			}(localConn)
		}
	}()

	return l, port, nil
}
