package main

// Go implementation of the P2P client side (PROTOCOL_P2P.md). Used by tests
// and usable by a future native desktop client.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

type p2pDialResult struct {
	ch    *secureChannel
	hello *helloH
	th    []byte
	pc    *webrtc.PeerConnection
}

func (r *p2pDialResult) Close() {
	r.ch.pipe.Close()
	r.pc.Close()
}

// fanoutPipe sends the client's records to every broker and accepts the
// first host reply from any of them, then sticks to that broker.
type fanoutPipe struct {
	id      string
	helloC  []byte // our HELLO_C, to verify candidate answers
	pub     []byte // key of the first genuine answer
	checks  int
	sid     [16]byte
	inbox   string
	target  string
	clients []*mqttClient
	in      chan fanIn
	mu      sync.Mutex
	chosen  *mqttClient
}

type fanIn struct {
	c   *mqttClient
	rec []byte
}

func (f *fanoutPipe) WriteRecord(ctx context.Context, rec []byte) error {
	if len(rec) > 0 && rec[0] == recHelloC {
		f.helloC = append([]byte(nil), rec...)
	}
	env := append(append(append(f.sid[:16:16], byte(len(f.inbox))), f.inbox...), rec...)
	f.mu.Lock()
	targets := f.clients
	if f.chosen != nil {
		targets = []*mqttClient{f.chosen}
	}
	f.mu.Unlock()
	var lastErr error
	sent := 0
	for _, c := range targets {
		if err := c.Publish(ctx, f.target, env, false); err != nil {
			lastErr = err
			continue
		}
		sent++
	}
	if sent == 0 {
		return lastErr
	}
	return nil
}

func (f *fanoutPipe) ReadRecord(ctx context.Context) ([]byte, error) {
	for {
		select {
		case m := <-f.in:
			if len(m.rec) > 0 && m.rec[0] == recHelloH {
				// anyone on a broker can answer: accept only a proven owner of the ID
				if f.checks >= 6 {
					continue
				}
				f.checks++
				pub, ok := verifyHostHello(f.helloC, m.rec, f.id)
				if !ok {
					continue
				}
				f.mu.Lock()
				if f.chosen == nil {
					f.chosen, f.pub = m.c, pub
					f.mu.Unlock()
					return m.rec, nil
				}
				f.mu.Unlock()
				if !bytes.Equal(pub, f.pub) {
					return nil, errors.New("two devices proved ownership of this ID: possible impersonation")
				}
				continue
			}
			f.mu.Lock()
			ok := f.chosen != nil && f.chosen == m.c
			f.mu.Unlock()
			if ok {
				return m.rec, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (f *fanoutPipe) Close() {
	for _, c := range f.clients {
		c.Close()
	}
}

// p2pDial connects to a device by its 10-digit ID through public brokers and
// returns an authenticated-ready MDP channel running over a WebRTC data channel.
func p2pDial(ctx context.Context, id string, brokers []string, ice webrtc.Configuration, name string, prepare ...func(*webrtc.PeerConnection)) (*p2pDialResult, error) {
	f := &fanoutPipe{id: id, target: "mydesk/v1/h/" + id, in: make(chan fanIn, 16)}
	rand.Read(f.sid[:])
	rb := make([]byte, 16)
	rand.Read(rb)
	f.inbox = "mydesk/v1/c/" + hex.EncodeToString(rb)

	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, url := range brokers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := mqttDial(ctx, url, nil, 30*time.Second)
			if err != nil {
				return
			}
			if err := c.Subscribe(ctx, f.inbox); err != nil {
				c.Close()
				return
			}
			mu.Lock()
			f.clients = append(f.clients, c)
			mu.Unlock()
			go func() {
				for {
					select {
					case m := <-c.Messages():
						if len(m.Payload) > 16 && bytes.Equal(m.Payload[:16], f.sid[:]) {
							select {
							case f.in <- fanIn{c, m.Payload[16:]}:
							default:
							}
						}
					case <-c.Done():
						return
					}
				}
			}()
		}()
	}
	wg.Wait()
	if len(f.clients) == 0 {
		return nil, errors.New("no broker reachable")
	}
	defer f.Close() // signaling connections are only needed until the data channel opens

	ch, hh, th, err := clientHandshake(ctx, f, nil, name)
	if err != nil {
		return nil, err
	}
	pub, _ := b64.DecodeString(hh.Pub)
	if deriveID(pub) != id {
		return nil, errors.New("the device that answered does not own this ID")
	}

	pc, err := webrtc.NewPeerConnection(ice)
	if err != nil {
		return nil, err
	}
	ordered := true
	dc, err := pc.CreateDataChannel("mydesk", &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		pc.Close()
		return nil, err
	}
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })
	for _, f := range prepare {
		f(pc) // e.g. add the media the viewer wants to receive
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		pc.Close()
		return nil, err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		pc.Close()
		return nil, err
	}
	select {
	case <-gathered:
	case <-time.After(4 * time.Second):
	}
	if err := ch.SendJSON(ctx, map[string]string{"t": "rtc_offer", "sdp": pc.LocalDescription().SDP}); err != nil {
		pc.Close()
		return nil, err
	}
	inner, data, err := ch.Recv(ctx)
	var ans struct{ T, SDP string }
	if err != nil || inner != innerJSON || json.Unmarshal(data, &ans) != nil || ans.T != "rtc_answer" {
		pc.Close()
		return nil, errors.New("no answer from device")
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: ans.SDP}); err != nil {
		pc.Close()
		return nil, err
	}
	select {
	case <-opened:
	case <-time.After(25 * time.Second):
		pc.Close()
		return nil, errors.New("direct connection not possible between these networks")
	case <-ctx.Done():
		pc.Close()
		return nil, ctx.Err()
	}
	pipe := newDCPipe(pc, dc)
	pipe.authed() // the host's signature is verified: accept full-size frames from it
	ch.rebind(pipe)
	return &p2pDialResult{ch: ch, hello: hh, th: th, pc: pc}, nil
}
