package worker

import (
	"bufio"
	"encoding/json"
	"io"
	"sync"

	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
)

// Command types sent from parent GUI process to session worker.
const (
	CmdStart       = "start"
	CmdResize      = "resize"
	CmdSetBaud     = "set_baud"
	CmdRecordStart = "record_start"
	CmdRecordStop  = "record_stop"
	CmdNotifyDir   = "notify_dir"
	CmdHighlight   = "highlight"
	CmdPing        = "ping"
	CmdClose       = "close"
)

// Event types sent from session worker to parent GUI process.
const (
	EvtReady         = "ready"
	EvtExit          = "exit"
	EvtDirChanged    = "dir_changed"
	EvtOSC52         = "osc52"
	EvtFocusTracking = "focus_tracking"
	EvtRecordStarted = "record_started"
	EvtRecordStopped = "record_stopped"
	EvtStall         = "stall"
	EvtRecovered     = "recovered"
	EvtCmdDone       = "cmd_done"
	EvtError         = "error"
	EvtPong          = "pong"
)

// Command is an NDJSON control message sent from parent to worker.
type Command struct {
	Type             string                  `json:"type"`
	Host             *storage.Host           `json:"host,omitempty"`
	Title            string                  `json:"title,omitempty"`
	LogsDir          string                  `json:"logs_dir,omitempty"`
	Rows             int                     `json:"rows,omitempty"`
	Cols             int                     `json:"cols,omitempty"`
	BaudRate         int                     `json:"baud_rate,omitempty"`
	Dir              string                  `json:"dir,omitempty"`
	Path             string                  `json:"path,omitempty"`
	HighlightEnabled bool                    `json:"highlight_enabled,omitempty"`
	HighlightRules   []session.HighlightRule `json:"highlight_rules,omitempty"`
}

// Event is an NDJSON event message sent from worker to parent.
type Event struct {
	Type     string `json:"type"`
	ID       string `json:"id,omitempty"`
	Error    string `json:"error,omitempty"`
	Path     string `json:"path,omitempty"`
	Target   string `json:"target,omitempty"`
	Text     string `json:"text,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	Enabled  bool   `json:"enabled,omitempty"`
}

// Encoder writes thread-safe NDJSON messages.
type Encoder struct {
	mu sync.Mutex
	w  io.Writer
}

func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

func (e *Encoder) Send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	e.mu.Lock()
	defer e.mu.Unlock()
	_, err = e.w.Write(data)
	return err
}

// NewScanner returns a bufio.Scanner configured for large NDJSON control messages.
func NewScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return s
}
