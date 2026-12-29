package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

var loopback = netip.MustParseAddr("127.0.0.1")

func fakeUDP(t *testing.T, answer func([]byte) []byte) string {
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		b := make([]byte, 2048)
		for {
			n, from, err := c.ReadFrom(b)
			if err != nil {
				return
			}
			if out := answer(b[:n]); out != nil {
				_, _ = c.WriteTo(out, from)
			}
		}
	}()
	return c.LocalAddr().String()
}

func TestRouterNATPMP(t *testing.T) {
	var mu sync.Mutex
	leases := map[uint16]uint32{}
	pmp := fakeUDP(t, func(b []byte) []byte {
		mu.Lock()
		defer mu.Unlock()
		if b[1] == 0 {
			return []byte{0, 128, 0, 0, 0, 0, 0, 1, 93, 184, 216, 34}
		}
		in, out := binary.BigEndian.Uint16(b[4:]), binary.BigEndian.Uint16(b[6:])
		if out == in {
			out++ // the wish is only a wish
		}
		leases[in] = binary.BigEndian.Uint32(b[8:])
		a := append([]byte{0, 129, 0, 0, 0, 0, 0, 1}, b[4:6]...)
		a = binary.BigEndian.AppendUint16(a, out)
		return append(a, b[8:12]...)
	})
	r := &router{gw: loopback, local: loopback}
	start := time.Now()
	r.find(t.Context(), pmp)
	if took := time.Since(start); took > time.Second {
		t.Errorf("waited %v for UPnP although NAT-PMP had answered", took)
	}
	if r.pmp == "" {
		t.Fatal("not found")
	}
	out, giveBack, err := r.open(t.Context(), 5000)
	if err != nil || out.String() != "93.184.216.34:5001" {
		t.Fatal(out, err)
	}
	lease := func() uint32 { mu.Lock(); defer mu.Unlock(); return leases[5000] }
	if lease() != 3600 {
		t.Fatal("lease", lease())
	}
	giveBack()
	giveBack()
	for end := time.Now().Add(3 * time.Second); lease() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the port was not given back")
		}
	}
}

func TestRouterUPnP(t *testing.T) {
	var mu sync.Mutex
	open := map[string]bool{}
	ip := "93.184.216.34"
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == "GET" {
			fmt.Fprint(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device><serviceList><service><serviceType>urn:schemas-upnp-org:service:Layer3Forwarding:1</serviceType><controlURL>/no</controlURL></service></serviceList>
<deviceList><device><deviceList><device><serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl</controlURL></service></serviceList></device></deviceList></device></deviceList></device></root>`)
			return
		}
		b, _ := io.ReadAll(q.Body)
		body := string(b)
		_, port, _ := strings.Cut(body, "<NewExternalPort>")
		port, _, _ = strings.Cut(port, "<")
		mu.Lock()
		defer mu.Unlock()
		switch act := q.Header.Get("SOAPAction"); {
		case q.URL.Path != "/ctl" || !strings.Contains(act, "WANIPConnection:1#"):
			w.WriteHeader(500)
		case strings.Contains(act, "GetExternalIPAddress"):
			fmt.Fprintf(w, `<s:Envelope xmlns:s="x"><s:Body><u:R xmlns:u="y"><NewExternalIPAddress>%s</NewExternalIPAddress></u:R></s:Body></s:Envelope>`, ip)
		case strings.Contains(act, "AddPortMapping") && port == "5000": // somebody else's
			w.WriteHeader(500)
			fmt.Fprint(w, `<e><errorCode>718</errorCode></e>`)
		case strings.Contains(act, "AddPortMapping") && strings.Contains(body, "<NewInternalPort>5000<") && strings.Contains(body, "<NewInternalClient>127.0.0.1<") && strings.Contains(body, "<NewLeaseDuration>3600<"):
			open[port] = true
		case strings.Contains(act, "DeletePortMapping"):
			delete(open, port)
		default:
			w.WriteHeader(500)
		}
	}))
	defer web.Close()
	location := web.URL + "/desc.xml"
	ssdp := func(loc string) string {
		return fakeUDP(t, func([]byte) []byte { return []byte("HTTP/1.1 200 OK\r\nLOCATION: " + loc + "\r\n\r\n") })
	}
	silent := fakeUDP(t, func([]byte) []byte { return nil })
	find := func(gw netip.Addr, loc string) *router {
		r := &router{gw: gw, local: loopback}
		r.find(t.Context(), silent, ssdp(loc))
		return r
	}
	if r := find(netip.MustParseAddr("127.0.0.9"), location); r.control != "" {
		t.Fatal("believed a device that isn't the router")
	}
	r := find(loopback, location)
	if r.control != web.URL+"/ctl" {
		t.Fatal("not found", r)
	}
	out, giveBack, err := r.open(t.Context(), 5000)
	if err != nil || out.Addr().String() != ip || out.Port() == 5000 {
		t.Fatal(out, err)
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(open) }
	if count() != 1 {
		t.Fatal("no port open")
	}
	giveBack()
	for end := time.Now().Add(3 * time.Second); count() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the port was not given back")
		}
	}
	mu.Lock()
	ip = "100.70.1.1"
	mu.Unlock()
	if _, _, err := r.open(t.Context(), 5000); err == nil {
		t.Fatal("a port of the provider's own network is of no use")
	}
}

func TestWithCandidate(t *testing.T) {
	sdp := "v=0\r\na=candidate:1 1 udp 2130706431 192.168.1.5 5000 typ host\r\na=candidate:1 2 udp 2130706431 192.168.1.5 5000 typ host\r\na=end-of-candidates\r\n"
	local, outside := netip.MustParseAddrPort("192.168.1.5:5000"), netip.MustParseAddrPort("93.184.216.34:5001")
	got := withCandidate(sdp, local, outside)
	if strings.Count(got, "93.184.216.34 5001 typ srflx raddr 192.168.1.5 rport 5000\r\n") != 1 || !strings.HasPrefix(got, "v=0\r\na=candidate:1 1 ") || len(got) <= len(sdp) {
		t.Fatal(got)
	}
	if again := withCandidate(got, local, outside); again != got {
		t.Fatal("added twice")
	}
	if withCandidate(sdp, netip.MustParseAddrPort("10.0.0.1:1"), outside) != sdp {
		t.Fatal("added for an address that isn't there")
	}
}

// Read only: which router this PC has, and whether it would give ports.
func TestDefaultGateway(t *testing.T) {
	gw, local, ok := defaultGateway()
	t.Log(gw, local, ok)
	if !ok {
		t.Skip("no router here")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	start := time.Now()
	r := (&routerFinder{}).get(ctx)
	t.Logf("%v: %+v", time.Since(start), r)
}
