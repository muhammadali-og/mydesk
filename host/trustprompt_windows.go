//go:build windows

package main

// The trust prompt as a Win32 task dialog (comctl32 v6, enabled by the
// manifest in winres/winres.json). Texts and result mapping: trustprompt.go.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	comctl32             = syscall.NewLazyDLL("comctl32.dll")
	pTaskDialogIndirect  = comctl32.NewProc("TaskDialogIndirect")
	pSendMessageW        = user32.NewProc("SendMessageW")
	pSetWindowPos        = user32.NewProc("SetWindowPos")
	pSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

const (
	tdnCreated       = 0 // TDN_CREATED
	tdnButtonClicked = 2 // TDN_BUTTON_CLICKED
	tdnTimer         = 4 // TDN_TIMER

	// A key typed when the prompt appears must not answer it: nothing does
	// for this long.
	promptGrace = time.Second

	tdmClickButton       = 0x400 + 102 // TDM_CLICK_BUTTON
	tdmUpdateElementText = 0x400 + 114 // TDM_UPDATE_ELEMENT_TEXT
	tdeContent           = 0           // TDE_CONTENT

	tdfAllowDialogCancellation = 0x0008
	tdfCallbackTimer           = 0x0800
	tdfSizeToContent           = 0x01000000

	tdWarningIcon     = 0xFFFF // MAKEINTRESOURCE(-1)
	tdInformationIcon = 0xFFFD // MAKEINTRESOURCE(-3)

	swpNoSize = 0x0001
	swpNoMove = 0x0002
)

// tdPrompt is the state of one open dialog, reached from the callback
// through lpCallbackData.
type tdPrompt struct {
	*taskDialog
	shown, deadline time.Time
	shownSecs       int
	keep            [][]uint16 // texts handed to the dialog stay alive until it closes
}

func (p *tdPrompt) over() bool { return !time.Now().Before(p.deadline) || p.gone != nil && p.gone() }

var (
	tdOnce     sync.Once
	tdCallback uintptr // one callback for all dialogs: NewCallback slots are never freed
	tdMu       sync.Mutex
	tdPrompts  = map[uintptr]*tdPrompt{}
	tdNextRef  uintptr
)

func tdCallbackProc(hwnd, msg, wParam, lParam, ref uintptr) uintptr {
	tdMu.Lock()
	p := tdPrompts[ref]
	tdMu.Unlock()
	if p == nil {
		return 0
	}
	switch msg {
	case tdnCreated:
		p.shown = time.Now()
		// HWND_TOPMOST = (HWND)-1
		pSetWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, swpNoSize|swpNoMove)
		pSetForegroundWindow.Call(hwnd)
	case tdnButtonClicked:
		if time.Since(p.shown) < promptGrace && !p.over() {
			return 1 // S_FALSE: stay open
		}
	case tdnTimer:
		if p.over() {
			pSendMessageW.Call(hwnd, tdmClickButton, uintptr(p.buttons[len(p.buttons)-1].id), 0)
			return 0
		}
		left := time.Until(p.deadline)
		if secs := secondsLeft(left); secs != p.shownSecs {
			p.shownSecs = secs
			u := utf16z(p.content(left))
			p.keep = append(p.keep, u)
			pSendMessageW.Call(hwnd, tdmUpdateElementText, tdeContent, uintptr(unsafe.Pointer(&u[0])))
		}
	}
	return 0 // S_OK: a clicked button closes the dialog
}

func utf16z(s string) []uint16 {
	u, err := syscall.UTF16FromString(s)
	if err != nil { // a NUL in a name: show it without
		u, _ = syscall.UTF16FromString(fmt.Sprintf("%q", s))
	}
	return u
}

// tdLayout writes the packed (pshpack1.h) structures TaskDialogIndirect
// takes, field by field.
type tdLayout struct{ b []byte }

func (l *tdLayout) u32(v uint32) { l.b = binary.LittleEndian.AppendUint32(l.b, v) }

func (l *tdLayout) ptr(v uintptr) {
	if unsafe.Sizeof(v) == 8 {
		l.b = binary.LittleEndian.AppendUint64(l.b, uint64(v))
	} else {
		l.b = binary.LittleEndian.AppendUint32(l.b, uint32(v))
	}
}

// show opens the dialog and waits until it closes: an answer, the window
// closed (no button of ours), or the timeout, which presses the last button.
// Call on a locked OS thread. An error means it could not be shown.
func (d *taskDialog) show(timeout time.Duration) (button, radio int, checked bool, err error) {
	if err := pTaskDialogIndirect.Find(); err != nil {
		return 0, 0, false, err
	}
	if timeout < minPromptTime {
		return 0, 0, false, nil
	}
	tdOnce.Do(func() { tdCallback = syscall.NewCallback(tdCallbackProc) })
	p := &tdPrompt{taskDialog: d, shown: time.Now(), deadline: time.Now().Add(timeout)}
	str := func(s string) uintptr {
		u := utf16z(s)
		p.keep = append(p.keep, u)
		return uintptr(unsafe.Pointer(&u[0]))
	}
	opt := func(s string) uintptr {
		if s == "" {
			return 0
		}
		return str(s)
	}
	var lists [][]byte
	choices := func(list []tpChoice) uintptr {
		if len(list) == 0 {
			return 0
		}
		var l tdLayout
		for _, c := range list { // TASKDIALOG_BUTTON {int nButtonID; PCWSTR pszButtonText}
			l.u32(uint32(c.id))
			l.ptr(str(c.text))
		}
		lists = append(lists, l.b)
		return uintptr(unsafe.Pointer(&l.b[0]))
	}
	footerIcon, firstRadio := uintptr(0), 0
	if d.footer != "" {
		footerIcon = tdInformationIcon
	}
	if len(d.radios) > 0 {
		firstRadio = d.radios[0].id
	}

	tdMu.Lock()
	tdNextRef++
	ref := tdNextRef
	tdPrompts[ref] = p
	tdMu.Unlock()
	defer func() {
		tdMu.Lock()
		delete(tdPrompts, ref)
		tdMu.Unlock()
	}()

	var c tdLayout // TASKDIALOGCONFIG
	c.u32(0)       // cbSize, set below
	c.ptr(0)       // hwndParent
	c.ptr(0)       // hInstance
	c.u32(tdfAllowDialogCancellation | tdfCallbackTimer | tdfSizeToContent)
	c.u32(0) // dwCommonButtons
	c.ptr(str(d.title))
	c.ptr(tdWarningIcon)
	c.ptr(str(d.instruction))
	c.ptr(str(d.content(timeout)))
	c.u32(uint32(len(d.buttons)))
	c.ptr(choices(d.buttons))
	c.u32(uint32(d.buttons[len(d.buttons)-1].id)) // nDefaultButton: a stray Enter must reject
	c.u32(uint32(len(d.radios)))
	c.ptr(choices(d.radios))
	c.u32(uint32(firstRadio)) // nDefaultRadioButton
	c.ptr(opt(d.check))       // pszVerificationText
	c.ptr(0)                  // pszExpandedInformation
	c.ptr(0)                  // pszExpandedControlText
	c.ptr(0)                  // pszCollapsedControlText
	c.ptr(footerIcon)
	c.ptr(opt(d.footer))
	c.ptr(tdCallback)
	c.ptr(ref) // lpCallbackData
	c.u32(0)   // cxWidth
	binary.LittleEndian.PutUint32(c.b, uint32(len(c.b)))
	if unsafe.Sizeof(uintptr(0)) == 8 && len(c.b) != 160 {
		return 0, 0, false, errors.New("TASKDIALOGCONFIG layout")
	}

	var b, r, v int32
	hr, _, _ := pTaskDialogIndirect.Call(uintptr(unsafe.Pointer(&c.b[0])),
		uintptr(unsafe.Pointer(&b)), uintptr(unsafe.Pointer(&r)), uintptr(unsafe.Pointer(&v)))
	runtime.KeepAlive(p)
	runtime.KeepAlive(lists)
	runtime.KeepAlive(c.b)
	if hr != 0 {
		return 0, 0, false, fmt.Errorf("TaskDialogIndirect: HRESULT 0x%08x", uint32(hr))
	}
	return int(b), int(r), v != 0, nil
}

// incomingPrompt shows d (incomingDialog) until the deadline and says what
// was answered; anything but an Allow or View rejects.
func incomingPrompt(d *taskDialog, deadline time.Time) (askAnswer, error) {
	button, radio, checked, err := d.show(time.Until(deadline))
	if err != nil {
		return askAnswer{}, err
	}
	ans := trustDialogAnswer(button, radio, func() bool {
		left := time.Until(deadline)
		return left >= minPromptTime && confirmBox(trustPromptTitle, trustAlwaysText, left) == askYes
	})
	ans.admin = checked && ans.action == "accept"
	return ans, nil
}

// plainPrompt shows a prompt on the desktop in front, where the private one
// can't be (sign-in and lock screen). A viewer must not answer it: remote
// input and capture pause.
func plainPrompt(show func()) {
	promptDesks.Add(1)
	defer promptDesks.Add(-1)
	show()
}

// confirmBox is a topmost Yes/No question with No as the default button,
// closing itself (as No) after timeout.
func confirmBox(title, text string, timeout time.Duration) int {
	t, c := utf16z(text), utf16z(title)
	// YESNO|ICONWARNING|DEFBUTTON2|TOPMOST|SETFOREGROUND|SYSTEMMODAL
	const flags = 0x4 | 0x30 | 0x100 | 0x40000 | 0x10000 | 0x1000
	r, _, _ := pMessageBoxTimeoutW.Call(0, uintptr(unsafe.Pointer(&t[0])), uintptr(unsafe.Pointer(&c[0])),
		flags, 0, uintptr(timeout.Milliseconds()))
	return int(r)
}
