package main

// Wake-on-LAN through a MyDesk device in the same network, and the facts a
// viewer can ask for (docs/PROTOCOL_V2.md B4a "wake", "system").

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

const wakeMinGap = time.Second // per session

// wakePacket builds the magic packet for a 6-byte address.
func wakePacket(mac string) ([]byte, error) {
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 || hw[0]&1 != 0 {
		return nil, errors.New("not a network card address")
	}
	b := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	for range 16 {
		b = append(b, hw...)
	}
	return b, nil
}

// broadcastAddr is the last address of an IPv4 network, nil for others.
func broadcastAddr(n *net.IPNet) net.IP {
	ip := n.IP.To4()
	if ip == nil || len(n.Mask) != 4 {
		return nil
	}
	out := make(net.IP, 4)
	for i := range out {
		out[i] = ip[i] | ^n.Mask[i]
	}
	return out
}

// lanInterfaces calls fn for every private IPv4 address of a running network card.
func lanInterfaces(fn func(net.Interface, *net.IPNet)) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
				fn(i, n)
			}
		}
	}
}

// wakeDevice broadcasts the magic packet in every network this PC is in.
func wakeDevice(mac string) error {
	pkt, err := wakePacket(mac)
	if err != nil {
		return err
	}
	err = errors.New("this device is in no local network")
	sent := false
	lanInterfaces(func(_ net.Interface, n *net.IPNet) {
		c, e := net.DialUDP("udp4", &net.UDPAddr{IP: n.IP}, &net.UDPAddr{IP: broadcastAddr(n), Port: 9}) // from that card
		if e == nil {
			_, e = c.Write(pkt)
			c.Close()
		}
		if e != nil {
			err = e
			return
		}
		sent = true
	})
	if sent {
		return nil
	}
	return err
}

// ownMACs lists the addresses of this PC's real network cards.
func ownMACs() []string {
	out := []string{}
	lanInterfaces(func(i net.Interface, _ *net.IPNet) {
		m := i.HardwareAddr
		if len(m) != 6 || m[0]&2 != 0 || strings.HasPrefix(i.Name, "vEthernet") || strings.HasPrefix(i.Name, "VirtualBox") || strings.HasPrefix(i.Name, "VMware") {
			return // software cards can't wake a PC
		}
		for _, have := range out {
			if have == m.String() {
				return
			}
		}
		out = append(out, m.String())
	})
	return out
}

func (ss *session) wake(mac string) {
	err := errors.New("wait a second before trying again")
	if time.Since(ss.lastWake) >= wakeMinGap {
		ss.lastWake = time.Now()
		err = ss.srv.wakeDevice(mac)
	}
	if err != nil {
		ss.sendJSON(map[string]any{"t": "woke", "ok": false, "error": err.Error()})
		return
	}
	ss.srv.logf("wake-up packet for %s sent for %s", mac, ss.info.Name)
	ss.sendJSON(map[string]any{"t": "woke", "ok": true})
}

// handleWake wakes a device in this PC's own network for its own window.
func (u *localUI) handleWake(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MAC string `json:"mac"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := u.srv.wakeDevice(body.MAC); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
