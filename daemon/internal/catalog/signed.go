package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

// Signed catalog layout (all files are DSSE envelopes):
//
//	<catalog-dir>/tiler-list.json      signed by a pinned index key
//	<catalog-dir>/manifests/*.json     each signed by a tiler in that list
//
// The pinned index keys come from the trust-roots JSON file:
//
//	{"index_keys": [{"ed25519": "ed25519:...", "mldsa65": "mldsa65:..."}]}
type trustRootsFile struct {
	IndexKeys []provenance.SignerKeys `json:"index_keys"`
}

func LoadTrustRoots(path string) ([]provenance.SignerKeys, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read trust roots: %w", err)
	}
	var f trustRootsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse trust roots: %w", err)
	}
	if len(f.IndexKeys) == 0 {
		return nil, errors.New("trust roots has no index keys")
	}
	seen := map[provenance.SignerKeys]bool{}
	keys := make([]provenance.SignerKeys, 0, len(f.IndexKeys))
	for i, k := range f.IndexKeys {
		if err := provenance.ValidateSignerKeys(k); err != nil {
			return nil, fmt.Errorf("trust root %d: %w", i, err)
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, k)
	}
	return keys, nil
}

type verifiedTombstone struct {
	record *provenance.Tombstone
	keys   *provenance.VerifiedEnvelope
}

// LoadSignedDir verifies and loads a signed catalog directory. It returns the
// runnable entries, normalized mirror host allowlist and any delisted manifest
// digests from tombstones/*.json. Any bad signature, expired list, untrusted
// signer or malformed manifest/tombstone fails the whole load (fail closed).
func LoadSignedDir(dir string, roots []provenance.SignerKeys, now time.Time) ([]Entry, []string, []string, error) {
	return loadSignedDir(dir, roots, now, nil)
}

// LoadSignedDirWithProofs is the transparency-required variant of
// LoadSignedDir: every manifests/<name>.json envelope must have a strict
// inclusion-proof bundle at manifests/<name>.json.proof.json whose signed
// checkpoint chains to one of the pinned logRoots and whose Merkle path proves
// that manifest's digest. Missing/invalid/expired proofs fail the whole load.
func LoadSignedDirWithProofs(dir string, roots []provenance.SignerKeys, logRoots []transparency.LogRoot, now time.Time) ([]Entry, []string, []string, error) {
	if len(logRoots) == 0 {
		return nil, nil, nil, errors.New("signed catalog proofs need at least one pinned transparency log root")
	}
	manifestDir := filepath.Join(dir, "manifests")
	verifyProof := func(name, digest string) error {
		proofPath := filepath.Join(manifestDir, name+".proof.json")
		return transparency.VerifyManifestProofFile(proofPath, digest, logRoots, now)
	}
	return loadSignedDir(dir, roots, now, verifyProof)
}

func loadSignedDir(dir string, roots []provenance.SignerKeys, now time.Time, verifyProof func(manifestName, digest string) error) ([]Entry, []string, []string, error) {
	if len(roots) == 0 {
		return nil, nil, nil, errors.New("signed catalog needs at least one pinned index key")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "tiler-list.json"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read tiler list: %w", err)
	}
	var listEnv provenance.Envelope
	if err := json.Unmarshal(raw, &listEnv); err != nil {
		return nil, nil, nil, fmt.Errorf("parse tiler list envelope: %w", err)
	}
	list, err := provenance.VerifyTilerList(&listEnv, roots, now)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("verify tiler list: %w", err)
	}
	hosts, err := NormalizeHosts(list.Hosts)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("tiler list hosts: %w", err)
	}
	tombstones, err := loadTombstones(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	manifestDir := filepath.Join(dir, "manifests")
	dirents, err := os.ReadDir(manifestDir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read signed manifests: %w", err)
	}
	entries := make([]Entry, 0, len(dirents))
	seen := map[string]bool{}
	tombstonedSet := map[string]bool{}
	for _, de := range dirents {
		name := de.Name()
		if de.IsDir() || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".proof.json") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(manifestDir, name))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("signed manifest %s: %w", name, err)
		}
		var env provenance.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, nil, nil, fmt.Errorf("signed manifest %s: parse envelope: %w", name, err)
		}
		m, tiler, err := provenance.VerifyManifest(&env, list.Tilers)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("signed manifest %s: %w", name, err)
		}
		digest, err := manifest.Digest(m)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("signed manifest %s: %w", name, err)
		}
		if verifyProof != nil {
			if err := verifyProof(name, digest); err != nil {
				return nil, nil, nil, fmt.Errorf("signed manifest %s proof: %w", name, err)
			}
		}
		if tombstoneApplies(tombstones, digest, roots, tiler.Keys) {
			tombstonedSet[digest] = true
			continue
		}
		entry, err := signedEntry(m, tiler.Name, digest)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("signed manifest %s: %w", name, err)
		}
		if seen[entry.ID] {
			continue
		}
		seen[entry.ID] = true
		entries = append(entries, entry)
	}
	tombstoned := make([]string, 0, len(tombstonedSet))
	for digest := range tombstonedSet {
		tombstoned = append(tombstoned, digest)
	}
	sort.Strings(tombstoned)
	return entries, hosts, tombstoned, nil
}

func loadTombstones(dir string) ([]verifiedTombstone, error) {
	tombDir := filepath.Join(dir, "tombstones")
	dirents, err := os.ReadDir(tombDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read tombstones: %w", err)
	}
	var out []verifiedTombstone
	for _, de := range dirents {
		name := de.Name()
		if de.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(tombDir, name))
		if err != nil {
			return nil, fmt.Errorf("tombstone %s: %w", name, err)
		}
		var env provenance.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("tombstone %s: parse envelope: %w", name, err)
		}
		rec, keys, err := provenance.VerifyTombstone(&env)
		if err != nil {
			return nil, fmt.Errorf("tombstone %s: %w", name, err)
		}
		out = append(out, verifiedTombstone{record: rec, keys: keys})
	}
	return out, nil
}

// tombstoneApplies returns true when a valid tombstone for digest is signed
// by a followed index key or by the manifest's tiler. Tombstones from other
// keys are ignored.
func tombstoneApplies(tombstones []verifiedTombstone, digest string, roots []provenance.SignerKeys, manifestTiler provenance.SignerKeys) bool {
	for _, t := range tombstones {
		if t.record.Manifest != digest {
			continue
		}
		if t.keys.HasAnySigner(roots) || t.keys.HasSigner(manifestTiler) {
			return true
		}
	}
	return false
}

func signedEntry(m *manifest.Manifest, tilerName, digest string) (Entry, error) {
	if len(m.Files) == 0 {
		return Entry{}, fmt.Errorf("manifest has no files")
	}
	sum := strings.TrimPrefix(digest, "man:")
	if len(sum) < 16 {
		return Entry{}, fmt.Errorf("bad manifest digest %q", digest)
	}
	var size uint64
	for _, f := range m.Files {
		size += f.Size
	}
	weightsGB := float64(size) / 1e9
	vram := math.Max(1, math.Ceil(weightsGB*1.2*2)/2)
	ram := math.Max(2, math.Ceil(weightsGB*1.5*2)/2)
	source := "Signed manifest"
	if u, err := url.Parse(m.Files[0].Sources[0]); err == nil && u.Host != "" {
		source = u.Host
	}
	tags := []string{"Signed"}
	for _, label := range m.ContentLabels {
		if label != "" && label != "Signed" {
			tags = append(tags, label)
		}
	}
	return Entry{
		ID:          "qm-" + sum[:16],
		Name:        m.Model.ID,
		Family:      m.Model.Family,
		Variant:     m.Variant.Name,
		Description: fmt.Sprintf("Signed %s manifest for %s (%s), tiled by %s.", strings.ToUpper(m.Variant.Format), m.Model.ID, m.Variant.Name, tilerName),
		VRAMGb:      vram,
		RAMGb:       ram,
		Context:     fmt.Sprintf("%d tokens max", m.Model.ContextMax),
		License:     m.License.SPDX,
		Source:      source,
		Trust:       "Signed manifest · " + tilerName,
		Signed:      true,
		Tags:        tags,
		Manifest:    *m,
	}, nil
}

// NormalizeHosts turns signed tiler-list host entries (bare hostnames, host:port
// or https URLs) into a deduplicated lowercase hostname allowlist.
func NormalizeHosts(raw []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		h, err := normalizeHost(r)
		if err != nil {
			return nil, err
		}
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out, nil
}

func normalizeHost(raw string) (string, error) {
	r := strings.TrimSpace(raw)
	if r == "" {
		return "", errors.New("empty host entry")
	}
	var u *url.URL
	var err error
	if strings.Contains(r, "://") {
		u, err = url.Parse(r)
	} else {
		if strings.ContainsAny(r, `/\?#@ `+"\t\r\n") {
			return "", fmt.Errorf("invalid host entry %q", raw)
		}
		u, err = url.Parse("https://" + r)
	}
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("invalid host entry %q", raw)
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), nil
}
