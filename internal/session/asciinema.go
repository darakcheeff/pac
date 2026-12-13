package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type asciinemaHeader struct {
	Version   int               `json:"version"`
	Width     int               `json:"width"`
	Height    int               `json:"height"`
	Timestamp int64             `json:"timestamp"`
	Title     string            `json:"title,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// AsciinemaRecorder records terminal output and resize events in asciinema v2 (.cast) format.
type AsciinemaRecorder struct {
	file      *os.File
	filePath  string
	startedAt time.Time
	mu        sync.Mutex
	closed    bool
}

// StartAsciinemaRecorder creates a new .cast file in dir and writes the asciinema v2 header.
func StartAsciinemaRecorder(dir, hostName string, width, height int) (*AsciinemaRecorder, error) {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, "logs", "sessions")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create recording dir: %w", err)
	}

	now := time.Now()
	if hostName == "" {
		hostName = "session"
	}
	filename := fmt.Sprintf("%s_%s.cast", sanitizeFilename(hostName), now.Format("2006-01-02_15-04-05"))
	filePath := filepath.Join(dir, filename)

	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to create cast file %s: %w", filePath, err)
	}

	header := asciinemaHeader{
		Version:   2,
		Width:     width,
		Height:    height,
		Timestamp: now.Unix(),
		Title:     hostName,
		Env: map[string]string{
			"TERM": "xterm-256color",
		},
	}
	hBytes, err := json.Marshal(header)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Write(append(hBytes, '\n')); err != nil {
		_ = f.Close()
		return nil, err
	}

	return &AsciinemaRecorder{
		file:      f,
		filePath:  filePath,
		startedAt: now,
	}, nil
}

// WriteOutput records a terminal output ("o") event.
func (r *AsciinemaRecorder) WriteOutput(p []byte) {
	if len(p) == 0 {
		return
	}
	r.writeEvent("o", string(p))
}

// WriteResize records a terminal resize ("r") event.
func (r *AsciinemaRecorder) WriteResize(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	r.writeEvent("r", fmt.Sprintf("%dx%d", cols, rows))
}

func (r *AsciinemaRecorder) writeEvent(eventType, data string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.file == nil {
		return
	}
	elapsed := time.Since(r.startedAt).Seconds()
	ev := []any{elapsed, eventType, data}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = r.file.Write(append(line, '\n'))
}

// FilePath returns the absolute path of the active .cast recording file.
func (r *AsciinemaRecorder) FilePath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.filePath
}

// Close flushes and closes the recording file.
func (r *AsciinemaRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.file == nil {
		return nil
	}
	r.closed = true
	return r.file.Close()
}
