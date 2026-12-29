package main

import "time"

// The notification shown on the PC when a session starts (ROADMAP #6).
// Trusted devices and the unattended password connect with nobody clicking
// Accept, so the person at the PC must at least see that a session began.

// connectNotice returns the notification for a new session, or ok=false
// when none is needed: a resume continues a session that was already
// announced, and an interactive session was just accepted at the PC.
func connectNotice(info sessionInfo) (title, text string, ok bool) {
	var how string
	switch info.Mode {
	case "resume", "interactive":
		return "", "", false
	case "trusted":
		how = "Trusted device: nobody had to accept. "
	case "password":
		how = "Signed in with the password. "
	case "support":
		how = "Signed in with your support code, which no longer works. "
	}
	// The title is fixed: the name comes from the viewer, and a long one
	// would push "connected" out of the 63-character title.
	name := []rune(info.Name)
	if len(name) > 40 {
		name = append(name[:39], '…')
	}
	who := "A device"
	if len(name) > 0 {
		who = "“" + string(name) + "”"
	}
	access := "full control"
	if info.Perm.Admin {
		access += " with administrator access"
	}
	if !info.Perm.Input {
		access = "view only"
	}
	return "MyDesk: a device connected", who + " is connected (" + access + "). " + how + "Open MyDesk to see or end the session.", true
}

const guessNoticeGap = 10 * time.Minute

// notice shows a notification to the person at the PC (nothing in console mode).
func (s *server) notice(title, text string) {
	if s.noticeHook != nil {
		s.noticeHook(title, text)
	} else if f := s.onConnect.Load(); f != nil {
		go (*f)(title, text)
	}
}

// guessNotice tells the PC user that sign-in was locked after repeated wrong
// passwords or codes: with an ID alone anyone can try.
func (s *server) guessNotice(ip string) {
	if s.guessLog.allow(ip) {
		s.notice("MyDesk: wrong passwords", "Someone keeps trying to connect with a wrong password or code, so MyDesk is blocking them for a while. "+
			"If it wasn't you, set a new password and turn on two-step codes in Settings.")
	}
}
