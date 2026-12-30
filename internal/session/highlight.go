package session

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sync"
)

// HighlightRule defines a user-configurable regex text highlighting rule for terminal output.
type HighlightRule struct {
	Name    string `json:"name"`
	Pattern string `json:"pattern"`
	Color   string `json:"color"` // "red", "yellow", "green", "cyan", "magenta", "blue"
	Enabled bool   `json:"enabled"`
}

// DefaultHighlightRules returns sensible built-in log/network highlighting presets.
func DefaultHighlightRules() []HighlightRule {
	return []HighlightRule{
		{Name: "Errors", Pattern: `\b(ERROR|FATAL|CRITICAL|PANIC|FAILED|FAIL)\b`, Color: "red", Enabled: true},
		{Name: "Warnings", Pattern: `\b(WARN|WARNING|DEPRECATED)\b`, Color: "yellow", Enabled: true},
		{Name: "Success", Pattern: `\b(OK|SUCCESS|SUCCEEDED|PASSED|READY)\b`, Color: "green", Enabled: true},
		{Name: "IPv4", Pattern: `\b(?:\d{1,3}\.){3}\d{1,3}\b`, Color: "cyan", Enabled: true},
	}
}

func ansiForColor(color string) string {
	switch color {
	case "red":
		return "\x1b[1;31m"
	case "yellow":
		return "\x1b[1;33m"
	case "green":
		return "\x1b[1;32m"
	case "cyan":
		return "\x1b[36m"
	case "magenta":
		return "\x1b[1;35m"
	case "blue":
		return "\x1b[1;34m"
	default:
		return "\x1b[1;33m"
	}
}

type compiledRule struct {
	re   *regexp.Regexp
	ansi string
}

// Highlighter injects ANSI color codes for regex matches in plain terminal output,
// automatically pausing inside alt-screen TUIs (vim, htop, mc, agy) and never
// modifying existing ANSI escape sequences.
type Highlighter struct {
	mu          sync.Mutex
	enabled     bool
	inAltScreen bool
	rules       []compiledRule
}

var (
	ansiSeqRe = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

	globalHighlightMu      sync.RWMutex
	globalHighlightEnabled = false
	globalHighlightRules   = DefaultHighlightRules()
)

// SetGlobalHighlightConfig updates the process-wide highlight rules used by newly created sessions.
func SetGlobalHighlightConfig(enabled bool, rules []HighlightRule) {
	globalHighlightMu.Lock()
	globalHighlightEnabled = enabled
	globalHighlightRules = append([]HighlightRule(nil), rules...)
	globalHighlightMu.Unlock()
}

// GetGlobalHighlightConfig returns the current process-wide highlight settings.
func GetGlobalHighlightConfig() (bool, []HighlightRule) {
	globalHighlightMu.RLock()
	defer globalHighlightMu.RUnlock()
	return globalHighlightEnabled, append([]HighlightRule(nil), globalHighlightRules...)
}

// ParseHighlightRulesJSON parses JSON-encoded rules, falling back to defaults on empty/error.
func ParseHighlightRulesJSON(raw string) []HighlightRule {
	if raw == "" {
		return DefaultHighlightRules()
	}
	var rules []HighlightRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil || len(rules) == 0 {
		return DefaultHighlightRules()
	}
	return rules
}

// NewHighlighter compiles enabled rules into a streaming Highlighter.
func NewHighlighter(enabled bool, rules []HighlightRule) *Highlighter {
	h := &Highlighter{enabled: enabled}
	h.UpdateRules(enabled, rules)
	return h
}

func (h *Highlighter) UpdateRules(enabled bool, rules []HighlightRule) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.enabled = enabled
	h.rules = h.rules[:0]
	for _, r := range rules {
		if !r.Enabled || r.Pattern == "" {
			continue
		}
		if re, err := regexp.Compile(r.Pattern); err == nil {
			h.rules = append(h.rules, compiledRule{
				re:   re,
				ansi: ansiForColor(r.Color),
			})
		}
	}
}

// Process highlights plain text portions of p while tracking alt-screen transitions.
func (h *Highlighter) Process(p []byte) []byte {
	if h == nil || len(p) == 0 {
		return p
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	// Track alt-screen enter/exit so full-screen TUIs are never altered
	if bytes.Contains(p, []byte("\x1b[?1049h")) || bytes.Contains(p, []byte("\x1b[?47h")) {
		h.inAltScreen = true
	}
	if bytes.Contains(p, []byte("\x1b[?1049l")) || bytes.Contains(p, []byte("\x1b[?47l")) {
		h.inAltScreen = false
	}

	if !h.enabled || h.inAltScreen || len(h.rules) == 0 {
		return p
	}

	// Split around existing ANSI escape sequences so we never corrupt escape codes
	locs := ansiSeqRe.FindAllIndex(p, -1)
	if len(locs) == 0 {
		return h.highlightPlain(p)
	}

	var out bytes.Buffer
	out.Grow(len(p) + 32)
	pos := 0
	for _, loc := range locs {
		if loc[0] > pos {
			out.Write(h.highlightPlain(p[pos:loc[0]]))
		}
		out.Write(p[loc[0]:loc[1]])
		pos = loc[1]
	}
	if pos < len(p) {
		out.Write(h.highlightPlain(p[pos:]))
	}
	return out.Bytes()
}

func (h *Highlighter) highlightPlain(plain []byte) []byte {
	cur := plain
	for _, r := range h.rules {
		if !r.re.Match(cur) {
			continue
		}
		ansiPrefix := []byte(r.ansi)
		ansiReset := []byte("\x1b[0m")
		cur = r.re.ReplaceAllFunc(cur, func(m []byte) []byte {
			res := make([]byte, 0, len(ansiPrefix)+len(m)+len(ansiReset))
			res = append(res, ansiPrefix...)
			res = append(res, m...)
			res = append(res, ansiReset...)
			return res
		})
	}
	return cur
}

// getHighlighter returns the session's active Highlighter (if any).
func (s *Session) getHighlighter() *Highlighter {
	if s == nil {
		return nil
	}
	s.highlightMu.RLock()
	defer s.highlightMu.RUnlock()
	return s.highlighter
}

// SetHighlightConfig updates regex highlighting on this session.
func (s *Session) SetHighlightConfig(enabled bool, rules []HighlightRule) {
	if s == nil {
		return
	}
	s.highlightMu.Lock()
	if s.highlighter == nil {
		s.highlighter = NewHighlighter(enabled, rules)
	} else {
		s.highlighter.UpdateRules(enabled, rules)
	}
	s.highlightMu.Unlock()
}
