package catalog

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func policyFor(projectKey provenance.SignerKeys, thirdKey provenance.SignerKeys, thirdAck bool) *IndexPolicy {
	return &IndexPolicy{
		Schema: PolicySchemaVersion,
		Indexes: []IndexEntry{
			{ID: "project", Name: "Quiltmesh", Project: true, Trusted: true, SharedEnabled: true, Keys: []provenance.SignerKeys{projectKey}},
			{ID: "partner", Name: "Partner Index", Trusted: true, SharedEnabled: false, Acknowledged: thirdAck, Keys: []provenance.SignerKeys{thirdKey}},
		},
	}
}

func TestIndexPolicyValidationThirdPartyOptInAndWarnings(t *testing.T) {
	_, _, projectSigner, _, _ := signedFixture(t)
	partnerSigner := genSigner(t)
	raw, err := json.Marshal(policyFor(projectSigner.Keys(), partnerSigner.Keys(), false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePolicy(raw); !errors.Is(err, ErrThirdPartyDisabled) {
		t.Fatalf("unacknowledged third-party policy error = %v", err)
	}
	policy, err := ParsePolicy(mustJSONPolicy(t, policyFor(projectSigner.Keys(), partnerSigner.Keys(), true)))
	if err != nil {
		t.Fatal(err)
	}
	warn, err := policy.Warning("partner")
	if err != nil || !strings.Contains(warn, "Third-party index Partner Index") || !strings.Contains(warn, "not reviewed") {
		t.Fatalf("third-party warning = %q err=%v", warn, err)
	}
	if warn, err := policy.Warning("project"); err != nil || warn != "Project index" {
		t.Fatalf("project warning = %q err=%v", warn, err)
	}
	keys, err := policy.TrustedKeys("partner")
	if err != nil || len(keys) != 1 || keys[0] != partnerSigner.Keys() {
		t.Fatalf("partner trusted keys = %+v err=%v", keys, err)
	}
	shared, err := policy.SharedKeys()
	if err != nil || len(shared) != 1 || shared[0] != projectSigner.Keys() {
		t.Fatalf("shared keys = %+v err=%v", shared, err)
	}
	if err := policy.SharedAllowed("project", false); !errors.Is(err, ErrManifestShareOptIn) {
		t.Fatalf("project manifest opt-in error = %v", err)
	}
	if err := policy.SharedAllowed("project", true); err != nil {
		t.Fatalf("project shared allowed: %v", err)
	}
	if err := policy.SharedAllowed("partner", true); !errors.Is(err, ErrSharedNotEnabled) {
		t.Fatalf("partner shared allowed error = %v", err)
	}
	// Removing a trust root stops future follow/shared keys.
	removed, err := policy.Without("project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := removed.TrustedKeys("project"); !errors.Is(err, ErrUntrustedIndex) {
		t.Fatalf("removed project trusted error = %v", err)
	}
	if _, err := removed.SharedKeys(); !errors.Is(err, ErrSharedNotEnabled) {
		t.Fatalf("removed shared keys error = %v", err)
	}
	if _, err := removed.Without("project"); !errors.Is(err, ErrUntrustedIndex) {
		t.Fatalf("double remove error = %v", err)
	}
	// Strict JSON rejects unknown fields/trailing data/duplicate keys.
	for name, bad := range map[string]string{
		"unknown":    `{"schema":0,"indexes":[],"extra":1}`,
		"trailing":   `{"schema":0,"indexes":[]} {}`,
		"empty":      `{"schema":0,"indexes":[]}`,
		"bad schema": `{"schema":1,"indexes":[]}`,
	} {
		if _, err := ParsePolicy([]byte(bad)); err == nil {
			t.Fatalf("parse policy accepted %s", name)
		}
	}
	dup := policyFor(projectSigner.Keys(), partnerSigner.Keys(), true)
	dup.Indexes[1].Keys = append(dup.Indexes[1].Keys, projectSigner.Keys())
	if _, err := ParsePolicy(mustJSONPolicy(t, dup)); err == nil {
		t.Fatal("accepted duplicate signer keys across indexes")
	}
}

func mustJSONPolicy(t *testing.T, p *IndexPolicy) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestIndexPolicyLoadIndexDirAndSharedOptIn(t *testing.T) {
	dir, index, _, m, now := signedFixture(t)
	partner := genSigner(t)
	policy, err := ParsePolicy(mustJSONPolicy(t, policyFor(index.Keys(), partner.Keys(), true)))
	if err != nil {
		t.Fatal(err)
	}
	// Loading project's directory works with its pinned keys.
	entries, _, _, err := policy.LoadIndexDir("project", dir, nil, now)
	if err != nil || len(entries) != 1 {
		t.Fatalf("load project index = %+v err=%v", entries, err)
	}
	// Loading the same directory as third-party fails (wrong trust root).
	if _, _, _, err := policy.LoadIndexDir("partner", dir, nil, now); err == nil {
		t.Fatal("loaded project dir under third-party trust root")
	}
	// Removed index cannot follow or serve Shared mode.
	removed, err := policy.Without("project")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := removed.LoadIndexDir("project", dir, nil, now); !errors.Is(err, ErrUntrustedIndex) {
		t.Fatalf("removed index load error = %v", err)
	}
	if _, _, _, err := policy.LoadIndexDir("missing", dir, nil, now); !errors.Is(err, ErrUntrustedIndex) {
		t.Fatalf("missing index load error = %v", err)
	}
	// SharedAllowed requires explicit donor per-manifest opt-in even for
	// project index; project manifest digest stays metadata-only.
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.SharedAllowed("project", false); !errors.Is(err, ErrManifestShareOptIn) {
		t.Fatalf("shared opt-in error = %v", err)
	}
	if err := policy.SharedAllowed("project", true); err != nil || !strings.HasPrefix(digest, "man:") {
		t.Fatalf("shared opt-in = %v digest=%s", err, digest)
	}
}
