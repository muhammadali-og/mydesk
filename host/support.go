package main

// Support codes ("Get help", PROTOCOL_V2 B3d): a short code that lets one
// helper connect once, for people with no password set who can read a code
// out on the phone. It lives in memory only, for supportCodeTTL.

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"regexp"
	"runtime"
	"sync"
	"time"
)

const (
	supportCodeTTL   = 10 * time.Minute
	supportCodeLen   = 8
	supportMaxFails  = 50                                // guesses are limited per address and to about one a second; a low number lets a stranger kill every code
	supportAlphabet  = "ABCDEFGHJKMNPQRSTUVWXYZ23456789" // no 0/O, 1/I/L
	supportPromptFor = 60 * time.Second
)

var errSupportBusy = errors.New("Someone is connected. End that session first, then create a code.")

func randomFrom(alphabet string, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[randIntn(len(alphabet))]
	}
	return string(b)
}

type supportCode struct {
	mu      sync.Mutex
	code    string
	salt    []byte
	key     []byte // PBKDF2(code); nil in the desktop helper, which only shows the code
	expires time.Time
	fails   int
	asking  bool // service mode: the PC user is looking at the confirmation
}

// issue replaces the current code.
func (c *supportCode) issue(now time.Time) (code string, expires time.Time, err error) {
	code = randomFrom(supportAlphabet, supportCodeLen)
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", time.Time{}, err
	}
	key, err := pbkdf2.Key(sha256.New, code, salt, pbkdf2Iterations, 32)
	if err != nil {
		return "", time.Time{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.code, c.salt, c.key, c.expires, c.fails = code, salt, key, now.Add(supportCodeTTL), 0
	return code, c.expires, nil
}

// show makes the helper's window display a code the service issued.
func (c *supportCode) show(code string, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.code, c.key, c.expires = code, nil, expires
}

func (c *supportCode) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.code, c.key = "", nil
}

func (c *supportCode) current(now time.Time) (code string, left time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code == "" || !now.Before(c.expires) {
		return "", 0
	}
	return c.code, c.expires.Sub(now)
}

// offer is the hello's part: the salt while a code can be used.
func (c *supportCode) offer(now time.Time) *supportInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == nil || !now.Before(c.expires) {
		return nil
	}
	return &supportInfo{Salt: b64.EncodeToString(c.salt), Iter: pbkdf2Iterations}
}

// redeem uses the code up. Too many wrong ones end it early.
func (c *supportCode) redeem(th, proof []byte, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == nil || !now.Before(c.expires) {
		return false
	}
	ok := checkPasswordProof(c.key, th, proof)
	if !ok {
		c.fails++
	}
	if ok || c.fails >= supportMaxFails {
		c.code, c.key = "", nil
	}
	return ok
}

// newSupportCode makes a code for the control window. In service mode a
// session can reach the sign-in screen and UAC prompts, so (as with access
// requests, waitAnswer) the SYSTEM helper asks in its own prompt first: a
// program running as the user can't create a code by itself.
//
// Not while someone is connected: they could read the code off the screen and
// come back with full permissions (addSession drops a code already showing).
func (s *server) newSupportCode() error {
	if len(s.listSessions()) > 0 {
		return errSupportBusy
	}
	op := s.getServiceOp()
	if !s.managed || op == nil {
		if _, _, err := s.support.issue(s.auth.now()); err != nil {
			return err
		}
		s.logf("support code created")
		return nil
	}
	s.support.mu.Lock()
	busy := s.support.asking
	s.support.asking = true
	s.support.mu.Unlock()
	if busy {
		return nil
	}
	go func() {
		runtime.LockOSThread() // as nativePrompt: the thread that owns the box ends with it
		defer func() {
			s.support.mu.Lock()
			s.support.asking = false
			s.support.mu.Unlock()
		}()
		if messageBoxAsk("MyDesk - support code", "Create a code that lets one person control this PC once?\n\n"+
			"Only do this if you asked someone you trust for help. The code works for 10 minutes.", supportPromptFor) != askYes || len(s.listSessions()) > 0 {
			return
		}
		if _, err := op("support", "", 0); err != nil { // the code comes back as its own message (serveHelperConn)
			s.logf("support code: %v", err)
		}
	}()
	return nil
}

func (s *server) cancelSupportCode() error {
	s.support.clear()
	if op := s.getServiceOp(); op != nil {
		_, err := op("support_cancel", "", 0)
		return err
	}
	return nil
}

// switchOffer: the viewer lets this side see and control the viewer's screen.
type switchOffer struct {
	ID   string `json:"id"`
	Code string `json:"code"`
}

var supportCodeRe = regexp.MustCompile(`^[` + supportAlphabet + `]{8}$`)
