package main

import (
	"regexp"
	"time"
)

// Incoming connection history: devices that connected to this PC.

const maxHistory = 30

type historyEntry struct {
	ID       string `json:"id"` // UNVERIFIED claim by the client (see parseFromID); may be ""
	Name     string `json:"name"`
	TS       int64  `json:"ts"`
	Mode     string `json:"mode"` // "password" | "interactive" | "resume" | "trusted" | "support"
	ViewOnly bool   `json:"view_only"`
}

var fromIDRe = regexp.MustCompile(`^[1-9][0-9]{9}$`)

// parseFromID validates the client-supplied `from` ID. The ID is only an
// UNVERIFIED claim (the auth message does not prove it); it is a convenience
// for connecting back, and connecting back verifies the real host key anyway.
func parseFromID(s string) string {
	if fromIDRe.MatchString(s) {
		return s
	}
	return ""
}

// addHistory returns a new list with e first, replacing an older entry with
// the same key (id if set, else name), capped at maxHistory. h is not mutated.
func addHistory(h []historyEntry, e historyEntry) []historyEntry {
	same := func(o historyEntry) bool {
		if e.ID != "" {
			return o.ID == e.ID
		}
		return o.ID == "" && o.Name == e.Name
	}
	out := make([]historyEntry, 0, len(h)+1)
	out = append(out, e)
	for _, o := range h {
		if !same(o) && len(out) < maxHistory {
			out = append(out, o)
		}
	}
	return out
}

// clearHistory empties the incoming connection history (in the desktop
// helper through the service).
func (s *server) clearHistory() error {
	if op := s.getServiceOp(); op != nil {
		_, err := op("history_clear", "", 0)
		s.auth.reloadNow()
		return err
	}
	return s.auth.update(func(c *Config) error {
		c.History = nil
		return nil
	})
}

// recordHistory persists a successful incoming connection.
func (s *server) recordHistory(from, name, mode string, viewOnly bool) {
	e := historyEntry{ID: parseFromID(from), Name: name, TS: time.Now().Unix(), Mode: mode, ViewOnly: viewOnly}
	if err := s.auth.update(func(c *Config) error {
		c.History = addHistory(c.History, e)
		return nil
	}); err != nil {
		s.logf("history: %v", err)
	}
}
