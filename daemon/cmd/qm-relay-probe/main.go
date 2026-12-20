// qm-relay-probe is a synthetic external check for a public opaque-frame
// relay. It verifies the relay's public TLS certificate chain and remaining
// lifetime, then sends one random canary frame each way between a throwaway
// requester and donor mailbox and checks it arrives unchanged. The canary is
// random bytes, never user data. It prints one JSON line and exits non-zero
// on any failure, so a scheduler can alert on the exit status.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

const canaryBytes = 256

// Result is the probe's single-line JSON report.
type Result struct {
	OK           bool    `json:"ok"`
	Relay        string  `json:"relay"`
	CertDaysLeft float64 `json:"certDaysLeft,omitempty"`
	RoundTripMs  int64   `json:"roundTripMs,omitempty"`
	Error        string  `json:"error,omitempty"`
}

type deps struct {
	client   *http.Client
	certDays func(ctx context.Context, host string) (float64, error)
	now      func() time.Time
}

func main() {
	d := deps{
		client:   sharednet.DefaultTLSClient(),
		certDays: publicCertDays,
		now:      time.Now,
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, d))
}

func run(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("qm-relay-probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	relayURL := fs.String("relay", "", "relay base URL (https://host)")
	timeout := fs.Duration("timeout", 20*time.Second, "overall probe timeout")
	minDays := fs.Float64("min-cert-days", 14, "fail when the TLS certificate expires sooner than this many days")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *relayURL == "" || *timeout <= 0 || *minDays < 0 {
		fmt.Fprintln(stderr, "usage: qm-relay-probe -relay https://HOST [-timeout 20s] [-min-cert-days 14]")
		return 2
	}
	res := probe(*relayURL, *timeout, *minDays, d)
	_ = json.NewEncoder(stdout).Encode(res)
	if !res.OK {
		return 1
	}
	return 0
}

func probe(relayURL string, timeout time.Duration, minDays float64, d deps) Result {
	res := Result{Relay: relayURL}
	fail := func(err error) Result {
		res.OK = false
		res.Error = err.Error()
		return res
	}
	u, err := url.Parse(relayURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fail(errors.New("relay must be an https URL"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	days, err := d.certDays(ctx, u.Host)
	if err != nil {
		return fail(fmt.Errorf("tls: %v", err))
	}
	res.CertDaysLeft = float64(int64(days*10)) / 10
	if days < minDays {
		return fail(fmt.Errorf("tls: certificate expires in %.1f days (minimum %.0f)", days, minDays))
	}

	ticket, err := randomHex(16)
	if err != nil {
		return fail(err)
	}
	session, err := randomHex(12)
	if err != nil {
		return fail(err)
	}
	session = "probe-" + session
	endpoint := func(role relaywire.Role) (*sharednet.Endpoint, error) {
		return sharednet.NewEndpoint(sharednet.EndpointConfig{
			RelayURL: relayURL, RelayTicket: ticket, SessionID: session,
			Role: role, HTTP: d.client,
		})
	}
	requester, err := endpoint(relaywire.RoleRequester)
	if err != nil {
		return fail(err)
	}
	donor, err := endpoint(relaywire.RoleDonor)
	if err != nil {
		return fail(err)
	}

	start := d.now()
	if err := relayOnce(ctx, requester, donor); err != nil {
		return fail(fmt.Errorf("requester to donor: %v", err))
	}
	if err := relayOnce(ctx, donor, requester); err != nil {
		return fail(fmt.Errorf("donor to requester: %v", err))
	}
	res.RoundTripMs = d.now().Sub(start).Milliseconds()
	res.OK = true
	return res
}

func relayOnce(ctx context.Context, from, to *sharednet.Endpoint) error {
	canary := make([]byte, canaryBytes)
	if _, err := rand.Read(canary); err != nil {
		return err
	}
	if err := from.Send(ctx, canary); err != nil {
		return err
	}
	got, err := to.Recv(ctx)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, canary) {
		return errors.New("frame changed in transit")
	}
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// publicCertDays dials host (default port 443), verifies the presented chain
// against the system roots for that name, and returns days until the leaf
// certificate expires.
func publicCertDays(ctx context.Context, host string) (float64, error) {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	} else {
		host = net.JoinHostPort(host, "443")
	}
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: name, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	state := conn.(*tls.Conn).ConnectionState()
	return leafDays(state.PeerCertificates, time.Now())
}

func leafDays(chain []*x509.Certificate, now time.Time) (float64, error) {
	if len(chain) == 0 {
		return 0, errors.New("no certificate presented")
	}
	return chain[0].NotAfter.Sub(now).Hours() / 24, nil
}
