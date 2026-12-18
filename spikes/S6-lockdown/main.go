// S6 spike: llama-server reachable only by the daemon (throwaway).
//
// llama-server listens on a Unix socket inside a 0700 directory and also
// requires a per-session API key (given through the environment, never
// argv). The daemon is its only client. The daemon's own API, for the
// GUI, is on loopback TCP with three checks: exact Host header (stops DNS
// rebinding), no foreign Origin (stops web pages), and a bearer token.
//
//	qm-s6 --llama ./llama-server --model m.gguf [--ngl 99] [--state dir]
//
// Writes <state>/daemon.json (0600): {"url": "http://127.0.0.1:PORT", "token": "..."}
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func secret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Origins the GUI uses (Tauri v2 webview). Anything else is a web page.
var appOrigins = map[string]bool{"tauri://localhost": true, "http://tauri.localhost": true, "https://tauri.localhost": true}

func main() {
	llama := flag.String("llama", "llama-server", "llama-server binary")
	model := flag.String("model", "", "model file")
	ngl := flag.Int("ngl", 99, "GPU layers")
	state := flag.String("state", "", "private state dir (default: a new temp dir)")
	exposeKey := flag.Bool("test-expose-key", false, "lab only: write the llama key to <state>/llama.key for the latency test")
	flag.Parse()

	dir := *state
	if dir == "" {
		d, err := os.MkdirTemp("", "qm-s6-")
		if err != nil {
			log.Fatal(err)
		}
		dir = d
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatal(err)
	}
	_ = os.Chmod(dir, 0o700)
	sock := filepath.Join(dir, "llama.sock")
	_ = os.Remove(sock)
	llamaKey, daemonToken := secret(), secret()
	if *exposeKey {
		_ = os.WriteFile(filepath.Join(dir, "llama.key"), []byte(llamaKey), 0o600)
	}

	// 1. executor: Unix socket only, key from the environment
	cmd := exec.Command(*llama, "--host", sock, "-m", *model, "-ngl", strconv.Itoa(*ngl),
		"--no-webui", "-c", "4096")
	cmd.Env = append(os.Environ(), "LLAMA_API_KEY="+llamaKey)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	setPlatformAttrs(cmd)
	if err := cmd.Start(); err != nil {
		log.Fatal(err)
	}
	llamaClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		DisableCompression: true,
	}}
	for i := 0; ; i++ {
		r, err := llamaClient.Get("http://llama/health")
		if err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				break
			}
		}
		if i > 600 {
			log.Fatal("llama-server did not become healthy")
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 2. daemon API for the GUI
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	okHost := map[string]bool{fmt.Sprintf("127.0.0.1:%d", port): true, fmt.Sprintf("localhost:%d", port): true}
	guard := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !okHost[r.Host] {
				http.Error(w, "bad host", http.StatusMisdirectedRequest) // DNS rebinding
				return
			}
			if o := r.Header.Get("Origin"); o != "" && !appOrigins[o] {
				http.Error(w, "web pages may not call the daemon", http.StatusForbidden)
				return
			}
			if r.Method == http.MethodOptions {
				http.Error(w, "no preflight", http.StatusForbidden) // no CORS at all
				return
			}
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(tok), []byte(daemonToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	mux := http.NewServeMux()
	// Only the routes the GUI needs, never the whole llama-server API.
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "POST", "http://llama/v1/chat/completions", io.LimitReader(r.Body, 1<<20))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+llamaKey)
		resp, err := llamaClient.Do(req)
		if err != nil {
			http.Error(w, "executor unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for _, h := range []string{"Content-Type", "Cache-Control"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		fl, _ := w.(http.Flusher)
		buf := make([]byte, 16<<10)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				if fl != nil {
					fl.Flush() // stream tokens as they come
				}
			}
			if err != nil {
				return
			}
		}
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	srv := &http.Server{Handler: guard(mux), ReadHeaderTimeout: 5 * time.Second}

	info, _ := json.Marshal(map[string]string{"url": fmt.Sprintf("http://127.0.0.1:%d", port), "token": daemonToken, "llama_socket": sock})
	if err := os.WriteFile(filepath.Join(dir, "daemon.json"), info, 0o600); err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "S6 READY state=%s port=%d\n", dir, port)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		_ = srv.Close()
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
		_ = os.Remove(sock)
		os.Exit(0)
	}()
	log.Fatal(srv.Serve(ln))
}
