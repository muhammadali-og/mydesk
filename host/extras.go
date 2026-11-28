package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"rsc.io/qr"
)

// ---------- LAN / Tailscale addresses ----------

type hostAddr struct {
	IP        string
	Tailscale bool
}

func localAddrs() []hostAddr {
	var out []hostAddr
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10") // Tailscale range
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, hostAddr{IP: ipn.IP.String(), Tailscale: cgnat.Contains(ipn.IP)})
		}
	}
	return out
}

// primaryIP returns the local IPv4 the OS uses for outbound traffic, i.e. the
// real LAN address rather than VirtualBox/Hyper-V/VPN adapters. Dialing UDP
// sends no packets; it only asks the routing table.
func primaryIP() string {
	c, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// ---------- terminal QR code ----------

// printQR draws a QR code with half-block characters (light modules are
// printed, so it scans on a dark terminal).
func printQR(w io.Writer, text string) {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return
	}
	const quiet = 2
	n := code.Size
	light := func(x, y int) bool {
		if x < 0 || y < 0 || x >= n || y >= n {
			return true
		}
		return !code.Black(x, y)
	}
	var b strings.Builder
	for y := -quiet; y < n+quiet; y += 2 {
		b.WriteString("  ")
		for x := -quiet; x < n+quiet; x++ {
			top, bot := light(x, y), light(x, y+1)
			switch {
			case top && bot:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bot:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\n")
	}
	fmt.Fprint(w, b.String())
}

// ---------- self-signed TLS ----------

func loadOrCreateCert(dir string) (tls.Certificate, error) {
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if c, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "MyDesk " + host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(5, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost", host},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	for _, a := range localAddrs() {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(a.IP))
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

// ---------- Cloudflare quick tunnel ----------

var tunnelURLRe = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

func findCloudflared() (string, error) {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "cloudflared.exe")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("cloudflared"); err == nil {
		return p, nil
	}
	return "", errors.New("cloudflared not found. Install it with:  winget install --id Cloudflare.cloudflared  (or put cloudflared.exe next to mydesk.exe)")
}

// startTunnel launches a Cloudflare quick tunnel to the local server and
// calls onURL with the public https URL once cloudflared reports it.
func startTunnel(ctx context.Context, localURL string, insecureTLS bool, logf func(string, ...any), onURL func(string)) error {
	bin, err := findCloudflared()
	if err != nil {
		return err
	}
	args := []string{"tunnel", "--no-autoupdate", "--url", localURL}
	if insecureTLS {
		args = append(args, "--no-tls-verify")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	hideWindow(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		found := false
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if !found {
				if u := tunnelURLRe.FindString(sc.Text()); u != "" {
					found = true
					onURL(u)
				}
			}
		}
		err := cmd.Wait()
		if ctx.Err() == nil {
			logf("cloudflared exited: %v", err)
		}
	}()
	return nil
}
