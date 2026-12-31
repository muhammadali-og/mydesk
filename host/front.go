package main

// The front process of service mode, helper side. `mydesk.exe` run by the
// signed-in user is the window, the tray icon and the "someone is connected"
// bar; it holds one request open here for as long as it lives. When that
// request ends, for whatever reason (Quit, End task, a crash), every remote
// session ends with it: nobody can be connected while nothing on the screen
// says so. End task also stops the service, as Exit does: whoever ends MyDesk
// wants it gone. At the sign-in screen no front runs and sessions don't need one.

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"
)

// frontSession is what the bar shows of one session.
type frontSession struct {
	Sid     string `json:"sid"`
	Name    string `json:"name"`
	Control bool   `json:"control"` // false: it only watches
	Admin   bool   `json:"admin"`   // it may also answer Windows' own prompts
	Since   int64  `json:"since,omitempty"` // unix seconds
}

// frontState is one line of the stream: sent at the start and on each change.
type frontState struct {
	ID       string         `json:"id"`
	Sessions []frontSession `json:"sessions"`
}

const (
	frontPoll    = 250 * time.Millisecond
	frontRestart = 5 * time.Second // pause between two attempts to start the front
	frontMissing = 6               // attempts in a row until sessions end: nothing on the screen shows them
)

func (s *server) frontState() frontState {
	st := frontState{ID: s.p2pID, Sessions: []frontSession{}}
	list := s.listSessions()
	sort.Slice(list, func(i, j int) bool { return list[i].since.Before(list[j].since) })
	for _, ss := range list {
		p := ss.permissions()
		st.Sessions = append(st.Sessions, frontSession{Sid: ss.sid, Name: ss.info.Name, Control: p.Input, Admin: p.Admin, Since: ss.since.Unix()})
	}
	return st
}

// handleFront streams the state to the front process until it goes away.
func (u *localUI) handleFront(w http.ResponseWriter, r *http.Request) {
	u.fronts.Add(1)
	u.frontQuit.Store(false)
	pid, _ := strconv.Atoi(r.Header.Get(frontPIDHeader))
	endTask := watchEndTask(uint32(pid))
	defer func() {
		if u.fronts.Load() == 1 && !signingOut() { // signing out: the viewer may come back by itself
			u.srv.endAllSessions("MyDesk was closed on this PC")
		}
		ended := !u.frontQuit.Load() && endTask()
		if ended {
			u.frontQuit.Store(true) // don't start it again
		}
		u.fronts.Add(-1)
		if !ended {
			return
		}
		time.Sleep(time.Second) // Windows may only now say that it is signing out
		if signingOut() {
			return
		}
		u.srv.logf("End task: MyDesk stops until it is opened again")
		u.srv.waitNoSessions(goodbyeWait)
		if err := u.stopService(); err != nil {
			u.srv.logf("%v", err)
		}
	}()
	rc := http.NewResponseController(w)
	t := time.NewTicker(frontPoll)
	defer t.Stop()
	for last := ""; ; {
		b, _ := json.Marshal(u.srv.frontState())
		if string(b) != last {
			last = string(b)
			if _, err := w.Write(append(b, '\n')); err != nil || rc.Flush() != nil {
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
		}
	}
}

// handleFrontQuit: the user is closing the front on purpose, so it isn't
// started again until the next remote session. It answers once the viewers
// were told: Exit stops the service next.
func (u *localUI) handleFrontQuit(w http.ResponseWriter, r *http.Request) {
	u.frontQuit.Store(true)
	u.srv.endAllSessions("MyDesk was closed on this PC")
	u.srv.waitNoSessions(goodbyeWait)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// keepFront starts the front whenever it is missing, every pause. When it
// can't be started although someone is signed in, the sessions end.
func (u *localUI) keepFront(ctx context.Context, pause time.Duration, signedIn func() bool, start func() error) {
	missing := 0
	for ctx.Err() == nil {
		if n := len(u.srv.listSessions()); u.fronts.Load() == 0 && (!u.frontQuit.Load() || n > 0) {
			if missing++; n == 0 || !signedIn() {
				missing = 0
			} else if missing > frontMissing {
				u.srv.endAllSessions("MyDesk's window can't be started on this PC")
			}
			_ = start()
			sleepCtx(ctx, pause)
			continue
		}
		missing = 0
		sleepCtx(ctx, time.Second)
	}
}

const goodbyeWait = 2 * time.Second // for the viewers to be told

func (s *server) waitNoSessions(most time.Duration) {
	for end := time.Now().Add(most); len(s.listSessions()) > 0 && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
}

// endAllSessions disconnects everyone, as the PC user's Disconnect does.
func (s *server) endAllSessions(why string) {
	for _, ss := range s.listSessions() {
		s.logf("ending the session of %s: %s", ss.info.Name, why)
		go ss.disconnectByHost()
	}
}
