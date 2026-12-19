// qm-governor is the separate Phase 2 governor watchdog process. It owns the
// authoritative Shared-mode envelope in a governor-owned state directory
// (separate from the daemon's writable state), enforces lower-only UI raises
// vs native-token approvals, and authorizes short-lived donor leases over
// loopback IPC. If it dies, leases expire and the daemon fails closed for
// Shared work while Local inference remains available.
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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
)

const version = "0.1.0"

func run(stateDir, addr, nativeTokenFile string, guardTTL time.Duration, watchStdin bool) error {
	if err := privacy.DisableCoreDumps(); err != nil {
		log.Printf("privacy: core dumps could not be disabled: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return err
	}
	store, err := watchdog.OpenEnvelopeStore(stateDir)
	if err != nil {
		return err
	}
	apiToken, err := watchdog.RandomToken()
	if err != nil {
		return err
	}
	nativeToken, err := watchdog.LoadOrCreateToken(stateDir, "native-approval.token", nativeTokenFile)
	if err != nil {
		return fmt.Errorf("native approval token: %w", err)
	}
	srv, err := watchdog.NewServer(watchdog.ServerConfig{
		Store:       store,
		APIToken:    apiToken,
		NativeToken: nativeToken,
		GuardTTL:    guardTTL,
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		ln.Close()
		return fmt.Errorf("governor address %s is not loopback", ln.Addr())
	}
	url := fmt.Sprintf("http://%s", ln.Addr().String())
	configPath, err := watchdog.WriteConfigFile(stateDir, url, apiToken, version)
	if err != nil {
		ln.Close()
		return err
	}
	defer os.Remove(configPath)

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.Background() },
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if watchStdin {
		go func() {
			buf := make([]byte, 256)
			for {
				n, err := os.Stdin.Read(buf)
				if n == 0 || err != nil {
					stop()
					return
				}
			}
		}()
	}
	go func() {
		<-ctx.Done()
		srv.RevokeAllLeases()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	log.Printf("qm-governor %s ready at %s (state %s)", version, url, stateDir)
	err = httpSrv.Serve(ln)
	srv.RevokeAllLeases()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	stateDirDefault := os.Getenv("QUILTMESH_GOVERNOR_STATE_DIR")
	if strings.TrimSpace(stateDirDefault) == "" {
		stateDirDefault = watchdog.DefaultStateDir()
	}
	stateDir := flag.String("state-dir", stateDirDefault, "governor-owned private state directory (separate from daemon state)")
	addr := flag.String("addr", "127.0.0.1:0", "loopback listen address for daemon IPC")
	nativeTokenFile := flag.String("native-approval-token-file", os.Getenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE"), "0600 file holding the native approval token (created in governor state dir if empty)")
	guardTTL := flag.Duration("guard-ttl", 5*time.Second, "how long a supervisor guard report is trusted before lease grants fail closed")
	watchStdin := flag.Bool("watch-stdin", false, "exit when stdin closes (for the Tauri supervisor)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("qm-governor", version)
		return
	}
	if err := run(*stateDir, *addr, *nativeTokenFile, *guardTTL, *watchStdin); err != nil {
		log.Fatal(err)
	}
}

var _ = filepath.Separator
