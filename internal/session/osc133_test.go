package session

import "testing"

func TestOSC133Parser_SplitChunksAndExitCodes(t *testing.T) {
	var codes []int
	p := NewOSC133Parser(func(code int) {
		codes = append(codes, code)
	})

	// BEL-terminated success
	p.Feed([]byte("hello \x1b]133;D;0\x07 world"))
	// ST-terminated failure split across two chunks
	p.Feed([]byte("\x1b]133;D;12"))
	p.Feed([]byte("7\x1b\\done"))
	// Bare D without exit code defaults to 0
	p.Feed([]byte("\x1b]133;D\x07"))
	// Non-D OSC 133 events must be ignored
	p.Feed([]byte("\x1b]133;A\x07\x1b]133;C\x07"))

	if len(codes) != 3 {
		t.Fatalf("expected 3 command-done events, got %d (%v)", len(codes), codes)
	}
	if codes[0] != 0 || codes[1] != 127 || codes[2] != 0 {
		t.Fatalf("unexpected exit codes: %v", codes)
	}
}
