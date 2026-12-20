package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func TestDaemonRouteLabelsFromVerifiedOperatorCertificate(t *testing.T) {
	env := setup(t)
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	certPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: signer.Keys()}
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost,
		NodeKey: rolecert.FormatNodeKey(certPub), PrivacyClass: rolecert.PrivacySharedDonorReadable,
		Capabilities: []string{"inference"}, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: "boost-1", RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, certEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.srv.routeLabels = rolecert.NewRouteLabeler(verifier, func() time.Time { return now })

	// Local mode labels are local-private and never carry operator trust.
	w := request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("local status = %d %s", w.Code, w.Body)
	}
	var status struct {
		Labels rolecert.Labels `json:"labels"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Labels.OperatorProvenance != rolecert.OperatorNone || status.Labels.ContentReadability != rolecert.ReadabilityLocalPrivate || status.Labels.Verification.OperatorRole {
		t.Fatalf("local labels = %+v", status.Labels)
	}

	// Shared mode derives operator labels from the pinned-root certificate.
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	w = request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Labels.OperatorProvenance != rolecert.OperatorProjectBoost ||
		status.Labels.ContentReadability != rolecert.ReadabilitySharedDonorReadable ||
		!status.Labels.Verification.OperatorRole {
		t.Fatalf("shared operator labels = %+v", status.Labels)
	}

	// An expired certificate falls back to ordinary-donor labels at request
	// time (never raising operator trust).
	env.srv.routeLabels = rolecert.NewRouteLabeler(verifier, func() time.Time { return cert.ExpiresAt })
	w = request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Labels.OperatorProvenance != rolecert.OperatorOrdinaryDonor || status.Labels.Verification.OperatorRole {
		t.Fatalf("expired shared labels = %+v", status.Labels)
	}

	// Chat streams always carry the daemon-decided Local route labels as the
	// first SSE event, and preview catalog manifests report preview verification.
	modelFile := filepath.Join(env.dir, "model.gguf")
	if err := writeFile(modelFile, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	if err := env.st.MarkDownloaded(store.LocalModel{
		ID: "qwen3-0.6b-q8", Path: modelFile, Size: 11, SHA256: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}
	env.srv.routeLabels = rolecert.NewRouteLabeler(verifier, func() time.Time { return now })
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	w = request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body)
	if w.Code != http.StatusOK {
		t.Fatalf("chat status = %d %s", w.Code, w.Body)
	}
	line := strings.SplitN(w.Body.String(), "\n", 2)[0]
	if !strings.HasPrefix(line, "data: ") {
		t.Fatalf("first SSE line = %q", line)
	}
	var event struct {
		Labels rolecert.Labels `json:"labels"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
		t.Fatal(err)
	}
	if event.Labels.OperatorProvenance != rolecert.OperatorNone ||
		event.Labels.ContentReadability != rolecert.ReadabilityLocalPrivate ||
		event.Labels.Verification.Manifest != rolecert.ManifestPreview {
		t.Fatalf("chat route labels = %+v", event.Labels)
	}
}
