package provenance

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// TestP10SignedManifestAndTrustListTamperRegression is the P10 regression gate
// for hybrid signature verification, canonical payload binding and fail-closed
// tiler trust/expiry handling.
func TestP10SignedManifestAndTrustListTamperRegression(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:         manifest.ModelInfo{ID: "p10", Family: "p10", Arch: "llama", Params: 1, ContextMax: 1024},
		Variant:       manifest.VariantInfo{Format: "gguf", Name: "Q4", Quality: manifest.Quality{Suite: "x", Score: 1, RefScore: 1}},
		Files:         []manifest.File{{Path: "model.gguf", Size: 1, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Sources: []string{"https://huggingface.co/org/repo/resolve/main/model.gguf"}}},
		Tiles:         []manifest.Tile{{Role: "model", File: 0, Offset: 0, Length: 1, ID: "tile:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},
		License:       manifest.LicenseInfo{SPDX: "MIT", Redistribute: true},
		ContentLabels: []string{"general"},
	}
	env, err := SignManifest(signer, m)
	if err != nil {
		t.Fatal(err)
	}
	trusted := []TrustedTiler{{Name: "tiler", Keys: signer.Keys()}}
	if _, _, err := VerifyManifest(env, trusted); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}

	// Tampered payload fails both canonical/signature checks.
	tampered := *env
	payload, _ := base64.StdEncoding.DecodeString(env.Payload)
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	raw["license"].(map[string]any)["spdx"] = "Proprietary"
	badPayload, _ := json.Marshal(raw)
	tampered.Payload = base64.StdEncoding.EncodeToString(badPayload)
	if _, _, err := VerifyManifest(&tampered, trusted); err == nil {
		t.Fatal("tampered manifest payload accepted")
	}
	// A single algorithm or unknown signer fails closed.
	onlyEd := *env
	onlyEd.Signatures = env.Signatures[:1]
	if _, _, err := VerifyManifest(&onlyEd, trusted); !errors.Is(err, ErrInsufficientSigAlgs) {
		t.Fatalf("single-alg error = %v", err)
	}
	other, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherTrusted := []TrustedTiler{{Name: "other", Keys: other.Keys()}}
	if _, _, err := VerifyManifest(env, otherTrusted); !errors.Is(err, ErrUntrustedSigner) {
		t.Fatalf("untrusted signer error = %v", err)
	}

	// Tiler-list tamper/expiry/signature regression.
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	list := &TilerList{Schema: 0, Tilers: trusted, Expires: now.Add(time.Hour)}
	listEnv, err := SignTilerList(signer, list)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyTilerList(listEnv, []SignerKeys{signer.Keys()}, now); err != nil {
		t.Fatalf("valid tiler list rejected: %v", err)
	}
	if _, err := VerifyTilerList(listEnv, []SignerKeys{other.Keys()}, now); err == nil {
		t.Fatal("tiler list with untrusted index key accepted")
	}
	if _, err := VerifyTilerList(listEnv, []SignerKeys{signer.Keys()}, list.Expires); !errors.Is(err, ErrTrustListExpired) {
		t.Fatalf("expired tiler list error = %v", err)
	}
	badList := *listEnv
	badList.Signatures = append([]Signature(nil), listEnv.Signatures...)
	rawSig, _ := base64.StdEncoding.DecodeString(badList.Signatures[0].Sig)
	rawSig[0] ^= 0xff
	badList.Signatures[0].Sig = base64.StdEncoding.EncodeToString(rawSig)
	if _, err := VerifyTilerList(&badList, []SignerKeys{signer.Keys()}, now); err == nil {
		t.Fatal("tampered tiler list signature accepted")
	}
}
