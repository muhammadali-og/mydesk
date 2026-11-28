package main

import (
	"sync"
	"time"
)

type chatMsg struct {
	N    int64  `json:"n"`
	Sid  string `json:"sid"`
	Name string `json:"name"`
	From string `json:"from"` // "remote" or "local"
	Text string `json:"text"`
	Ts   int64  `json:"ts"`
}

// chatHub keeps recent chat messages for the local control window.
type chatHub struct {
	mu   sync.Mutex
	seq  int64
	msgs []chatMsg
}

const chatKeep = 500

func (h *chatHub) add(sid, name, from, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	h.msgs = append(h.msgs, chatMsg{N: h.seq, Sid: sid, Name: name, From: from, Text: text, Ts: time.Now().Unix()})
	if len(h.msgs) > chatKeep {
		h.msgs = h.msgs[len(h.msgs)-chatKeep:]
	}
}

func (h *chatHub) since(n int64) []chatMsg {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []chatMsg{}
	for _, m := range h.msgs {
		if m.N > n {
			out = append(out, m)
		}
	}
	return out
}

func (h *chatHub) last() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seq
}
