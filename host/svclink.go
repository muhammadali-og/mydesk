package main

// Session plumbing between the SYSTEM service and the desktop helper (service
// mode). Platform independent so it can be tested over net.Pipe; the named
// pipe, process and token handling is in service_windows.go/helper_windows.go.

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// ctrlMsg is a control message on stream 0.
//
//	service -> helper: ask {rid,name,ip}, status {connected,error}
//	helper -> service: answer {rid,action}, sas
type ctrlMsg struct {
	T         string `json:"t"`
	Rid       string `json:"rid,omitempty"`
	Name      string `json:"name,omitempty"`
	IP        string `json:"ip,omitempty"`
	Action    string `json:"action,omitempty"`
	Connected bool   `json:"connected,omitempty"`
	Error     string `json:"error,omitempty"`
}

// rawChannel is the client side of a forwarded session (*secureChannel).
type rawChannel interface {
	Recv(ctx context.Context) (byte, []byte, error)
	Send(ctx context.Context, inner byte, payload []byte) error
}

// fsWorker runs file operations with the signed-in user's rights.
type fsWorker interface {
	do(fn func())
	stop()
}

const sasMinGap = 2 * time.Second

// ---------- service side ----------

// svcLink is the service's connection to the current desktop helper.
type svcLink struct {
	srv *server
	sas func() error // Ctrl+Alt+Del (SendSAS); nil in tests

	mu      sync.Mutex
	pc      *pipeConn
	asks    map[string]chan string
	lastSAS time.Time
}

func newSvcLink(srv *server, sas func() error) *svcLink {
	return &svcLink{srv: srv, sas: sas, asks: map[string]chan string{}}
}

// attach makes pc the current helper connection. Call before pc.run.
func (l *svcLink) attach(pc *pipeConn) {
	pc.onCtrl = l.handleCtrl
	l.mu.Lock()
	l.pc = pc
	l.mu.Unlock()
}

func (l *svcLink) detach(pc *pipeConn) {
	l.mu.Lock()
	if l.pc == pc {
		l.pc = nil
	}
	l.mu.Unlock()
}

func (l *svcLink) current() *pipeConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pc
}

// handleCtrl runs on the pipe reader and must not block.
func (l *svcLink) handleCtrl(b []byte) {
	var m ctrlMsg
	if json.Unmarshal(b, &m) != nil {
		return
	}
	switch m.T {
	case "answer":
		l.mu.Lock()
		ch := l.asks[m.Rid]
		l.mu.Unlock()
		if ch != nil {
			select {
			case ch <- m.Action:
			default:
			}
		}
	case "sas":
		l.mu.Lock()
		ok := l.sas != nil && time.Since(l.lastSAS) >= sasMinGap
		if ok {
			l.lastSAS = time.Now()
		}
		l.mu.Unlock()
		if ok {
			go func() {
				if err := l.sas(); err != nil {
					l.srv.logf("Ctrl+Alt+Del: %v", err)
				} else {
					l.srv.logf("Ctrl+Alt+Del sent")
				}
			}()
		}
	}
}

// ask lets the helper show the "incoming connection" prompt to the PC user.
func (l *svcLink) ask(ctx context.Context, name, ip string) string {
	pc := l.current()
	if pc == nil {
		return "reject"
	}
	rid := newSID()
	ch := make(chan string, 1)
	l.mu.Lock()
	l.asks[rid] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.asks, rid)
		l.mu.Unlock()
	}()
	if pc.sendCtrl(ctrlMsg{T: "ask", Rid: rid, Name: name, IP: ip}) != nil {
		return "reject"
	}
	t := time.NewTimer(approvalTimeout + 5*time.Second)
	defer t.Stop()
	select {
	case a := <-ch:
		if a == "accept" || a == "view" {
			return a
		}
	case <-t.C:
	case <-ctx.Done():
	case <-pc.closed:
	}
	return "reject"
}

// forward carries an authenticated session between the client's encrypted
// channel and the helper until either side ends it.
func (l *svcLink) forward(ctx context.Context, ch rawChannel, info sessionInfo) {
	pc := l.current()
	var st *pipeStream
	var err error
	if pc != nil {
		st, err = pc.open(info)
	}
	if pc == nil || err != nil {
		b, _ := json.Marshal(map[string]string{"t": "error", "msg": "The desktop of this PC is not available right now. Try again in a moment."})
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ch.Send(sctx, innerJSON, b)
		cancel()
		return
	}
	defer st.Close()
	l.srv.logf("session %s (%s) handed to the desktop helper", info.Name, info.IP)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // client -> helper
		defer cancel()
		for {
			inner, data, err := ch.Recv(ctx)
			if err != nil || st.send(inner, data) != nil {
				return
			}
		}
	}()
	for { // helper -> client
		inner, data, err := st.Recv(ctx)
		if err != nil {
			return
		}
		wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
		err = ch.Send(wctx, inner, data)
		wcancel()
		if err != nil {
			return
		}
	}
}

// statusLoop keeps the helper's control window informed about the server
// connection (which only the service has).
func (l *svcLink) statusLoop(ctx context.Context, rv *rendezvous) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if pc := l.current(); pc != nil {
			ok, e := rv.status()
			_ = pc.sendCtrl(ctrlMsg{T: "status", Connected: ok, Error: e})
		}
	}
}

// ---------- helper side ----------

// serveHelperConn runs sessions handed over by the service until the pipe
// closes.
func serveHelperConn(ctx context.Context, srv *server, pc *pipeConn) error {
	pc.onOpen = func(st *pipeStream, info sessionInfo) {
		defer st.Close()
		info.Name, info.Relay = cleanName(info.Name), true
		srv.runSession(ctx, st, info)
	}
	pc.onCtrl = func(b []byte) {
		var m ctrlMsg
		if json.Unmarshal(b, &m) != nil {
			return
		}
		switch m.T {
		case "ask":
			go func() {
				ans := srv.askUser(ctx, cleanName(m.Name), m.IP)
				_ = pc.sendCtrl(ctrlMsg{T: "answer", Rid: m.Rid, Action: ans})
			}()
		case "status":
			if srv.rv != nil {
				srv.rv.setStatus(m.Connected, m.Error)
			}
		}
	}
	srv.sas = func() error { return pc.sendCtrl(ctrlMsg{T: "sas"}) }
	return pc.run()
}
