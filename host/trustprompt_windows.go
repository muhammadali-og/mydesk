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
	tdnCreated = 0 // TDN_CREATED
	tdnTimer   = 4 // TDN_TIMER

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
	name, ip, deviceID string
	deadline           time.Time
	shownSecs          int
	keep               [][]uint16 // texts handed to the dialog stay alive until it closes
}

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
		// HWND_TOPMOST = (HWND)-1
		pSetWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, swpNoSize|swpNoMove)
		pSetForegroundWindow.Call(hwnd)
	case tdnTimer:
		left := time.Until(p.deadline)
		if left <= 0 {
			pSendMessageW.Call(hwnd, tdmClickButton, tpReject, 0)
			return 0
		}
		if secs := int((left + time.Second - 1) / time.Second); secs != p.shownSecs {
			p.shownSecs = secs
			_, content := trustPromptTexts(p.name, p.ip, p.deviceID, left)
			u := utf16z(content)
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

// trustPrompt shows the incoming-connection task dialog with the trust
// choice and waits until it closes (an answer, the window closed, or the
// timeout, which rejects). Call on a locked OS thread. An error means the
// dialog could not be shown; the caller then falls back to the plain box.
func trustPrompt(name, ip, deviceID string, timeout time.Duration) (askAnswer, error) {
	if err := pTaskDialogIndirect.Find(); err != nil {
		return askAnswer{}, err
	}
	if timeout < minPromptTime {
		return askAnswer{action: "reject"}, nil
	}
	tdOnce.Do(func() { tdCallback = syscall.NewCallback(tdCallbackProc) })
	deadline := time.Now().Add(timeout)
	p := &tdPrompt{name: name, ip: ip, deviceID: deviceID, deadline: deadline}
	str := func(s string) uintptr {
		u := utf16z(s)
		p.keep = append(p.keep, u)
		return uintptr(unsafe.Pointer(&u[0]))
	}
	choices := func(list []tpChoice) []byte {
		var l tdLayout
		for _, c := range list { // TASKDIALOG_BUTTON {int nButtonID; PCWSTR pszButtonText}
			l.u32(uint32(c.id))
			l.ptr(str(c.text))
		}
		return l.b
	}
	buttons, radios := choices(trustPromptButtons), choices(trustPromptRadios)
	instruction, content := trustPromptTexts(name, ip, deviceID, timeout)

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
	c.ptr(str(trustPromptTitle))
	c.ptr(tdWarningIcon)
	c.ptr(str(instruction))
	c.ptr(str(content))
	c.u32(uint32(len(trustPromptButtons)))
	c.ptr(uintptr(unsafe.Pointer(&buttons[0])))
	c.u32(tpReject) // nDefaultButton: a stray Enter must reject
	c.u32(uint32(len(trustPromptRadios)))
	c.ptr(uintptr(unsafe.Pointer(&radios[0])))
	c.u32(tpDontTrust) // nDefaultRadioButton
	c.ptr(0)           // pszVerificationText
	c.ptr(0)           // pszExpandedInformation
	c.ptr(0)           // pszExpandedControlText
	c.ptr(0)           // pszCollapsedControlText
	c.ptr(tdInformationIcon)
	c.ptr(str(trustPromptFooter))
	c.ptr(tdCallback)
	c.ptr(ref) // lpCallbackData
	c.u32(0)   // cxWidth
	binary.LittleEndian.PutUint32(c.b, uint32(len(c.b)))
	if unsafe.Sizeof(uintptr(0)) == 8 && len(c.b) != 160 {
		return askAnswer{}, errors.New("TASKDIALOGCONFIG layout")
	}

	var button, radio int32
	hr, _, _ := pTaskDialogIndirect.Call(uintptr(unsafe.Pointer(&c.b[0])),
		uintptr(unsafe.Pointer(&button)), uintptr(unsafe.Pointer(&radio)), 0)
	runtime.KeepAlive(p)
	runtime.KeepAlive(buttons)
	runtime.KeepAlive(radios)
	runtime.KeepAlive(c.b)
	if hr != 0 {
		return askAnswer{}, fmt.Errorf("TaskDialogIndirect: HRESULT 0x%08x", uint32(hr))
	}
	return trustDialogAnswer(int(button), int(radio), func() bool {
		left := time.Until(deadline)
		return left >= minPromptTime && confirmBox(trustPromptTitle, trustAlwaysText, left) == askYes
	}), nil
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
