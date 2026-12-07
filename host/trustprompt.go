package main

// The native "incoming connection" prompt with a trust choice (B3b, "Trusted
// devices in service mode"): what it says and how its result maps to an
// answer. The Win32 task dialog itself is in trustprompt_windows.go.

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// The trust prompt runs on a private desktop (securedesk_windows.go), like
// UAC's secure desktop: remote input and other programs can't reach it.
const promptDeskPrefix = "MyDeskPrompt-"

// promptDesks counts prompt desktops being shown by this process. While one
// is, remote input (and Ctrl+Alt+Del) is dropped and capture pauses.
var promptDesks atomic.Int32

func promptDesktopActive() bool { return promptDesks.Load() > 0 }

// isPromptDesktop: the input follower must never attach to such a desktop.
func isPromptDesktop(name string) bool { return strings.HasPrefix(name, promptDeskPrefix) }

// promptPausedMsg is the status the viewer sees while the prompt is shown.
const promptPausedMsg = "The PC user is answering a MyDesk prompt - screen and input paused"

// Button and radio button IDs of the trust prompt.
const (
	tpAllow  = 101
	tpView   = 102
	tpReject = 103

	tpDontTrust   = 200
	tpTrust1      = 201
	tpTrust7      = 207
	tpTrust30     = 230
	tpTrustAlways = 299
)

type tpChoice struct {
	id   int
	text string
}

var (
	trustPromptButtons = []tpChoice{{tpAllow, "Allow full control"}, {tpView, "View only"}, {tpReject, "Reject"}}
	trustPromptRadios  = []tpChoice{{tpDontTrust, "Don't trust"}, {tpTrust1, "Trust for 1 day"},
		{tpTrust7, "Trust for 7 days"}, {tpTrust30, "Trust for 30 days"}, {tpTrustAlways, "Always trust"}}
)

const (
	trustPromptTitle  = "MyDesk - incoming connection"
	trustPromptFooter = "A trusted device connects later without anyone accepting, even at the sign-in screen. Only trust your own devices."
	trustAlwaysText   = "Trust this device with no expiry?\n\n" +
		"It will connect without anyone accepting, even at the sign-in screen, until you remove it in MyDesk."
)

// trustPromptTexts is the instruction and content of the prompt, with the
// time left before it rejects by itself.
func trustPromptTexts(name, ip, deviceID string, left time.Duration) (instruction, content string) {
	instruction = name + " wants to connect to this PC"
	if addr := promptAddr(ip); addr != "" {
		content = "Address: " + addr + "\n"
	}
	secs := int((left + time.Second - 1) / time.Second)
	content += "Device ID " + formatID(deviceID) + "\n\n" + fmt.Sprintf("Rejecting automatically in %d s.", max(secs, 0))
	return instruction, content
}

// trustDialogAnswer maps the closed prompt (button pressed, radio button
// selected) to the answer. Anything but Allow or View rejects (closing the
// window, the timeout); a rejection never trusts. Always needs a second
// confirmation; without it the action still applies, untrusted.
func trustDialogAnswer(button, radio int, confirmAlways func() bool) askAnswer {
	var ans askAnswer
	switch button {
	case tpAllow:
		ans.action = "accept"
	case tpView:
		ans.action = "view"
	default:
		return askAnswer{action: "reject"}
	}
	switch radio {
	case tpTrust1:
		ans.trustDays = 1
	case tpTrust7:
		ans.trustDays = 7
	case tpTrust30:
		ans.trustDays = 30
	case tpTrustAlways:
		if confirmAlways != nil && confirmAlways() {
			ans.trustDays = -1
		}
	}
	return ans
}
