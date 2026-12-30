package session

import (
	"bytes"
	"testing"
)

func TestHighlighter_PlainAndAltScreen(t *testing.T) {
	h := NewHighlighter(true, DefaultHighlightRules())

	// Plain error line should be colorized
	out := h.Process([]byte("2026-12-30 ERROR connection from 192.168.1.10 failed\n"))
	if !bytes.Contains(out, []byte("\x1b[1;31mERROR\x1b[0m")) {
		t.Fatalf("expected ERROR to be highlighted red, got %q", string(out))
	}
	if !bytes.Contains(out, []byte("\x1b[36m192.168.1.10\x1b[0m")) {
		t.Fatalf("expected IPv4 to be highlighted cyan, got %q", string(out))
	}

	// Entering alt-screen (vim/htop/agy) must pass bytes through untouched
	_ = h.Process([]byte("\x1b[?1049h"))
	tuiLine := []byte("ERROR 10.0.0.1 inside vim")
	if !bytes.Equal(h.Process(tuiLine), tuiLine) {
		t.Fatalf("expected alt-screen output to be untouched")
	}

	// Leaving alt-screen restores highlighting
	_ = h.Process([]byte("\x1b[?1049l"))
	out2 := h.Process([]byte("WARN disk almost full"))
	if !bytes.Contains(out2, []byte("\x1b[1;33mWARN\x1b[0m")) {
		t.Fatalf("expected WARN to be highlighted after leaving alt-screen, got %q", string(out2))
	}
}
