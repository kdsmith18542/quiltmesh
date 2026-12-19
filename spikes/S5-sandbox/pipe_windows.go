//go:build windows

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// pipeServe serves a tiny HTTP API on a named pipe (run inside the
// AppContainer). It tries each name in order and reports which one worked.
func pipeServe(argv []string) {
	fs := flag.NewFlagSet("pipe-serve", flag.ExitOnError)
	secs := fs.Int("secs", 60, "serve for this long")
	sddl := fs.String("sddl", "", "pipe security descriptor (default: owner only)")
	_ = fs.Parse(argv)
	names := fs.Args()
	var l net.Listener
	var err error
	for _, n := range names {
		l, err = winio.ListenPipe(n, &winio.PipeConfig{SecurityDescriptor: *sddl})
		fmt.Printf("listen %s: %v\n", n, errText(err))
		if err == nil {
			break
		}
	}
	if l == nil {
		os.Exit(1)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok from inside")
	})}
	go func() { _ = srv.Serve(l) }()
	time.Sleep(time.Duration(*secs) * time.Second)
}

// pipeGet calls the pipe API from outside; tries each path.
func pipeGet(argv []string) {
	fs := flag.NewFlagSet("pipe-get", flag.ExitOnError)
	_ = fs.Parse(argv)
	ok := false
	for _, p := range fs.Args() {
		path := p
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			t := 3 * time.Second
			return winio.DialPipe(path, &t)
		}}}
		resp, err := c.Get("http://pipe/api/status")
		if err != nil {
			fmt.Printf("GET via %s: %v\n", path, short(err))
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		fmt.Printf("GET via %s: %s %q\n", path, resp.Status, b)
		ok = true
	}
	if !ok {
		os.Exit(1)
	}
}

func sessionID() uint32 {
	var s uint32
	_ = windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &s)
	return s
}

func pipeInfo() {
	sid, err := containerSID("quiltmesh.s5")
	if err != nil {
		die(err.Error())
	}
	fmt.Printf(`\\.\pipe\Sessions\%d\AppContainerNamedObjects\%s`+"\n", sessionID(), sid.String())
}
