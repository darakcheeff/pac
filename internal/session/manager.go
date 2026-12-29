package session

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/darakcheeff/pac/internal/storage"
)

// SearchMatch represents a found line in global session search
type SearchMatch struct {
	SessionID  string `json:"session_id"`
	HostName   string `json:"host_name"`
	LineNumber int    `json:"line_number"`
	LineText   string `json:"line_text"`
}

// Manager maintains registry of all open active sessions
type Manager struct {
	sessions map[string]*Session
	store    *storage.Store
	mu       sync.RWMutex
}

func NewManager(store *storage.Store) *Manager {
	return &Manager{
		sessions: make(map[string]*Session),
		store:    store,
	}
}

// Register adds session to manager
func (m *Manager) Register(sess *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[sess.ID] = sess
}

// Unregister removes the session from the registry and closes it asynchronously
// so callers on the GTK main thread never block waiting for network/worker shutdown.
func (m *Manager) Unregister(sessionID string) {
	m.mu.Lock()
	sess, exists := m.sessions[sessionID]
	if exists {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()

	if exists && sess != nil {
		go func() {
			_ = sess.Close()
		}()
	}
}

// Detach removes a session from the registry without closing it (used when swapping a placeholder session).
func (m *Manager) Detach(sessionID string) {
	m.mu.Lock()
	delete(m.sessions, sessionID)
	m.mu.Unlock()
}

// Get returns session by ID
func (m *Manager) Get(sessionID string) *Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[sessionID]
}

// GetAll returns slice of all active sessions
func (m *Manager) GetAll() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var result []*Session
	for _, s := range m.sessions {
		result = append(result, s)
	}
	return result
}

// BroadcastInput sends input string to all active sessions or filtered by sessionIDs
func (m *Manager) BroadcastInput(input string, sessionIDs []string) int {
	targetMap := make(map[string]bool)
	for _, id := range sessionIDs {
		targetMap[id] = true
	}

	m.mu.RLock()
	var targets []*Session
	for id, s := range m.sessions {
		if len(targetMap) == 0 || targetMap[id] {
			targets = append(targets, s)
		}
	}
	m.mu.RUnlock()

	var count int32
	var wg sync.WaitGroup
	for _, s := range targets {
		wg.Add(1)
		go func(sess *Session) {
			defer wg.Done()
			if err := sess.SendInput(input); err == nil {
				atomic.AddInt32(&count, 1)
			}
		}(s)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
	}
	return int(atomic.LoadInt32(&count))
}

// GlobalSearch performs full-text search across scrollback buffers of all active sessions
func (m *Manager) GlobalSearch(ctx context.Context, query string, caseSensitive bool) []SearchMatch {
	if query == "" {
		return nil
	}

	m.mu.RLock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.RUnlock()

	var results []SearchMatch
	searchQ := query
	if !caseSensitive {
		searchQ = strings.ToLower(query)
	}

	for _, s := range sessions {
		select {
		case <-ctx.Done():
			return results
		default:
		}

		text := s.GetScrollbackText()
		lines := strings.Split(text, "\n")
		for idx, line := range lines {
			cmpLine := line
			if !caseSensitive {
				cmpLine = strings.ToLower(line)
			}

			if strings.Contains(cmpLine, searchQ) {
				results = append(results, SearchMatch{
					SessionID:  s.ID,
					HostName:   s.Title,
					LineNumber: idx + 1,
					LineText:   strings.TrimSpace(line),
				})
			}
		}
	}

	return results
}

// CloseAll closes all open sessions concurrently with a bounded deadline so exit never hangs.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	sessions := m.sessions
	m.sessions = make(map[string]*Session)
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range sessions {
		if s == nil {
			continue
		}
		wg.Add(1)
		go func(sess *Session) {
			defer wg.Done()
			_ = sess.Close()
		}(s)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}
