package main

import (
	"fmt"
	"time"
)

// Ending forgotten sessions: the idle timeout and "lock this PC when a
// remote session ends" (Settings; -idle-minutes and -lock-on-end for the service).

const idleWarn = time.Minute // the viewer is told this long before

var idleChoices = map[int]bool{0: true, 5: true, 15: true, 30: true, 60: true, 240: true}

func (ss *session) touch() { ss.active.Store(ss.srv.auth.now().Unix()) }

// idleLoop ends the session once nobody used it for the configured time.
// The setting is read every round, so a change applies to open sessions.
func (ss *session) idleLoop() {
	ss.touch()
	t := time.NewTicker(ss.srv.idleTick)
	defer t.Stop()
	warned := false
	for {
		select {
		case <-ss.ctx.Done():
			return
		case <-t.C:
		}
		limit := time.Duration(ss.srv.auth.config().IdleMin) * time.Minute
		idle := ss.srv.auth.now().Sub(time.Unix(ss.active.Load(), 0))
		switch {
		case limit > 0 && idle >= limit:
			ss.srv.logf("session %s (%s) ended: idle for %d minutes", ss.info.Name, ss.info.IP, int(limit.Minutes()))
			ss.end(fmt.Sprintf("nothing happened for %d minutes", int(limit.Minutes())))
			return
		case limit > 0 && idle >= limit-idleWarn:
			if !warned {
				warned = true
				ss.sendJSON(map[string]string{"t": "status", "msg": "This session ends in a minute because nothing is happening. Move the mouse or press a key to stay."})
			}
		case warned:
			warned = false
			ss.sendJSON(map[string]string{"t": "status", "msg": ""})
		}
	}
}

// lockOnEnd locks the PC after a session that could control it. A dropped
// connection may still be resumed, and in the normal (not service) mode a
// locked PC can't be reached, so that waits until resuming is impossible.
func (s *server) lockOnEnd(ss *session) {
	if !s.auth.config().LockOnEnd || !ss.permissions().Input || ss.byHost.Load() {
		return // whoever ended it from the PC is sitting there
	}
	lock := func() {
		if len(s.listSessions()) == 0 {
			s.logf("locking this PC: the remote session ended")
			s.lockPC()
		}
	}
	if ss.normal.Load() || ss.info.link == nil {
		lock()
		return
	}
	time.AfterFunc(resumeGrace+5*time.Second, lock)
}
