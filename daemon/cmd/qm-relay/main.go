// qm-relay runs the reference HTTPS opaque-frame relay for the sharednet
// Shared-mode transport. It forwards padded encrypted frames between
// per-session requester/donor mailboxes over bounded in-memory queues, never
// decrypts or logs payloads, and requires TLS certificates for every listener.
// Iroh relay deployment and separate-host packet-capture evidence remain
// operational work described in 13-relay-operator-runbook.md.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "qm-relay:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("qm-relay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:8790", "TLS listen address")
	certPath := fs.String("tls-cert", os.Getenv("QUILTMESH_RELAY_TLS_CERT"), "TLS certificate PEM file")
	keyPath := fs.String("tls-key", os.Getenv("QUILTMESH_RELAY_TLS_KEY"), "TLS private key PEM file")
	ttl := fs.Duration("session-ttl", 10*time.Minute, "idle relay mailbox expiry")
	maxSessions := fs.Int("max-sessions", 4096, "maximum concurrent relay sessions")
	maxAddr := fs.Int("max-sessions-per-address", 64, "maximum concurrent relay sessions one client address may open")
	trustProxy := fs.Bool("trust-proxy", false, "take client addresses from X-Forwarded-For; only behind a proxy that sets it")
	maxWait := fs.Duration("max-wait", 500*time.Millisecond, "maximum long-poll wait per request")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: qm-relay [-addr HOST:PORT] -tls-cert FILE -tls-key FILE")
	}
	if *showVersion {
		fmt.Fprintln(stdout, "qm-relay", version)
		return nil
	}
	if strings.TrimSpace(*certPath) == "" || strings.TrimSpace(*keyPath) == "" {
		return errors.New("-tls-cert and -tls-key are required (TLS only; plaintext listeners are refused)")
	}
	if *ttl <= 0 || *maxSessions <= 0 || *maxAddr <= 0 || *maxWait <= 0 || *maxWait > 5*time.Second {
		return errors.New("invalid relay bounds")
	}
	cert, err := tls.LoadX509KeyPair(*certPath, *keyPath)
	if err != nil {
		return errors.New("invalid TLS certificate/key files")
	}
	relay := sharednet.NewRelay(sharednet.RelayConfig{
		TTL: *ttl, MaxSessions: *maxSessions, MaxWait: *maxWait,
		MaxAddressSessions: *maxAddr, TrustProxy: *trustProxy,
	})
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	tlsLn := tls.NewListener(ln, tlsCfg)
	srv := &http.Server{
		Handler:           relay.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		relay.Close()
	}()
	fmt.Fprintf(stdout, "qm-relay %s listening TLS on %s (opaque frames only)\n", version, ln.Addr())
	if err := srv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
		relay.Close()
		return err
	}
	relay.Close()
	return nil
}
