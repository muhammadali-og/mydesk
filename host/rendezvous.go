package main

// Connection to mydesk-server: registration (ID bound to our key), presence,
// and incoming connection requests. Spec: docs/PROTOCOL_V2.md A2.

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type rendezvous struct {
	srv *server

	mu        sync.Mutex
	connected bool
	lastErr   string
	restart   chan struct{}
}

func newRendezvous(s *server) *rendezvous {
	return &rendezvous{srv: s, restart: make(chan struct{}, 1)}
}

// wsBase turns "https://x.y" into "wss://x.y" (also accepts ws/wss/http).
func wsBase(server string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(server), "/"))
	if err != nil || u.Host == "" {
		return "", errors.New("invalid server URL")
	}
	switch u.Scheme {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", errors.New("server URL must start with https:// or http://")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

func (rv *rendezvous) status() (bool, string) {
	rv.mu.Lock()
	defer rv.mu.Unlock()
	return rv.connected, rv.lastErr
}

func (rv *rendezvous) setStatus(ok bool, err string) {
	rv.mu.Lock()
	rv.connected, rv.lastErr = ok, err
	rv.mu.Unlock()
}

// reconnect drops the current server connection so new settings apply.
func (rv *rendezvous) reconnect() {
	select {
	case rv.restart <- struct{}{}:
	default:
	}
}

func (rv *rendezvous) run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		cfg := rv.srv.auth.config()
		if cfg.ServerURL == "" {
			rv.setStatus(false, "")
			select {
			case <-ctx.Done():
				return
			case <-rv.restart:
				continue
			}
		}
		cctx, cancel := context.WithCancel(ctx)
		go func() {
			select {
			case <-rv.restart:
				cancel()
			case <-cctx.Done():
			}
		}()
		start := time.Now()
		err := rv.session(cctx, cfg)
		cancel()
		rv.setStatus(false, errString(err))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			rv.srv.logf("server connection: %v", err)
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		sleepCtx(ctx, backoff)
		backoff = min(backoff*2, 30*time.Second)
	}
}

func errString(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	return err.Error()
}

type hostMsg struct {
	T     string `json:"t"`
	Nonce string `json:"nonce"`
	ID    string `json:"id"`
	Msg   string `json:"msg"`
	Sid   string `json:"sid"`
	From  struct {
		IP   string `json:"ip"`
		Name string `json:"name"`
	} `json:"from"`
}

// session runs one registered connection until it fails.
func (rv *rendezvous) session(ctx context.Context, cfg Config) error {
	base, err := wsBase(cfg.ServerURL)
	if err != nil {
		return err
	}
	dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
	ws, _, err := websocket.Dial(dctx, base+"/host", nil)
	dcancel()
	if err != nil {
		return errors.New("cannot reach server: " + shortErr(err))
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 10)
	id := rv.srv.ident

	send := func(v any) error {
		b, _ := json.Marshal(v)
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return ws.Write(wctx, websocket.MessageText, b)
	}
	read := func(timeout time.Duration) (*hostMsg, error) {
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		_, data, err := ws.Read(rctx)
		if err != nil {
			return nil, err
		}
		var m hostMsg
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		if m.T == "error" {
			return nil, errors.New("server: " + m.Msg)
		}
		return &m, nil
	}

	if err := send(map[string]string{"t": "register", "pub": b64.EncodeToString(id.spki),
		"name": rv.srv.deviceName(), "key": cfg.ServerKey, "ver": version}); err != nil {
		return err
	}
	m, err := read(15 * time.Second)
	if err != nil {
		return err
	}
	nonce, err := b64.DecodeString(m.Nonce)
	if m.T != "challenge" || err != nil || len(nonce) != 32 {
		return errors.New("unexpected server reply")
	}
	sig, err := id.signRaw(append([]byte("mydesk-register-v1"), nonce...))
	if err != nil {
		return err
	}
	if err := send(map[string]string{"t": "prove", "sig": b64.EncodeToString(sig)}); err != nil {
		return err
	}
	if m, err = read(15 * time.Second); err != nil {
		return err
	}
	if m.T != "registered" || len(m.ID) != 9 {
		return errors.New("registration failed")
	}
	if cfg.DeviceID != m.ID {
		newID := m.ID
		if err := rv.srv.auth.update(func(c *Config) error { c.DeviceID = newID; return nil }); err != nil {
			rv.srv.logf("save device id: %v", err)
		}
	}
	rv.setStatus(true, "")
	rv.srv.logf("registered with %s as ID %s", cfg.ServerURL, formatID(m.ID))

	for {
		m, err := read(90 * time.Second)
		if err != nil {
			return err
		}
		switch m.T {
		case "ping":
			if err := send(map[string]string{"t": "pong"}); err != nil {
				return err
			}
		case "incoming":
			if m.Sid != "" && len(m.Sid) <= 64 {
				go rv.srv.handleIncoming(ctx, base, m.Sid, m.From.IP, m.From.Name)
			}
		}
	}
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}

// formatID renders 123456789 as "123 456 789" and 1234567890 as "1 234 567 890".
func formatID(id string) string {
	switch len(id) {
	case 9:
		return id[:3] + " " + id[3:6] + " " + id[6:]
	case 10:
		return id[:1] + " " + id[1:4] + " " + id[4:7] + " " + id[7:]
	}
	return id
}
