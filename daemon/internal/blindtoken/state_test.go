package blindtoken

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestIssuerStatePersistsDigestContainingNUL(t *testing.T) {
	f := newTokenFixture(t)
	clock := func() time.Time { return f.now }
	root := t.TempDir()
	issuerPath := filepath.Join(root, "issuer", "state.json")
	cfg := IssuerConfig{
		Keys: []IssuerKey{{Key: f.key, PrivateKey: f.priv}}, MaxPerDevice: 2,
		StatePath: issuerPath, Now: clock,
	}
	issuer, err := NewIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var digest [32]byte // contains NUL bytes, exercising raw binary keys
	usageKey := string(digest[:]) + "\x00" + f.key.ID
	issuer.devices[usageKey] = deviceUsage{count: 1, expires: f.key.ExpiresMs}
	if err := issuer.saveStateLocked(); err != nil {
		t.Fatalf("save state with NUL digest: %v", err)
	}
	reloaded, err := NewIssuer(cfg)
	if err != nil {
		t.Fatalf("reload state with NUL digest: %v", err)
	}
	if got := reloaded.devices[usageKey]; got.count != 1 || got.expires != f.key.ExpiresMs {
		t.Fatalf("reloaded usage = %+v", got)
	}
}

func TestBlindTokenPersistentIssuerAndVerifierState(t *testing.T) {
	f := newTokenFixture(t)
	defer f.server.Close()
	now := f.now
	clock := func() time.Time { return now }
	root := t.TempDir()
	issuerPath := filepath.Join(root, "issuer", "state.json")
	issuerCfg := IssuerConfig{
		Keys: []IssuerKey{{Key: f.key, PrivateKey: f.priv}}, MaxPerDevice: 2,
		StatePath: issuerPath, Now: clock,
	}
	issuer1, err := NewIssuer(issuerCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv1 := httptest.NewTLSServer(issuer1.Handler())
	client1, err := NewIssueClient(IssueClientConfig{
		URL: srv1.URL + IssueHandlerPath, HTTP: srv1.Client(), Keys: f.keys,
		DeviceKey: f.devicePriv, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, proof1, err := client1.Issue(ctx, f.key.ID)
	if err != nil {
		t.Fatalf("persistent issue 1: %v", err)
	}
	_, proof2, err := client1.Issue(ctx, f.key.ID)
	if err != nil {
		t.Fatalf("persistent issue 2: %v", err)
	}
	if _, _, err := client1.Issue(ctx, f.key.ID); !errors.Is(err, ErrIssuanceCap) {
		t.Fatalf("cap error = %v", err)
	}
	srv1.Close()
	if runtime.GOOS != "windows" {
		info, err := os.Stat(issuerPath)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("issuer state file mode = %v err=%v", info, err)
		}
		dirInfo, err := os.Stat(filepath.Dir(issuerPath))
		if err != nil || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("issuer state dir mode = %v err=%v", dirInfo, err)
		}
	}
	rawState, err := os.ReadFile(issuerPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawState, f.devicePub) || bytes.Contains(rawState, proof1) ||
		strings.Contains(string(rawState), string(f.devicePub)) {
		t.Fatalf("issuer state leaked raw device key/token material: %s", rawState)
	}
	// Restarting reloads the device cap without the raw device key.
	issuer2, err := NewIssuer(issuerCfg)
	if err != nil {
		t.Fatalf("restart issuer: %v", err)
	}
	srv2 := httptest.NewTLSServer(issuer2.Handler())
	defer srv2.Close()
	client2, err := NewIssueClient(IssueClientConfig{
		URL: srv2.URL + IssueHandlerPath, HTTP: srv2.Client(), Keys: f.keys,
		DeviceKey: f.devicePriv, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client2.Issue(ctx, f.key.ID); !errors.Is(err, ErrIssuanceCap) {
		t.Fatalf("cap not persisted: %v", err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientOther, err := NewIssueClient(IssueClientConfig{
		URL: srv2.URL + IssueHandlerPath, HTTP: srv2.Client(), Keys: f.keys,
		DeviceKey: otherPriv, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := clientOther.Issue(ctx, f.key.ID); err != nil {
		t.Fatalf("other device after restart: %v", err)
	}
	// Malformed, unknown-field and insecure state files fail closed.
	for name, mutate := range map[string]func() error{
		"bad json": func() error { return os.WriteFile(issuerPath, []byte("{bad"), 0o600) },
		"unknown": func() error {
			return os.WriteFile(issuerPath, []byte(`{"v":0,"devices":[],"prompt":"x"}`), 0o600)
		},
		"mode": func() error {
			if runtime.GOOS == "windows" {
				return os.WriteFile(issuerPath, []byte(`{"v":0,"devices":[],"prompt":"x"}`), 0o600)
			}
			return os.Chmod(issuerPath, 0o644)
		},
	} {
		backup, _ := os.ReadFile(issuerPath)
		_ = os.Chmod(issuerPath, 0o600)
		if err := mutate(); err != nil {
			t.Fatal(err)
		}
		if _, err := NewIssuer(issuerCfg); !errors.Is(err, ErrIssuerState) {
			t.Fatalf("%s issuer state error = %v", name, err)
		}
		_ = os.WriteFile(issuerPath, backup, 0o600)
		_ = os.Chmod(issuerPath, 0o600)
	}
	// Failed persistence rolls back the in-memory cap increment.
	issuerPath3 := filepath.Join(root, "issuer3", "state.json")
	issuerCfg3 := issuerCfg
	issuerCfg3.StatePath = issuerPath3
	issuer3, err := NewIssuer(issuerCfg3)
	if err != nil {
		t.Fatal(err)
	}
	srv3 := httptest.NewTLSServer(issuer3.Handler())
	defer srv3.Close()
	client3, err := NewIssueClient(IssueClientConfig{
		URL: srv3.URL + IssueHandlerPath, HTTP: srv3.Client(), Keys: f.keys,
		DeviceKey: f.devicePriv, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client3.Issue(ctx, f.key.ID); err != nil {
		t.Fatalf("issue before save failure: %v", err)
	}
	if err := os.Remove(issuerPath3); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(issuerPath3, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client3.Issue(ctx, f.key.ID); !errors.Is(err, ErrIssuerBusy) {
		t.Fatalf("issuer save failure HTTP error = %v", err)
	}
	if err := os.Remove(issuerPath3); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client3.Issue(ctx, f.key.ID); err != nil {
		t.Fatalf("issue after restored state path: %v", err)
	}
	if _, _, err := client3.Issue(ctx, f.key.ID); !errors.Is(err, ErrIssuanceCap) {
		t.Fatalf("cap after rollback = %v", err)
	}

	verifierPath := filepath.Join(root, "verifier", "state.json")
	verifierCfg := VerifierConfig{Keys: f.keys, StatePath: verifierPath, Now: clock}
	v1, err := NewVerifier(verifierCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := v1.Redeem(proof1); err != nil {
		t.Fatalf("redeem proof1: %v", err)
	}
	if _, _, err := v1.Redeem(proof1); !errors.Is(err, ErrTokenSpent) {
		t.Fatalf("replay proof1 error = %v", err)
	}
	if runtime.GOOS != "windows" {
		vInfo, err := os.Stat(verifierPath)
		if err != nil || vInfo.Mode().Perm() != 0o600 {
			t.Fatalf("verifier state mode = %v err=%v", vInfo, err)
		}
	}
	vRaw, err := os.ReadFile(verifierPath)
	if err != nil || bytes.Contains(vRaw, proof1) || bytes.Contains(vRaw, f.devicePub) {
		t.Fatalf("verifier state leaked token/device bytes: %s err=%v", vRaw, err)
	}
	v2, err := NewVerifier(verifierCfg)
	if err != nil {
		t.Fatalf("restart verifier: %v", err)
	}
	if _, _, err := v2.Redeem(proof1); !errors.Is(err, ErrTokenSpent) {
		t.Fatalf("persisted replay error = %v", err)
	}
	if _, _, err := v2.Redeem(proof2); err != nil {
		t.Fatalf("redeem proof2 after restart: %v", err)
	}
	if v2.SpentCount() != 2 {
		t.Fatalf("persisted spent count = %d", v2.SpentCount())
	}
	for name, mutate := range map[string]func() error{
		"bad json": func() error { return os.WriteFile(verifierPath, []byte("[]"), 0o600) },
		"unknown": func() error {
			return os.WriteFile(verifierPath, []byte(`{"v":0,"spent":[],"extra":1}`), 0o600)
		},
		"mode": func() error {
			if runtime.GOOS == "windows" {
				return os.WriteFile(verifierPath, []byte(`{"v":0,"spent":[],"extra":1}`), 0o600)
			}
			return os.Chmod(verifierPath, 0o644)
		},
	} {
		backup, _ := os.ReadFile(verifierPath)
		_ = os.Chmod(verifierPath, 0o600)
		if err := mutate(); err != nil {
			t.Fatal(err)
		}
		if _, err := NewVerifier(verifierCfg); !errors.Is(err, ErrVerifierState) {
			t.Fatalf("%s verifier state error = %v", name, err)
		}
		_ = os.WriteFile(verifierPath, backup, 0o600)
		_ = os.Chmod(verifierPath, 0o600)
	}
	// Failed persistence rolls back spent recording.
	verifierPath3 := filepath.Join(root, "verifier3", "state.json")
	v3, err := NewVerifier(VerifierConfig{Keys: f.keys, StatePath: verifierPath3, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := v3.Redeem(proof1); err != nil {
		t.Fatalf("redeem before verifier save failure: %v", err)
	}
	if err := os.Remove(verifierPath3); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(verifierPath3, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v3.Redeem(proof2); !errors.Is(err, ErrVerifierState) {
		t.Fatalf("verifier save failure error = %v", err)
	}
	if err := os.Remove(verifierPath3); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v3.Redeem(proof2); err != nil {
		t.Fatalf("redeem proof2 after rollback: %v", err)
	}
	if _, _, err := v3.Redeem(proof2); !errors.Is(err, ErrTokenSpent) {
		t.Fatalf("replay proof2 after rollback = %v", err)
	}
}
