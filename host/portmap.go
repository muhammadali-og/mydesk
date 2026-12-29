package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A direct connection needs a hole in both routers. Punching it fails when the
// viewer's network changes the port for every partner (mobile data mostly does)
// and this one's only lets in who was written to. So for as long as a viewer is
// connected the host asks its own router for a port (NAT-PMP or UPnP) and offers
// that address too. What arrives there is the same socket as always: without the
// keys of the connection nothing gets an answer.

const (
	portLease  = time.Hour        // the router forgets the port by itself if this PC vanishes
	routerKept = 30 * time.Minute // how long a found (or missing) router is believed
)

// router is the way to ask this network's router for ports.
type router struct {
	gw, local netip.Addr
	pmp       string // its NAT-PMP address, if it answers there
	control   string // otherwise UPnP: where to post, and to which service
	service   string
}

// routerFinder keeps what was found, for the network it was found in.
type routerFinder struct {
	mu    sync.Mutex
	found *router
	at    time.Time
}

// get finds the router, or returns nil if there is none that gives ports.
func (f *routerFinder) get(ctx context.Context) *router {
	gw, local, ok := defaultGateway()
	if !ok {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.found == nil || f.found.gw != gw || f.found.local != local {
		r := lookForRouter(ctx, gw, local)
		if r == nil {
			return nil
		}
		f.found, f.at = r, time.Now()
	} else if time.Since(f.at) > routerKept { // still believed for this viewer, who shouldn't wait
		f.at = time.Now()
		go f.again(f.found)
	}
	if f.found.pmp == "" && f.found.control == "" {
		return nil
	}
	return f.found
}

// again looks once more for the router of was's network.
func (f *routerFinder) again(was *router) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := lookForRouter(ctx, was.gw, was.local)
	f.mu.Lock()
	defer f.mu.Unlock()
	if r != nil && f.found == was {
		f.found, f.at = r, time.Now()
	}
}

// lookForRouter returns nil if there was no time to look: that says nothing about the router.
func lookForRouter(ctx context.Context, gw, local netip.Addr) *router {
	r := &router{gw: gw, local: local}
	r.find(ctx, netip.AddrPortFrom(gw, 5351).String(), "239.255.255.250:1900", netip.AddrPortFrom(gw, 1900).String())
	if ctx.Err() != nil && r.pmp == "" && r.control == "" {
		return nil
	}
	return r
}

func (r *router) find(ctx context.Context, pmp string, ssdp ...string) {
	upnp, enough := context.WithCancel(ctx) // NAT-PMP answered: no need to wait for UPnP
	defer enough()
	var wg sync.WaitGroup
	wg.Add(2)
	var control, service string
	go func() {
		defer wg.Done()
		if _, err := pmpAsk(ctx, pmp, []byte{0, 0}, 12); err == nil {
			r.pmp = pmp
			enough()
		}
	}()
	go func() { defer wg.Done(); control, service = r.findUPnP(upnp, ssdp) }()
	wg.Wait()
	if r.pmp == "" {
		r.control, r.service = control, service
	}
}

// open asks for a port that leads to ours. outside is where the world finds it;
// giveBack returns it.
func (r *router) open(ctx context.Context, port uint16) (outside netip.AddrPort, giveBack func(), err error) {
	ask, ip := r.pmpMap, r.pmpIP
	if r.pmp == "" {
		ask, ip = r.upnpMap, r.upnpIP
	}
	addr, err := ip(ctx)
	if err != nil {
		return outside, nil, err
	}
	if !publicAddr(addr) {
		return outside, nil, fmt.Errorf("the router itself has no public address (%s)", addr)
	}
	out, err := ask(ctx, port, port, portLease)
	if err != nil { // taken by another device
		out, err = ask(ctx, port, uint16(20000+rand.IntN(40000)), portLease)
	}
	if err != nil {
		return outside, nil, err
	}
	stop := make(chan struct{})
	short := func(lease time.Duration) {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = ask(c, port, out, lease)
	}
	go func() {
		t := time.NewTicker(portLease / 2)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				short(portLease)
			case <-stop:
				short(0)
				return
			}
		}
	}()
	return netip.AddrPortFrom(addr, out), sync.OnceFunc(func() { close(stop) }), nil
}

var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

func publicAddr(a netip.Addr) bool {
	return a.Is4() && a.IsGlobalUnicast() && !a.IsPrivate() && !carrierNAT.Contains(a)
}

// ---------- NAT-PMP (RFC 6886) ----------

func pmpAsk(ctx context.Context, addr string, req []byte, size int) ([]byte, error) {
	c, err := net.Dial("udp4", addr)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	buf := make([]byte, 64)
	for wait := 150 * time.Millisecond; wait < time.Second && ctx.Err() == nil; wait *= 2 {
		if _, err = c.Write(req); err != nil {
			return nil, err
		}
		_ = c.SetReadDeadline(time.Now().Add(wait))
		n, rerr := c.Read(buf)
		if err = rerr; err != nil {
			continue
		}
		if n < size || buf[0] != 0 || buf[1] != req[1]|0x80 {
			return nil, errors.New("not a NAT-PMP answer")
		}
		if code := binary.BigEndian.Uint16(buf[2:]); code != 0 {
			return nil, fmt.Errorf("NAT-PMP: refused (%d)", code)
		}
		return buf[:n], nil
	}
	return nil, errors.Join(errors.New("NAT-PMP: no answer"), err)
}

func (r *router) pmpIP(ctx context.Context) (netip.Addr, error) {
	b, err := pmpAsk(ctx, r.pmp, []byte{0, 0}, 12)
	if err != nil {
		return netip.Addr{}, err
	}
	return netip.AddrFrom4([4]byte(b[8:12])), nil
}

func (r *router) pmpMap(ctx context.Context, in, out uint16, lease time.Duration) (uint16, error) {
	req := []byte{0, 1, 0, 0}
	req = binary.BigEndian.AppendUint16(req, in)
	if lease == 0 {
		out = 0
	}
	req = binary.BigEndian.AppendUint16(req, out)
	req = binary.BigEndian.AppendUint32(req, uint32(lease/time.Second))
	b, err := pmpAsk(ctx, r.pmp, req, 16)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b[10:]), nil
}

// ---------- UPnP Internet gateway ----------

// Only the router may answer, and only with addresses of its own: any other
// device in the network could send us anywhere.
func (r *router) own(u *url.URL) bool {
	a, err := netip.ParseAddr(u.Hostname())
	return err == nil && a == r.gw && u.Scheme == "http"
}

func (r *router) client() *http.Client {
	return &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, // no proxy
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (r *router) findUPnP(ctx context.Context, ask []string) (control, service string) {
	c, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(r.local, 0)))
	if err != nil {
		return "", ""
	}
	defer c.Close()
	for _, to := range ask {
		if a, err := net.ResolveUDPAddr("udp4", to); err == nil {
			for _, what := range []string{"urn:schemas-upnp-org:device:InternetGatewayDevice:1", "urn:schemas-upnp-org:device:InternetGatewayDevice:2"} {
				_, _ = c.WriteTo([]byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: "+what+"\r\n\r\n"), a)
			}
		}
	}
	end := time.Now().Add(1500 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	_ = c.SetReadDeadline(end)
	defer context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })()
	buf, seen := make([]byte, 2048), map[string]bool{}
	for {
		n, from, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			return "", ""
		}
		if from.Addr().Unmap() != r.gw {
			continue
		}
		for line := range strings.SplitSeq(string(buf[:n]), "\n") {
			k, v, _ := strings.Cut(line, ":")
			if v = strings.TrimSpace(v); !strings.EqualFold(strings.TrimSpace(k), "location") || seen[v] || len(seen) >= 8 {
				continue
			}
			seen[v] = true
			if control, service = r.describe(ctx, v); control != "" {
				return control, service
			}
		}
	}
}

// describe reads the router's description for the service that gives ports.
func (r *router) describe(ctx context.Context, location string) (control, service string) {
	base, err := url.Parse(location)
	if err != nil || !r.own(base) {
		return "", ""
	}
	req, err := http.NewRequestWithContext(ctx, "GET", location, nil)
	if err != nil {
		return "", ""
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	x := xml.NewDecoder(io.LimitReader(resp.Body, 256<<10))
	for {
		t, err := x.Token()
		if err != nil {
			return "", ""
		}
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == "service" {
			var s struct {
				Type    string `xml:"serviceType"`
				Control string `xml:"controlURL"`
			}
			if x.DecodeElement(&s, &e) != nil {
				return "", ""
			}
			s.Type = strings.TrimSpace(s.Type)
			if !strings.Contains(s.Type, ":WANIPConnection:") && !strings.Contains(s.Type, ":WANPPPConnection:") {
				continue
			}
			if u, err := base.Parse(strings.TrimSpace(s.Control)); err == nil && r.own(u) {
				return u.String(), s.Type
			}
		}
	}
}

// call posts one action and returns the text of the wanted element.
func (r *router) call(ctx context.Context, action, want string, args ...string) (string, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:` + action + ` xmlns:u="`)
	_ = xml.EscapeText(&b, []byte(r.service))
	b.WriteString(`">`)
	for i := 0; i < len(args); i += 2 {
		b.WriteString("<" + args[i] + ">" + args[i+1] + "</" + args[i] + ">") // our own numbers and names
	}
	b.WriteString(`</u:` + action + `></s:Body></s:Envelope>`)
	req, err := http.NewRequestWithContext(ctx, "POST", r.control, &b)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+r.service+"#"+action+`"`)
	resp, err := r.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		want = "errorCode"
	}
	x, text := xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)), ""
	for want != "" {
		t, err := x.Token()
		if err != nil {
			break
		}
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == want {
			_ = x.DecodeElement(&text, &e)
			break
		}
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("UPnP %s: refused (%d %.8q)", action, resp.StatusCode, text)
	}
	return strings.TrimSpace(text), nil
}

func (r *router) upnpIP(ctx context.Context) (netip.Addr, error) {
	s, err := r.call(ctx, "GetExternalIPAddress", "NewExternalIPAddress")
	if err != nil {
		return netip.Addr{}, err
	}
	return netip.ParseAddr(s)
}

// shortcut: routers that only give ports for ever (error 725) are left alone,
// so that none stays open after a crash.
func (r *router) upnpMap(ctx context.Context, in, out uint16, lease time.Duration) (uint16, error) {
	args := []string{"NewRemoteHost", "", "NewExternalPort", strconv.Itoa(int(out)), "NewProtocol", "UDP"}
	if lease == 0 {
		_, err := r.call(ctx, "DeletePortMapping", "", args...)
		return out, err
	}
	_, err := r.call(ctx, "AddPortMapping", "", append(args, "NewInternalPort", strconv.Itoa(int(in)), "NewInternalClient", r.local.String(),
		"NewEnabled", "1", "NewPortMappingDescription", "MyDesk", "NewLeaseDuration", strconv.Itoa(int(lease/time.Second)))...)
	return out, err
}

// ---------- in the connection's answer ----------

// withCandidate adds an address to an SDP answer, after the candidate whose
// port it leads to.
func withCandidate(sdp string, local netip.AddrPort, outside netip.AddrPort) string {
	if strings.Contains(sdp, fmt.Sprintf(" %s %d typ ", outside.Addr(), outside.Port())) {
		return sdp // STUN found the same one
	}
	mark := fmt.Sprintf(" %s %d typ host", local.Addr(), local.Port())
	at := strings.Index(sdp, mark)
	if at < 0 {
		return sdp
	}
	end := strings.Index(sdp[at:], "\r\n")
	if end < 0 {
		return sdp
	}
	at += end + 2
	return sdp[:at] + fmt.Sprintf("a=candidate:7201 1 udp 1694498815 %s %d typ srflx raddr %s rport %d\r\n",
		outside.Addr(), outside.Port(), local.Addr(), local.Port()) + sdp[at:]
}
