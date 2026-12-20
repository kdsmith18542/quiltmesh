package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestQmRelayFlagsFailClosedAndVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"-version"}, &out, &errOut); err != nil || !strings.Contains(out.String(), "qm-relay") {
		t.Fatalf("version = %q err=%v", out.String(), err)
	}
	for name, args := range map[string][]string{
		"missing tls":    {},
		"plain listener": {"-addr", "127.0.0.1:0"},
		"bad bounds":     {"-tls-cert", "cert.pem", "-tls-key", "key.pem", "-max-sessions", "0"},
		"extra args":     {"-version", "extra"},
	} {
		if err := run(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("%s accepted invalid args %v", name, args)
		}
	}
	// Missing TLS files fail closed without binding a listener.
	if err := run([]string{"-addr", "127.0.0.1:0", "-tls-cert", "/nonexistent/cert.pem", "-tls-key", "/nonexistent/key.pem"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("missing TLS files accepted")
	}
}
