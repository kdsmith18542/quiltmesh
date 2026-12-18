// qm-tracker is the Phase 0 MVP peer tracker (SPEC §6 /v0/announce plus a
// read-only /v0/peers lookup). Run behind HTTPS/Caddy in production; loopback
// HTTP is fine for local/development tests.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "listen address")
	ttl := flag.Duration("ttl", time.Hour, "peer announce TTL")
	interval := flag.Int("interval", 1800, "announce interval seconds returned to clients")
	flag.Parse()

	tr := tracker.New(*ttl, *interval)
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{
		Handler:           tr.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Printf("qm-tracker ready at http://%s", ln.Addr())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
