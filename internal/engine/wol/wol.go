package wol

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	magicPacketSize = 102 // 6 bytes of 0xFF + 16 * 6 bytes of MAC
	defaultPort     = 9
	defaultBcast    = "255.255.255.255"
)

// BuildMagicPacket constructs a 102-byte Wake-on-LAN magic packet for the given MAC address.
// Supports colon-separated (AA:BB:CC:DD:EE:FF), dash-separated (AA-BB-CC-DD-EE-FF),
// and compact 12-hex formats (AABBCCDDEEFF).
func BuildMagicPacket(macStr string) ([]byte, error) {
	cleaned := strings.TrimSpace(macStr)
	if cleaned == "" {
		return nil, fmt.Errorf("MAC address is empty")
	}

	if len(cleaned) == 12 && !strings.ContainsAny(cleaned, ":-.") {
		cleaned = fmt.Sprintf("%s:%s:%s:%s:%s:%s",
			cleaned[0:2], cleaned[2:4], cleaned[4:6],
			cleaned[6:8], cleaned[8:10], cleaned[10:12])
	}

	hw, err := net.ParseMAC(cleaned)
	if err != nil {
		return nil, fmt.Errorf("invalid MAC address %q: %w", macStr, err)
	}
	if len(hw) != 6 {
		return nil, fmt.Errorf("invalid MAC length %d for %q (expected 6 bytes)", len(hw), macStr)
	}

	packet := make([]byte, magicPacketSize)
	for i := 0; i < 6; i++ {
		packet[i] = 0xFF
	}
	for i := 1; i <= 16; i++ {
		copy(packet[i*6:], hw)
	}
	return packet, nil
}

// SendMagicPacket sends a Wake-on-LAN magic packet via UDP broadcast 3 times to mitigate packet loss.
func SendMagicPacket(macStr, broadcastAddr string, port int) error {
	packet, err := BuildMagicPacket(macStr)
	if err != nil {
		return err
	}

	bcast := strings.TrimSpace(broadcastAddr)
	if bcast == "" {
		bcast = defaultBcast
	}
	if port <= 0 {
		port = defaultPort
	}

	target, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(bcast, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("invalid broadcast address %q: %w", bcast, err)
	}

	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return fmt.Errorf("failed to open UDP socket for Wake-on-LAN: %w", err)
	}
	defer conn.Close()

	var lastErr error
	for i := 0; i < 3; i++ {
		if _, wErr := conn.WriteToUDP(packet, target); wErr != nil {
			lastErr = wErr
		}
		if i < 2 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return lastErr
}
