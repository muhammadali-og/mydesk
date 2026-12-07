package main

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
	if !info.Perm.Input {
		access = "view only"
	}
	return "MyDesk: a device connected", who + " is connected (" + access + "). " + how + "Open MyDesk to see or end the session.", true
}
