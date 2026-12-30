package session

// WorkerHandle abstracts an out-of-process `pac --worker=session` child process
// so Session can delegate lifecycle, resize, recording, and serial controls
// without importing internal/worker.
type WorkerHandle interface {
	SessionID() string
	Resize(rows, cols int) error
	SetSerialBaudRate(baud int) error
	StartRecording(dir string, cols, rows int) error
	StopRecording() error
	NotifyDirectory(path string) error
	SetHighlightConfig(enabled bool, rules []HighlightRule) error
	IsAlive() bool
	Close() error
}

// SetWorkerRecordingState updates the cached recording state reported by a worker process.
func (s *Session) SetWorkerRecordingState(recording bool, path string) {
	if s == nil {
		return
	}
	s.recorderMu.Lock()
	s.workerRecording = recording
	if recording {
		s.workerRecordPath = path
	} else if path != "" {
		s.workerRecordPath = path
	}
	s.recorderMu.Unlock()
}
