package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

//go:embed all:web
var webFS embed.FS

func main() {
	addr := flag.String("addr", ":8080", "listen address (ignored with -domain)")
	data := flag.String("data", "./data", "data directory (devices.json, certs)")
	key := flag.String("key", "", "server key hosts must present (env MYDESK_SERVER_KEY)")
	web := flag.String("web", "", "serve the web client from this directory instead of the embedded copy")
	domain := flag.String("domain", "", "public domain: enables Let's Encrypt TLS on :443 and redirect on :80")
	trust := flag.Bool("trust-proxy", false, "honour CF-Connecting-IP / X-Forwarded-For from any peer")
	flag.Parse()

	if *key == "" {
		*key = os.Getenv("MYDESK_SERVER_KEY")
	}
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	srv, err := newServer(Config{DataDir: *data, Key: *key, WebDir: *web, TrustProxy: *trust}, sub)
	if err != nil {
		log.Fatalf("start: %v", err)
	}
	defer srv.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	servers := []*http.Server{}
	errc := make(chan error, 2)
	if *domain != "" {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(*domain),
			Cache:      autocert.DirCache(filepath.Join(*data, "certs")),
		}
		tlsSrv := &http.Server{Addr: ":443", Handler: srv.Handler(), TLSConfig: m.TLSConfig(), ReadHeaderTimeout: 15 * time.Second}
		httpSrv := &http.Server{Addr: ":80", Handler: m.HTTPHandler(nil), ReadHeaderTimeout: 15 * time.Second}
		servers = append(servers, tlsSrv, httpSrv)
		go func() { errc <- tlsSrv.ListenAndServeTLS("", "") }()
		go func() { errc <- httpSrv.ListenAndServe() }()
		log.Printf("mydesk-server %s serving https://%s (needKey=%v)", version, *domain, *key != "")
	} else {
		s := &http.Server{Addr: *addr, Handler: srv.Handler(), ReadHeaderTimeout: 15 * time.Second}
		servers = append(servers, s)
		go func() { errc <- s.ListenAndServe() }()
		log.Printf("mydesk-server %s listening on %s (needKey=%v)", version, *addr, *key != "")
	}

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	case <-ctx.Done():
		log.Print("shutting down")
	}
	srv.Close() // drop websockets so Shutdown doesn't wait on them
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
}
