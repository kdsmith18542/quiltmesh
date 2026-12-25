// qm-requests serves the metadata-only Model requests/vote API from
// 10-model-catalogue-and-requests.md. It accepts no model weights or file
// uploads, stores no voter identity/IP/bucket, and is meant to run behind
// an HTTPS reverse proxy or on loopback for development.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/requests"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

func readAdminToken(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !securefile.Private(path, st) {
		return "", fmt.Errorf("admin token file %s is group/world accessible (want 0600)", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("admin token file is empty")
	}
	return tok, nil
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8788", "listen address")
	data := flag.String("data", "requests-data/requests.json", "persistent request-board JSON file (0600)")
	adminTokenFile := flag.String("admin-token-file", os.Getenv("QUILTMESH_REQUESTS_ADMIN_TOKEN_FILE"), "optional 0600 file with bearer token for maintainer PATCH/report endpoints")
	trustProxy := flag.Bool("trust-proxy", false, "take client addresses from X-Forwarded-For; only behind a proxy that sets it")
	flag.Parse()

	adminToken, err := readAdminToken(*adminTokenFile)
	if err != nil {
		log.Fatal(err)
	}
	st, err := requests.Open(*data)
	if err != nil {
		log.Fatal(err)
	}
	srv, err := requests.New(requests.Config{Store: st, AdminToken: adminToken, TrustProxy: *trustProxy})
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		for range time.Tick(time.Minute) {
			srv.ForgetPastDays()
		}
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdown)
	}()
	adminState := "disabled"
	if adminToken != "" {
		adminState = "enabled"
	}
	log.Printf("qm-requests ready at http://%s (data %s, admin %s)", ln.Addr(), *data, adminState)
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
