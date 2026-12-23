// qm-tracker is the Phase 0 MVP peer tracker (SPEC §6 /v0/announce plus a
// read-only /v0/peers lookup). Run behind an HTTPS reverse proxy in production; loopback
// HTTP is fine for local/development tests.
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

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func buildTracker(ttl time.Duration, interval int, operatorRoots string, operatorRevocations []string) (*tracker.Tracker, error) {
	models, err := chainplan.Models()
	if err != nil {
		return nil, fmt.Errorf("shared models: %w", err)
	}
	tr := tracker.New(ttl, interval)
	tr.SetChainModels(models)
	operatorRoots = strings.TrimSpace(operatorRoots)
	if operatorRoots == "" {
		if len(operatorRevocations) > 0 {
			return nil, errors.New("-operator-roots is required with -operator-revocation")
		}
		return tr, nil
	}
	verifier, err := rolecert.LoadRouteVerifier(operatorRoots, "", operatorRevocations)
	if err != nil {
		return nil, fmt.Errorf("operator roots: %w", err)
	}
	tr.SetOperatorVerifier(verifier)
	return tr, nil
}

func newServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       2 * time.Minute, // otherwise ReadTimeout applies between requests
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "listen address")
	ttl := flag.Duration("ttl", time.Hour, "peer announce TTL")
	interval := flag.Int("interval", 1800, "announce interval seconds returned to clients")
	operatorRoots := flag.String("operator-roots", os.Getenv("QUILTMESH_OPERATOR_ROOTS"), "optional JSON file pinning project/operator role-certificate roots for seeding announces and route hints")
	var operatorRevocations []string
	for _, p := range strings.Split(os.Getenv("QUILTMESH_OPERATOR_REVOCATIONS"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			operatorRevocations = append(operatorRevocations, p)
		}
	}
	flag.Func("operator-revocation", "signed operator revocation-list DSSE envelope (repeatable; requires -operator-roots)", func(v string) error {
		if v = strings.TrimSpace(v); v != "" {
			operatorRevocations = append(operatorRevocations, v)
		}
		return nil
	})
	trustProxy := flag.Bool("trust-proxy", false, "take client addresses from the last X-Forwarded-For entry; only behind a reverse proxy that sets it")
	flag.Parse()

	tr, err := buildTracker(*ttl, *interval, *operatorRoots, operatorRevocations)
	if err != nil {
		log.Fatal(err)
	}
	tr.SetTrustProxy(*trustProxy)
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	srv := newServer(tr.Handler())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				tr.DropExpired()
			}
		}
	}()
	log.Printf("qm-tracker ready at http://%s", ln.Addr())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
