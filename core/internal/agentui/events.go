package agentui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// notifyUIStateChanged broadcasts a non-blocking state change event to all
// connected settings-page SSE subscribers so the UI updates in real time.
func (s *Server) notifyUIStateChanged(reason string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		trimmed = "updated"
	}
	s.uiEventsMu.Lock()
	defer s.uiEventsMu.Unlock()
	if s.uiEventsClosed || len(s.uiEventSubs) == 0 {
		return
	}
	for ch := range s.uiEventSubs {
		select {
		case ch <- trimmed:
		default:
			// Drop redundant bursts when a subscriber already has a pending notification.
		}
	}
}

func (s *Server) closeUIEvents() {
	s.uiEventsMu.Lock()
	if s.uiEventsClosed {
		s.uiEventsMu.Unlock()
		return
	}
	s.uiEventsClosed = true
	for ch := range s.uiEventSubs {
		close(ch)
		delete(s.uiEventSubs, ch)
	}
	s.uiEventsMu.Unlock()
}

func (s *Server) subscribeUIEvents() (chan string, func()) {
	ch := make(chan string, 4)
	s.uiEventsMu.Lock()
	if s.uiEventsClosed {
		close(ch)
		s.uiEventsMu.Unlock()
		return ch, func() {}
	}
	if s.uiEventSubs == nil {
		s.uiEventSubs = make(map[chan string]struct{})
	}
	s.uiEventSubs[ch] = struct{}{}
	s.uiEventsMu.Unlock()

	return ch, func() {
		s.uiEventsMu.Lock()
		if _, exists := s.uiEventSubs[ch]; exists {
			delete(s.uiEventSubs, ch)
			close(ch)
		}
		s.uiEventsMu.Unlock()
	}
}

// handleUIEvents serves a same-origin Server-Sent Events stream for the local
// settings page so client connects/disconnects, Hub bindings, and one-click
// authorizations appear immediately without manual page reloads.
func (s *Server) handleUIEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "streaming is not supported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	_, _ = fmt.Fprint(w, "event: ready\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	ch, unsubscribe := s.subscribeUIEvents()
	defer unsubscribe()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case reason, open := <-ch:
			if !open {
				return
			}
			payload, err := json.Marshal(map[string]any{
				"reason": reason,
				"ts":     time.Now().UTC().Format(time.RFC3339),
			})
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: state_changed\ndata: %s\n\n", payload)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}
