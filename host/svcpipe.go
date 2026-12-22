package main

// Service <-> desktop-helper IPC (service mode, see service_windows.go).
//
// The SYSTEM service keeps the server registration and the end-to-end MDP
// crypto. Each authenticated remote session is carried to the helper, which
// runs in the console session and does capture/input, as a stream of plain
// session messages (the same inner type + payload the MDP channel carries).
//
// Wire format, little endian, over a byte stream (a named pipe in production):
//
//	kind u8 | stream u32 | length u32 | payload[length]
//
// kinds: open (service->helper, payload = JSON sessionInfo), data (payload =
// inner type byte + message), close (either side), ctrl (stream 0, JSON).

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const (
	frameOpen  byte = 1
	frameData  byte = 2
	frameClose byte = 3
	frameCtrl  byte = 4

	pipeHeaderLen = 9
	pipeMaxFrame  = mdpMaxRecord + 64 // a session message never exceeds one MDP record

	helperQueueLen  = 512 // helper: inbound per session (input events); overflow ends that session
	serviceQueueLen = 256 // service: outbound per session; overflow ends that session
)

var errStreamClosed = errors.New("stream closed")

func writeFrame(w io.Writer, kind byte, stream uint32, payload []byte) error {
	if len(payload) > pipeMaxFrame {
		return fmt.Errorf("pipe frame too large (%d bytes)", len(payload))
	}
	buf := make([]byte, pipeHeaderLen+len(payload))
	buf[0] = kind
	binary.LittleEndian.PutUint32(buf[1:], stream)
	binary.LittleEndian.PutUint32(buf[5:], uint32(len(payload)))
	copy(buf[pipeHeaderLen:], payload)
	_, err := w.Write(buf)
	return err
}

func readFrame(r io.Reader) (kind byte, stream uint32, payload []byte, err error) {
	var h [pipeHeaderLen]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return 0, 0, nil, err
	}
	kind = h[0]
	stream = binary.LittleEndian.Uint32(h[1:])
	n := binary.LittleEndian.Uint32(h[5:])
	if kind < frameOpen || kind > frameCtrl {
		return 0, 0, nil, fmt.Errorf("bad pipe frame kind %d", kind)
	}
	if n > pipeMaxFrame {
		return 0, 0, nil, fmt.Errorf("pipe frame too large (%d bytes)", n)
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, 0, nil, err
	}
	return kind, stream, payload, nil
}

// ---------- multiplexed connection ----------

type pipeMsg struct {
	inner byte
	data  []byte
}

// pipeConn multiplexes session streams over one pipe. Neither reader ever
// blocks (a stuck session is closed instead) or writes to the pipe itself,
// so one session cannot stall the others and the directions cannot deadlock.
type pipeConn struct {
	rw        io.ReadWriteCloser
	isService bool

	wmu sync.Mutex

	mu      sync.Mutex
	streams map[uint32]*pipeStream
	nextID  uint32

	closed    chan struct{}
	closeOnce sync.Once
	err       error

	onOpen func(st *pipeStream, info sessionInfo) // helper: a new session arrived
	onCtrl func(msg []byte)                       // must not block
}

func newPipeConn(rw io.ReadWriteCloser, isService bool) *pipeConn {
	return &pipeConn{rw: rw, isService: isService, streams: map[uint32]*pipeStream{}, closed: make(chan struct{})}
}

// run reads frames until the pipe fails, then closes every stream.
func (pc *pipeConn) run() error {
	defer pc.Close()
	for {
		kind, id, payload, err := readFrame(pc.rw)
		if err != nil {
			pc.fail(err)
			return err
		}
		switch kind {
		case frameCtrl:
			if pc.onCtrl != nil {
				pc.onCtrl(payload)
			}
		case frameOpen:
			if pc.isService || id == 0 || pc.onOpen == nil {
				continue
			}
			var info sessionInfo
			if json.Unmarshal(payload, &info) != nil {
				continue
			}
			st := pc.addStream(id)
			if st == nil {
				continue
			}
			go pc.onOpen(st, info)
		case frameData:
			if len(payload) == 0 {
				continue
			}
			if st := pc.stream(id); st != nil {
				if payload[0] == innerVideoCtl && !pc.isService {
					st.videoFeedback(payload[1:])
				} else {
					st.deliver(pipeMsg{inner: payload[0], data: payload[1:]})
				}
			}
		case frameClose:
			if st := pc.stream(id); st != nil {
				st.remoteClose()
			}
		}
	}
}

func (pc *pipeConn) fail(err error) {
	pc.closeOnce.Do(func() {
		pc.err = err
		close(pc.closed)
		pc.rw.Close()
		pc.mu.Lock()
		for _, st := range pc.streams {
			st.markDone()
		}
		pc.streams = map[uint32]*pipeStream{}
		pc.mu.Unlock()
	})
}

func (pc *pipeConn) Close() { pc.fail(errStreamClosed) }

func (pc *pipeConn) write(kind byte, id uint32, payload []byte) error {
	select {
	case <-pc.closed:
		return errStreamClosed
	default:
	}
	pc.wmu.Lock()
	defer pc.wmu.Unlock()
	if err := writeFrame(pc.rw, kind, id, payload); err != nil {
		go pc.fail(err)
		return err
	}
	return nil
}

func (pc *pipeConn) sendCtrl(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return pc.write(frameCtrl, 0, b)
}

func (pc *pipeConn) stream(id uint32) *pipeStream {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.streams[id]
}

func (pc *pipeConn) addStream(id uint32) *pipeStream {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	select {
	case <-pc.closed:
		return nil
	default:
	}
	if pc.streams[id] != nil {
		return nil
	}
	qlen := helperQueueLen
	if pc.isService {
		qlen = serviceQueueLen
	}
	st := &pipeStream{pc: pc, id: id, in: make(chan pipeMsg, qlen), done: make(chan struct{})}
	pc.streams[id] = st
	return st
}

func (pc *pipeConn) removeStream(st *pipeStream) {
	pc.mu.Lock()
	if pc.streams[st.id] == st {
		delete(pc.streams, st.id)
	}
	pc.mu.Unlock()
}

// open starts a new session stream (service side).
func (pc *pipeConn) open(info sessionInfo) (*pipeStream, error) {
	pc.mu.Lock()
	pc.nextID++
	if pc.nextID == 0 {
		pc.nextID = 1
	}
	id := pc.nextID
	pc.mu.Unlock()
	st := pc.addStream(id)
	if st == nil {
		return nil, errStreamClosed
	}
	b, _ := json.Marshal(info)
	if err := pc.write(frameOpen, id, b); err != nil {
		st.markDone()
		pc.removeStream(st)
		return nil, err
	}
	return st, nil
}

// ---------- stream (implements transport) ----------

type pipeStream struct {
	pc   *pipeConn
	id   uint32
	in   chan pipeMsg
	done chan struct{}

	doneOnce   sync.Once
	closeOnce  sync.Once
	mu         sync.Mutex
	remoteGone bool

	vkey atomic.Bool  // helper: the viewer asked for a key frame (innerVideoCtl)
	vbr  atomic.Int32 // helper: the service's bandwidth estimate, bits/s
}

func (st *pipeStream) markDone() { st.doneOnce.Do(func() { close(st.done) }) }

func (st *pipeStream) remoteClose() {
	st.mu.Lock()
	st.remoteGone = true
	st.mu.Unlock()
	st.markDone()
	st.pc.removeStream(st)
}

// deliver is called by the reader goroutine only and never blocks: a session
// that stops draining its queue (a slow client, or a file operation stuck on
// a dead network share) is ended instead of stalling every other session.
// Normal traffic stays far below the queue size: frames, downloads and
// uploads are all window/ack limited.
func (st *pipeStream) deliver(m pipeMsg) {
	select {
	case st.in <- m:
	case <-st.done:
	default:
		go st.Close()
	}
}

// Recv returns the next message. Messages queued before a close are still
// delivered, so a final "bye" is not lost.
func (st *pipeStream) Recv(ctx context.Context) (byte, []byte, error) {
	select {
	case m := <-st.in:
		return m.inner, m.data, nil
	default:
	}
	select {
	case m := <-st.in:
		return m.inner, m.data, nil
	case <-st.done:
		select {
		case m := <-st.in:
			return m.inner, m.data, nil
		default:
			return 0, nil, io.EOF
		}
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func (st *pipeStream) send(inner byte, data []byte) error {
	select {
	case <-st.done:
		return errStreamClosed
	default:
	}
	b := make([]byte, 1+len(data))
	b[0] = inner
	copy(b[1:], data)
	return st.pc.write(frameData, st.id, b)
}

func (st *pipeStream) SendJSON(ctx context.Context, v any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.send(innerJSON, b)
}

func (st *pipeStream) SendFrame(ctx context.Context, f []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return st.send(innerFrame, f)
}

// SendVideo hands an access unit to the service, which owns the WebRTC track.
func (st *pipeStream) SendVideo(ctx context.Context, au []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return st.send(innerVideo, au)
}

// SendAudio hands an Opus packet to the service, which owns the WebRTC track.
func (st *pipeStream) SendAudio(ctx context.Context, ts uint32, pkt []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return st.send(innerAudio, append(binary.LittleEndian.AppendUint32(nil, ts), pkt...))
}

// VideoFeedback is what the service last reported from the track (innerVideoCtl).
func (st *pipeStream) VideoFeedback() (bool, int) {
	return st.vkey.Swap(false), int(st.vbr.Load())
}

func (st *pipeStream) videoFeedback(b []byte) {
	if len(b) < 5 {
		return
	}
	if b[0] != 0 {
		st.vkey.Store(true)
	}
	st.vbr.Store(int32(binary.LittleEndian.Uint32(b[1:])))
}

func (st *pipeStream) SendChunk(ctx context.Context, rid uint32, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(b, rid)
	copy(b[4:], data)
	return st.send(innerChunk, b)
}

// Close ends the stream and tells the other side (unless it closed first).
func (st *pipeStream) Close() {
	st.closeOnce.Do(func() {
		st.mu.Lock()
		gone := st.remoteGone
		st.mu.Unlock()
		st.markDone()
		st.pc.removeStream(st)
		if !gone {
			_ = st.pc.write(frameClose, st.id, nil)
		}
	})
}
