package wol

import (
	"bytes"
	"testing"
)

func TestBuildMagicPacket(t *testing.T) {
	expectedMAC := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}

	for _, input := range []string{
		"AA:BB:CC:DD:EE:FF",
		"aa:bb:cc:dd:ee:ff",
		"AA-BB-CC-DD-EE-FF",
		"AABBCCDDEEFF",
		"  aabbccddeeff  ",
	} {
		pkt, err := BuildMagicPacket(input)
		if err != nil {
			t.Fatalf("BuildMagicPacket(%q) returned error: %v", input, err)
		}
		if len(pkt) != 102 {
			t.Fatalf("BuildMagicPacket(%q) len = %d, want 102", input, len(pkt))
		}
		for i := 0; i < 6; i++ {
			if pkt[i] != 0xFF {
				t.Fatalf("BuildMagicPacket(%q) byte %d = %#x, want 0xFF", input, i, pkt[i])
			}
		}
		for rep := 1; rep <= 16; rep++ {
			chunk := pkt[rep*6 : (rep+1)*6]
			if !bytes.Equal(chunk, expectedMAC) {
				t.Fatalf("BuildMagicPacket(%q) repetition %d = %x, want %x", input, rep, chunk, expectedMAC)
			}
		}
	}
}

func TestBuildMagicPacketInvalid(t *testing.T) {
	for _, input := range []string{
		"",
		"not-a-mac",
		"AA:BB:CC:DD:EE",
		"AA:BB:CC:DD:EE:FF:00:11",
		"GG:HH:II:JJ:KK:LL",
	} {
		if _, err := BuildMagicPacket(input); err == nil {
			t.Errorf("BuildMagicPacket(%q) expected error, got nil", input)
		}
	}
}
