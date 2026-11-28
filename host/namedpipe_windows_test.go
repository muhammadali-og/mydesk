//go:build windows

package main

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The production pipe admits SYSTEM only; tests admit the current user.
func userPipeSDDL(t *testing.T) string {
	t.Helper()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return "D:P(A;;GA;;;" + u.User.Sid.String() + ")"
}

func TestNamedPipeDuplex(t *testing.T) {
	name := randomPipeName()
	h, err := createPipe(name, userPipeSDDL(t))
	if err != nil {
		t.Fatal(err)
	}
	me := uint32(os.Getpid())
	type res struct {
		f   *os.File
		err error
	}
	accepted := make(chan res, 1)
	go func() {
		f, err := acceptPipe(h, name, me, 0, 5*time.Second)
		accepted <- res{f, err}
	}()
	cf, err := dialPipe(name, me)
	if err != nil {
		t.Fatal(err)
	}
	r := <-accepted
	if r.err != nil {
		t.Fatal(r.err)
	}

	opened := make(chan *pipeStream, 1)
	svcSide, helperSide := newPipeConn(r.f, true), newPipeConn(cf, false)
	helperSide.onOpen = func(st *pipeStream, _ sessionInfo) { opened <- st }
	go svcSide.run()
	go helperSide.run()
	defer svcSide.Close()
	defer helperSide.Close()

	st, err := svcSide.open(sessionInfo{Name: "pipe"})
	if err != nil {
		t.Fatal(err)
	}
	hs := <-opened

	// both directions at once with large messages: synchronous pipe handles
	// would serialize a blocked read against the write and hang here
	big := bytes.Repeat([]byte("x"), 4<<20)
	errs := make(chan error, 2)
	go func() { errs <- st.send(innerFrame, big) }()
	go func() { errs <- hs.SendFrame(context.Background(), big) }()
	for _, tr := range []*pipeStream{hs, st} {
		_, data, err := recvT(t, tr)
		if err != nil || len(data) != len(big) {
			t.Fatalf("recv: %d bytes, %v", len(data), err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestNamedPipeRejectsWrongPeer(t *testing.T) {
	sddl := userPipeSDDL(t)

	// server expects a different client process
	name := randomPipeName()
	h, err := createPipe(name, sddl)
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := acceptPipe(h, name, 4, 0, 5*time.Second)
		errc <- err
	}()
	if f, err := dialPipe(name, uint32(os.Getpid())); err == nil {
		defer f.Close()
	}
	if err := <-errc; err == nil {
		t.Fatal("accepted a client with the wrong PID")
	}

	// client expects a different server process
	name = randomPipeName()
	h, err = createPipe(name, sddl)
	if err != nil {
		t.Fatal(err)
	}
	go acceptPipe(h, name, uint32(os.Getpid()), 0, 2*time.Second)
	if f, err := dialPipe(name, 4); err == nil {
		f.Close()
		t.Fatal("connected to a server with the wrong PID")
	}
}

func TestNamedPipeNameCannotBeTakenTwice(t *testing.T) {
	name := randomPipeName()
	h, err := createPipe(name, userPipeSDDL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if h2, err := createPipe(name, userPipeSDDL(t)); err == nil {
		windows.CloseHandle(h2)
		t.Fatal("second instance of the pipe was created")
	}
}

func TestNamedPipeAcceptTimeout(t *testing.T) {
	name := randomPipeName()
	h, err := createPipe(name, userPipeSDDL(t))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := acceptPipe(h, name, 1, 0, 200*time.Millisecond); err == nil {
		t.Fatal("accept without a client succeeded")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout not honoured")
	}
}

func TestDeskFollowerUserMode(t *testing.T) {
	// A normal user may attach to its own Default desktop; on the lock
	// screen OpenInputDesktop is denied and sync must just keep going.
	done := make(chan struct{})
	go func() {
		defer close(done)
		d := newDeskFollower()
		d.sync()
		d.release()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("desk follower hung")
	}
}
