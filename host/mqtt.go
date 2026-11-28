package main

// Minimal MQTT 3.1.1 client over WebSocket (QoS 0 only), used to find peers
// through free public brokers. Spec: docs/PROTOCOL_P2P.md.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	mqttConnect    = 1
	mqttConnack    = 2
	mqttPublish    = 3
	mqttSubscribe  = 8
	mqttSuback     = 9
	mqttPingreq    = 12
	mqttPingresp   = 13
	mqttDisconnect = 14

	mqttMaxPacket = 1 << 20
)

type mqttMsg struct {
	Topic   string
	Payload []byte
}

type mqttWill struct {
	Topic   string
	Payload []byte
	Retain  bool
}

type mqttClient struct {
	url    string
	ws     *websocket.Conn
	wmu    sync.Mutex
	msgs   chan mqttMsg
	subAck chan uint16
	done   chan struct{}
	once   sync.Once
	err    error
	pid    uint16
	pidMu  sync.Mutex
}

func mqttRandomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "md-" + hex.EncodeToString(b)
}

// mqttDial connects and completes the MQTT handshake.
func mqttDial(ctx context.Context, url string, will *mqttWill, keepAlive time.Duration) (*mqttClient, error) {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, url, &websocket.DialOptions{Subprotocols: []string{"mqtt"}})
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(mqttMaxPacket + 8)
	c := &mqttClient{url: url, ws: ws, msgs: make(chan mqttMsg, 256), subAck: make(chan uint16, 8), done: make(chan struct{})}

	// CONNECT
	var vh []byte
	vh = appendStr(vh, "MQTT")
	flags := byte(0x02) // clean session
	if will != nil {
		flags |= 0x04
		if will.Retain {
			flags |= 0x20
		}
	}
	vh = append(vh, 4, flags)
	vh = binary.BigEndian.AppendUint16(vh, uint16(keepAlive/time.Second))
	vh = appendStr(vh, mqttRandomID())
	if will != nil {
		vh = appendStr(vh, will.Topic)
		vh = binary.BigEndian.AppendUint16(vh, uint16(len(will.Payload)))
		vh = append(vh, will.Payload...)
	}
	if err := c.write(dctx, mqttConnect<<4, vh); err != nil {
		ws.CloseNow()
		return nil, err
	}
	// CONNACK
	_, data, err := ws.Read(dctx)
	if err != nil {
		ws.CloseNow()
		return nil, err
	}
	if len(data) < 4 || data[0]>>4 != mqttConnack || data[3] != 0 {
		ws.CloseNow()
		return nil, errors.New("mqtt: connection refused")
	}
	rest := data[4:]
	go c.readLoop(rest)
	go c.pingLoop(keepAlive)
	return c, nil
}

func appendStr(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
	return append(b, s...)
}

func encodeRemLen(n int) []byte {
	var out []byte
	for {
		d := byte(n % 128)
		n /= 128
		if n > 0 {
			d |= 0x80
		}
		out = append(out, d)
		if n == 0 {
			return out
		}
	}
}

func (c *mqttClient) write(ctx context.Context, header byte, body []byte) error {
	pkt := append([]byte{header}, encodeRemLen(len(body))...)
	pkt = append(pkt, body...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.Write(ctx, websocket.MessageBinary, pkt)
}

func (c *mqttClient) fail(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
		c.ws.CloseNow()
	})
}

// Done is closed when the connection ends; Err tells why.
func (c *mqttClient) Done() <-chan struct{} { return c.done }
func (c *mqttClient) Err() error            { return c.err }
func (c *mqttClient) Messages() <-chan mqttMsg {
	return c.msgs
}

func (c *mqttClient) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	c.write(ctx, mqttDisconnect<<4, nil)
	cancel()
	c.fail(errors.New("closed"))
}

func (c *mqttClient) nextPID() uint16 {
	c.pidMu.Lock()
	defer c.pidMu.Unlock()
	c.pid++
	if c.pid == 0 {
		c.pid = 1
	}
	return c.pid
}

// Subscribe subscribes (QoS 0) and waits for the broker's ack.
func (c *mqttClient) Subscribe(ctx context.Context, topics ...string) error {
	pid := c.nextPID()
	body := binary.BigEndian.AppendUint16(nil, pid)
	for _, t := range topics {
		body = appendStr(body, t)
		body = append(body, 0)
	}
	if err := c.write(ctx, mqttSubscribe<<4|0x02, body); err != nil {
		return err
	}
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case got := <-c.subAck:
			if got == pid {
				return nil
			}
		case <-t.C:
			return errors.New("mqtt: subscribe timed out")
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Publish sends a QoS 0 message.
func (c *mqttClient) Publish(ctx context.Context, topic string, payload []byte, retain bool) error {
	h := byte(mqttPublish << 4)
	if retain {
		h |= 0x01
	}
	body := appendStr(nil, topic)
	body = append(body, payload...)
	return c.write(ctx, h, body)
}

func (c *mqttClient) pingLoop(keepAlive time.Duration) {
	t := time.NewTicker(keepAlive / 2)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := c.write(ctx, mqttPingreq<<4, nil)
			cancel()
			if err != nil {
				c.fail(err)
				return
			}
		}
	}
}

// readLoop reassembles MQTT packets from WebSocket messages (a packet may
// span several messages and one message may hold several packets).
func (c *mqttClient) readLoop(buf []byte) {
	for {
		for {
			pkt, rest, ok, err := parsePacket(buf)
			if err != nil {
				c.fail(err)
				return
			}
			if !ok {
				break
			}
			buf = rest
			c.dispatch(pkt)
		}
		_, data, err := c.ws.Read(context.Background())
		if err != nil {
			c.fail(err)
			return
		}
		buf = append(buf, data...)
	}
}

type mqttPacket struct {
	typ, flags byte
	body       []byte
}

func parsePacket(b []byte) (mqttPacket, []byte, bool, error) {
	if len(b) < 2 {
		return mqttPacket{}, b, false, nil
	}
	n, mult, i := 0, 1, 1
	for {
		if i >= len(b) {
			return mqttPacket{}, b, false, nil
		}
		d := b[i]
		n += int(d&0x7f) * mult
		i++
		if d&0x80 == 0 {
			break
		}
		mult *= 128
		if i > 4 {
			return mqttPacket{}, nil, false, errors.New("mqtt: bad length")
		}
	}
	if n > mqttMaxPacket {
		return mqttPacket{}, nil, false, errors.New("mqtt: packet too large")
	}
	if len(b) < i+n {
		return mqttPacket{}, b, false, nil
	}
	p := mqttPacket{typ: b[0] >> 4, flags: b[0] & 0x0f, body: b[i : i+n]}
	return p, b[i+n:], true, nil
}

func (c *mqttClient) dispatch(p mqttPacket) {
	switch p.typ {
	case mqttPublish:
		if len(p.body) < 2 {
			return
		}
		tl := int(binary.BigEndian.Uint16(p.body))
		if len(p.body) < 2+tl {
			return
		}
		off := 2 + tl
		if (p.flags>>1)&0x03 > 0 { // QoS>0: skip packet id (we only subscribe at QoS 0)
			off += 2
		}
		if off > len(p.body) {
			return
		}
		m := mqttMsg{Topic: string(p.body[2 : 2+tl]), Payload: append([]byte(nil), p.body[off:]...)}
		select {
		case c.msgs <- m:
		default: // consumer too slow: drop (QoS 0 semantics)
		}
	case mqttSuback:
		if len(p.body) >= 2 {
			select {
			case c.subAck <- binary.BigEndian.Uint16(p.body):
			default:
			}
		}
	}
}
