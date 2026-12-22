package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestPipeFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	big := bytes.Repeat([]byte{0xAB}, 1<<20)
	frames := []struct {
		kind byte
		id   uint32
		data []byte
	}{
		{frameOpen, 1, []byte(`{"Name":"x"}`)},
		{frameData, 1, append([]byte{innerJSON}, `{"t":"mm"}`...)},
		{frameData, 7, big},
		{frameClose, 1, nil},
		{frameCtrl, 0, []byte(`{"t":"sas"}`)},
	}
	for _, f := range frames {
		if err := writeFrame(&buf, f.kind, f.id, f.data); err != nil {
			t.Fatal(err)
		}
	}
	for i, f := range frames {
		kind, id, data, err := readFrame(&buf)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if kind != f.kind || id != f.id || !bytes.Equal(data, f.data) {
			t.Fatalf("frame %d: got kind=%d id=%d len=%d", i, kind, id, len(data))
		}
	}
	if _, _, _, err := readFrame(&buf); err != io.EOF {
		t.Fatalf("after last frame: %v, want EOF", err)
	}
}

func TestPipeFrameRejectsBadInput(t *testing.T) {
	if err := writeFrame(io.Discard, frameData, 1, make([]byte, pipeMaxFrame+1)); err == nil {
		t.Fatal("oversized frame was written")
	}
	hdr := func(kind byte, n uint32) []byte {
		b := make([]byte, pipeHeaderLen)
		b[0] = kind
		binary.LittleEndian.PutUint32(b[1:], 1)
		binary.LittleEndian.PutUint32(b[5:], n)
		return b
	}
	cases := map[string][]byte{
		"too large":  hdr(frameData, pipeMaxFrame+1),
		"kind 0":     hdr(0, 0),
		"kind 9":     hdr(9, 0),
		"truncated":  append(hdr(frameData, 10), 1, 2, 3),
		"short head": {frameData, 1, 0},
	}
	for name, b := range cases {
		if _, _, _, err := readFrame(bytes.NewReader(b)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, _, _, err := readFrame(bytes.NewReader(append(hdr(frameData, 10), 1, 2))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated payload: %v, want ErrUnexpectedEOF", err)
	}
}

// pipePair returns a connected service-side and helper-side pipeConn.
func pipePair(t *testing.T, onOpen func(*pipeStream, sessionInfo)) (svcSide, helperSide *pipeConn) {
	t.Helper()
	a, b := net.Pipe()
	svcSide = newPipeConn(a, true)
	helperSide = newPipeConn(b, false)
	helperSide.onOpen = onOpen
	go svcSide.run()
	go helperSide.run()
	t.Cleanup(func() { svcSide.Close(); helperSide.Close() })
	return svcSide, helperSide
}

func recvT(t *testing.T, tr interface {
	Recv(context.Context) (byte, []byte, error)
}) (byte, []byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return tr.Recv(ctx)
}

func TestPipeMuxSessionLifecycle(t *testing.T) {
	opened := make(chan *pipeStream, 1)
	infos := make(chan sessionInfo, 1)
	svcSide, _ := pipePair(t, func(st *pipeStream, info sessionInfo) {
		infos <- info
		opened <- st
	})
	ctx := context.Background()
	want := sessionInfo{Name: "phone", IP: "1.2.3.4", Relay: true, Perm: perms{Input: true}}
	st, err := svcSide.open(want)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-infos; got != want {
		t.Fatalf("info %+v, want %+v", got, want)
	}
	hs := <-opened

	// service -> helper keeps order
	for i := 0; i < 20; i++ {
		if err := st.send(innerJSON, []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 20; i++ {
		inner, data, err := recvT(t, hs)
		if err != nil || inner != innerJSON || len(data) != 1 || data[0] != byte(i) {
			t.Fatalf("msg %d: inner=%d data=%v err=%v", i, inner, data, err)
		}
	}

	// helper -> service through the transport interface
	var tr transport = hs
	if err := tr.SendJSON(ctx, map[string]string{"t": "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := tr.SendFrame(ctx, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := tr.SendChunk(ctx, 0x01020304, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if inner, data, _ := recvT(t, st); inner != innerJSON || string(data) != `{"t":"hello"}` {
		t.Fatalf("json: %d %q", inner, data)
	}
	if inner, data, _ := recvT(t, st); inner != innerFrame || !bytes.Equal(data, []byte{1, 2, 3}) {
		t.Fatalf("frame: %d %v", inner, data)
	}
	if inner, data, _ := recvT(t, st); inner != innerChunk || !bytes.Equal(data, []byte{4, 3, 2, 1, 'a', 'b', 'c'}) {
		t.Fatalf("chunk: %d %v", inner, data)
	}

	// a message sent right before close is still delivered ("bye")
	tr.SendJSON(ctx, map[string]string{"t": "bye"})
	tr.Close()
	if _, data, err := recvT(t, st); err != nil || string(data) != `{"t":"bye"}` {
		t.Fatalf("bye: %q %v", data, err)
	}
	if _, _, err := recvT(t, st); err != io.EOF {
		t.Fatalf("after close: %v, want EOF", err)
	}
	if err := st.send(innerJSON, []byte("x")); err == nil {
		t.Fatal("send on a closed stream succeeded")
	}
}

func TestPipeMuxServiceCloseEndsHelperSession(t *testing.T) {
	opened := make(chan *pipeStream, 1)
	svcSide, _ := pipePair(t, func(st *pipeStream, _ sessionInfo) { opened <- st })
	st, err := svcSide.open(sessionInfo{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	hs := <-opened
	st.Close()
	if _, _, err := recvT(t, hs); err != io.EOF {
		t.Fatalf("helper recv after service close: %v", err)
	}
}

func TestPipeMuxPipeFailureEndsAllStreams(t *testing.T) {
	opened := make(chan *pipeStream, 2)
	svcSide, helperSide := pipePair(t, func(st *pipeStream, _ sessionInfo) { opened <- st })
	s1, _ := svcSide.open(sessionInfo{Name: "1"})
	s2, _ := svcSide.open(sessionInfo{Name: "2"})
	h1, h2 := <-opened, <-opened
	helperSide.Close() // helper died
	for _, tr := range []*pipeStream{s1, s2, h1, h2} {
		if _, _, err := recvT(t, tr); err == nil {
			t.Fatal("stream survived the pipe")
		}
	}
	if _, err := svcSide.open(sessionInfo{}); err == nil {
		t.Fatal("open on a dead pipe succeeded")
	}
}

func TestPipeMuxSlowClientIsDropped(t *testing.T) {
	opened := make(chan *pipeStream, 1)
	svcSide, _ := pipePair(t, func(st *pipeStream, _ sessionInfo) { opened <- st })
	st, _ := svcSide.open(sessionInfo{Name: "slow"})
	hs := <-opened
	// nobody reads st: the service queue overflows and the session ends
	// instead of stalling the shared pipe
	for i := 0; i < serviceQueueLen+10; i++ {
		if hs.SendJSON(context.Background(), map[string]int{"i": i}) != nil {
			break
		}
	}
	if _, _, err := recvT(t, hs); err != io.EOF {
		t.Fatalf("helper side after overflow: %v, want EOF", err)
	}
	// other sessions keep working
	st2, err := svcSide.open(sessionInfo{Name: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	hs2 := <-opened
	hs2.SendJSON(context.Background(), "hi")
	if _, data, err := recvT(t, st2); err != nil || string(data) != `"hi"` {
		t.Fatalf("second session: %q %v", data, err)
	}
	_ = st
}

// ---------- svcLink ----------

func testServer() *server {
	return newServer(newAuthManager(&Config{}), options{noPrompt: true}, log.New(io.Discard, "", 0))
}

// fakeChannel stands in for the client's encrypted channel.
type fakeChannel struct {
	in  chan pipeMsg // client -> host
	out chan pipeMsg // host -> client
}

func (f *fakeChannel) Recv(ctx context.Context) (byte, []byte, error) {
	select {
	case m, ok := <-f.in:
		if !ok {
			return 0, nil, io.EOF
		}
		return m.inner, m.data, nil
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func (f *fakeChannel) Send(ctx context.Context, inner byte, data []byte) error {
	select {
	case f.out <- pipeMsg{inner, append([]byte(nil), data...)}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestSvcLinkForward(t *testing.T) {
	opened := make(chan *pipeStream, 1)
	svcSide, _ := pipePair(t, func(st *pipeStream, _ sessionInfo) { opened <- st })
	link := newSvcLink(testServer(), nil)
	link.attach(svcSide)

	ch := &fakeChannel{in: make(chan pipeMsg, 4), out: make(chan pipeMsg, 4)}
	done := make(chan struct{})
	go func() {
		link.forward(context.Background(), ch, sessionInfo{Name: "c"})
		close(done)
	}()
	hs := <-opened

	ch.in <- pipeMsg{innerJSON, []byte(`{"t":"mm"}`)}
	if inner, data, err := recvT(t, hs); err != nil || inner != innerJSON || string(data) != `{"t":"mm"}` {
		t.Fatalf("to helper: %d %q %v", inner, data, err)
	}
	hs.SendFrame(context.Background(), []byte{9, 9})
	select {
	case m := <-ch.out:
		if m.inner != innerFrame || !bytes.Equal(m.data, []byte{9, 9}) {
			t.Fatalf("to client: %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("frame not forwarded")
	}

	close(ch.in) // client disconnects
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("forward did not end")
	}
	if _, _, err := recvT(t, hs); err != io.EOF {
		t.Fatalf("helper session after client left: %v", err)
	}
}

func TestSvcLinkForwardWithoutHelper(t *testing.T) {
	link := newSvcLink(testServer(), nil)
	ch := &fakeChannel{in: make(chan pipeMsg), out: make(chan pipeMsg, 1)}
	link.forward(context.Background(), ch, sessionInfo{})
	m := <-ch.out
	var msg map[string]string
	if json.Unmarshal(m.data, &msg) != nil || msg["t"] != "error" {
		t.Fatalf("got %q, want an error message", m.data)
	}
}

func TestSvcLinkAsk(t *testing.T) {
	ctx := context.Background()
	link := newSvcLink(testServer(), nil)
	if got := link.ask(ctx, "x", "1.1.1.1", nil); got.action != "reject" {
		t.Fatalf("no helper: %+v", got)
	}
	for _, tc := range []struct{ answer, want string }{
		{"accept", "accept"}, {"view", "view"}, {"reject", "reject"}, {"bogus", "reject"},
	} {
		svcSide, helperSide := pipePair(t, nil)
		var asked atomic.Value
		helperSide.onCtrl = func(b []byte) {
			var m ctrlMsg
			json.Unmarshal(b, &m)
			if m.T == "ask" {
				asked.Store(m.Name + "/" + m.IP)
				go helperSide.sendCtrl(ctrlMsg{T: "answer", Rid: m.Rid, Action: tc.answer})
			}
		}
		link.attach(svcSide)
		resetAskLimits(link.srv)
		if got := link.ask(ctx, "Bob", "2.2.2.2", nil); got.action != tc.want {
			t.Errorf("answer %q: got %+v, want %q", tc.answer, got, tc.want)
		}
		if asked.Load() != "Bob/2.2.2.2" {
			t.Errorf("helper saw %v", asked.Load())
		}
		link.detach(svcSide)
	}
}

func TestSvcLinkSASIsRateLimited(t *testing.T) {
	svcSide, helperSide := pipePair(t, nil)
	var calls atomic.Int32
	link := newSvcLink(testServer(), func() error { calls.Add(1); return nil })
	link.attach(svcSide)
	for i := 0; i < 3; i++ {
		helperSide.sendCtrl(ctrlMsg{T: "sas"})
	}
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("SendSAS called %d times, want 1", n)
	}
}

func TestHelperConnStatusAndAsk(t *testing.T) {
	srv := testServer()
	srv.rv = newRendezvous(srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := net.Pipe()
	svcSide := newPipeConn(a, true)
	helperSide := newPipeConn(b, false)
	link := newSvcLink(testServer(), nil)
	link.attach(svcSide)
	go svcSide.run()
	go serveHelperConn(ctx, srv, helperSide)
	defer svcSide.Close()

	svcSide.sendCtrl(ctrlMsg{T: "status", Connected: true})
	deadline := time.Now().Add(2 * time.Second)
	for ok, _ := srv.rv.status(); !ok; ok, _ = srv.rv.status() {
		if time.Now().After(deadline) {
			t.Fatal("status not mirrored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if srv.sas == nil {
		t.Fatal("helper did not install the SAS hook")
	}
	// nobody answers the prompt (noPrompt, no window): resolve it like the
	// control window would
	go func() {
		for i := 0; i < 200; i++ {
			for _, p := range srv.asks.list() {
				srv.asks.resolve(p.rid, "view")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if got := link.ask(ctx, "Eve", "3.3.3.3", nil); got.action != "view" {
		t.Fatalf("ask via helper: %+v", got)
	}
}

func TestIsCtrlAltDel(t *testing.T) {
	yes := [][]string{{"Control", "Alt", "Delete"}, {"alt", "control", "delete"}}
	no := [][]string{{"Control", "Alt"}, {"Control", "Shift", "Delete"}, {"Control", "Alt", "Delete", "x"}}
	for _, k := range yes {
		if !isCtrlAltDel(k) {
			t.Errorf("%v: want true", k)
		}
	}
	for _, k := range no {
		if isCtrlAltDel(k) {
			t.Errorf("%v: want false", k)
		}
	}
}

func TestReloadPicksUpSettingsFromOtherProcess(t *testing.T) {
	dir := t.TempDir()
	c, _ := loadConfig(dir)
	if err := c.setPassword("first-password-123"); err != nil {
		t.Fatal(err)
	}
	c.save()
	a := newAuthManager(c)

	// another process (`mydesk -machine -server ...`) rewrites the file
	other, _ := loadConfig(dir)
	other.ServerURL = "https://example.test"
	other.PassHash, other.Salt = nil, nil // a file without a password keeps the current one
	other.save()
	future := time.Now().Add(time.Minute)
	os.Chtimes(filepath.Join(dir, "config.json"), future, future)

	a.reloadIfChanged()
	got := a.config()
	if got.ServerURL != "https://example.test" {
		t.Fatalf("server url not reloaded: %q", got.ServerURL)
	}
	if !got.checkPassword("first-password-123") {
		t.Fatal("password was dropped by a file without one")
	}
}

// Review finding: after closeFS a late upload chunk must not run without the
// impersonating worker (it would run as SYSTEM), nor start a new worker.
func TestServiceFSNeverRunsAfterClose(t *testing.T) {
	srv := testServer()
	var workers, runs atomic.Int32
	srv.userFS = func() (fsWorker, error) {
		workers.Add(1)
		return &stoppableWorker{runs: &runs}, nil
	}
	ss := &session{srv: srv}
	if err := ss.fsDo(func() {}); err != nil || workers.Load() != 1 {
		t.Fatalf("first fsDo: %v, workers=%d", err, workers.Load())
	}
	ss.closeFS()
	ran := false
	ss.fsExisting(func() { ran = true })
	if ran {
		t.Fatal("file code ran after closeFS")
	}
	if err := ss.fsDo(func() { ran = true }); err == nil || ran || workers.Load() != 1 {
		t.Fatalf("fsDo after close: err=%v ran=%v workers=%d", err, ran, workers.Load())
	}

	// service mode without a worker: never run file code directly
	ss2 := &session{srv: srv}
	ss2.fsExisting(func() { ran = true })
	if ran {
		t.Fatal("file code ran without impersonation")
	}
}

type stoppableWorker struct {
	runs    *atomic.Int32
	stopped atomic.Bool
}

func (w *stoppableWorker) do(f func()) {
	if !w.stopped.Load() {
		w.runs.Add(1)
		f()
	}
}
func (w *stoppableWorker) stop() { w.stopped.Store(true) }

// Review finding: a helper session that stops reading must not stall the
// shared pipe (input for other sessions, control messages).
func TestPipeMuxStuckHelperSessionIsDropped(t *testing.T) {
	opened := make(chan *pipeStream, 2)
	svcSide, _ := pipePair(t, func(st *pipeStream, _ sessionInfo) { opened <- st })
	stuck, _ := svcSide.open(sessionInfo{Name: "stuck"})
	<-opened // never read: like a readLoop blocked on a dead network share
	for i := 0; i < helperQueueLen+10; i++ {
		if stuck.send(innerJSON, []byte(`{"t":"mm"}`)) != nil {
			break
		}
	}
	if _, _, err := recvT(t, stuck); err != io.EOF {
		t.Fatalf("stuck session: %v, want EOF", err)
	}
	other, _ := svcSide.open(sessionInfo{Name: "other"})
	hs := <-opened
	other.send(innerJSON, []byte(`"x"`))
	if _, data, err := recvT(t, hs); err != nil || string(data) != `"x"` {
		t.Fatalf("other session stalled: %q %v", data, err)
	}
}

func TestPermsCovers(t *testing.T) {
	if !fullPerms.covers(viewPerms) || !fullPerms.covers(perms{Files: true}) {
		t.Fatal("reductions must be allowed")
	}
	if viewPerms.covers(perms{Input: true}) || (perms{Input: true}).covers(perms{Input: true, Files: true}) {
		t.Fatal("grants must be refused")
	}
}

// Service mode: the helper's control window shows the service's P2P status
// (the helper runs no P2P itself), so the PC does not look offline.
func TestHelperShowsServiceP2PStatus(t *testing.T) {
	srv := testServer()
	srv.managed = true
	srv.rv = newRendezvous(srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := net.Pipe()
	svcSide := newPipeConn(a, true)
	go svcSide.run()
	go serveHelperConn(ctx, srv, newPipeConn(b, false))
	defer svcSide.Close()

	svcSide.sendCtrl(ctrlMsg{T: "status", Brokers: 2, Total: 3})
	deadline := time.Now().Add(2 * time.Second)
	for srv.p2pMirror.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("P2P status not mirrored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	u := &localUI{srv: srv}
	w := httptest.NewRecorder()
	u.handleState(w, httptest.NewRequest(http.MethodGet, "/", nil))
	var st struct {
		P2P    struct{ Brokers, Total int }
		Server struct{ Connected bool }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.P2P.Brokers != 2 || st.P2P.Total != 3 || !st.Server.Connected {
		t.Fatalf("state p2p=%+v connected=%v, want 2/3 and online", st.P2P, st.Server.Connected)
	}
}

type fakeVideo struct {
	got chan []byte
	key atomic.Bool
}

func (f *fakeVideo) write(au []byte) error {
	f.got <- append([]byte(nil), au...)
	return nil
}

func (f *fakeVideo) feedback() (bool, int) { return f.key.Swap(false), 123456 }

type fakeVideoChannel struct {
	*fakeChannel
	v *fakeVideo
}

type fakeAudio chan string

func (f fakeAudio) writeAudio(ts uint32, pkt []byte) error {
	f <- fmt.Sprintf("%d %s", ts, pkt)
	return nil
}

func (f fakeVideoChannel) audioSink() audioWriter { return fakeAudio(audioGot) }

var audioGot = make(chan string, 4)

func (f fakeVideoChannel) videoSink() videoWriter { return f.v }

// Service mode: the helper's H.264 goes to the service's WebRTC track, the
// track's feedback comes back, and a client cannot forge the pipe-only types.
func TestSvcLinkForwardVideo(t *testing.T) {
	opened := make(chan *pipeStream, 1)
	svcSide, _ := pipePair(t, func(st *pipeStream, _ sessionInfo) { opened <- st })
	link := newSvcLink(testServer(), nil)
	link.attach(svcSide)
	ch := fakeVideoChannel{&fakeChannel{in: make(chan pipeMsg, 4), out: make(chan pipeMsg, 4)}, &fakeVideo{got: make(chan []byte, 4)}}
	go link.forward(context.Background(), ch, sessionInfo{Name: "c", Video: true})
	hs := <-opened
	defer close(ch.in)

	ch.in <- pipeMsg{innerVideoCtl, []byte{1, 0xff, 0xff, 0xff, 0x7f}} // forged by the client
	ch.in <- pipeMsg{innerVideo, []byte("12345678forged")}
	ch.in <- pipeMsg{innerAudio, []byte("1234forged")}
	ch.in <- pipeMsg{innerJSON, []byte(`{"t":"mm"}`)}
	if inner, _, err := recvT(t, hs); err != nil || inner != innerJSON {
		t.Fatalf("helper got inner %d (%v); pipe-only types from a client must be dropped", inner, err)
	}
	// The forged control record came first on the same stream: had it been
	// delivered, it would have been applied before the JSON above.
	if hs.vkey.Load() || hs.vbr.Load() != 0 {
		t.Fatalf("forged feedback reached the helper: key=%v br=%d", hs.vkey.Load(), hs.vbr.Load())
	}
	if err := hs.SendAudio(context.Background(), 960, []byte("OP")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-audioGot:
		if got != "960 OP" {
			t.Fatalf("sound track got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sound not forwarded to the track")
	}
	if err := hs.SendVideo(context.Background(), []byte("AU1")); err != nil {
		t.Fatal(err)
	}
	select {
	case au := <-ch.v.got:
		if string(au) != "AU1" {
			t.Fatalf("track got %q", au)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("access unit not forwarded to the track")
	}
	select {
	case m := <-ch.out:
		t.Fatalf("video leaked onto the data channel: %+v", m)
	default:
	}
	// Feedback reaches the helper without any frame being sent (a still screen).
	ch.v.key.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if k, br := hs.VideoFeedback(); k && br == 123456 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("track feedback never reached the helper")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
