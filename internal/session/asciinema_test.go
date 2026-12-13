package session

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestAsciinemaRecorder(t *testing.T) {
	dir := t.TempDir()
	rec, err := StartAsciinemaRecorder(dir, "Test Host/1", 100, 30)
	if err != nil {
		t.Fatalf("StartAsciinemaRecorder failed: %v", err)
	}

	rec.WriteOutput([]byte("hello\r\n"))
	rec.WriteResize(120, 40)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Writes after close must be ignored cleanly
	rec.WriteOutput([]byte("ignored"))

	raw, err := os.ReadFile(rec.FilePath())
	if err != nil {
		t.Fatalf("failed reading cast file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSONL lines (header + output + resize), got %d: %q", len(lines), string(raw))
	}

	var hdr asciinemaHeader
	if err := json.Unmarshal([]byte(lines[0]), &hdr); err != nil {
		t.Fatalf("failed decoding header: %v", err)
	}
	if hdr.Version != 2 || hdr.Width != 100 || hdr.Height != 30 || hdr.Timestamp <= 0 {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	var ev1 []any
	if err := json.Unmarshal([]byte(lines[1]), &ev1); err != nil {
		t.Fatalf("failed decoding output event: %v", err)
	}
	if len(ev1) != 3 || ev1[1] != "o" || ev1[2] != "hello\r\n" {
		t.Fatalf("unexpected output event: %+v", ev1)
	}

	var ev2 []any
	if err := json.Unmarshal([]byte(lines[2]), &ev2); err != nil {
		t.Fatalf("failed decoding resize event: %v", err)
	}
	if len(ev2) != 3 || ev2[1] != "r" || ev2[2] != "120x40" {
		t.Fatalf("unexpected resize event: %+v", ev2)
	}
}
