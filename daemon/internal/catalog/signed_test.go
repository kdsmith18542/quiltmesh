package catalog

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func genSigner(t *testing.T) *provenance.Signer {
	t.Helper()
	s, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func signedFixture(t *testing.T) (dir string, index *provenance.Signer, tiler *provenance.Signer, m manifest.Manifest, now time.Time) {
	t.Helper()
	dir = t.TempDir()
	now = time.Now().UTC().Truncate(time.Second)
	index = genSigner(t)
	tiler = genSigner(t)
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	m = entries[0].Manifest
	list := &provenance.TilerList{
		Schema:  0,
		Tilers:  []provenance.TrustedTiler{{Name: "tiler-one", Keys: tiler.Keys()}},
		Hosts:   []string{"https://mirror.example/path", "cdn.example:8443"},
		Expires: now.Add(30 * 24 * time.Hour),
	}
	listEnv, err := provenance.SignTilerList(index, list)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "tiler-list.json"), listEnv)
	manifestEnv, err := provenance.SignManifest(tiler, &m)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "manifests", "model.json"), manifestEnv)
	return dir, index, tiler, m, now
}

func TestLoadTrustRoots(t *testing.T) {
	index := genSigner(t)
	other := genSigner(t)
	rootsPath := filepath.Join(t.TempDir(), "roots.json")
	writeJSONFile(t, rootsPath, trustRootsFile{IndexKeys: []provenance.SignerKeys{index.Keys(), index.Keys(), other.Keys()}})
	keys, err := LoadTrustRoots(rootsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != index.Keys() || keys[1] != other.Keys() {
		t.Fatalf("keys = %+v", keys)
	}

	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"index_keys":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustRoots(bad); err == nil {
		t.Fatal("empty roots accepted")
	}
	if err := os.WriteFile(bad, []byte(`{"index_keys":[{"ed25519":"ed25519:AAAA","mldsa65":"mldsa65:AAAA"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustRoots(bad); err == nil {
		t.Fatal("malformed key accepted")
	}
	if err := os.WriteFile(bad, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustRoots(bad); err == nil {
		t.Fatal("bad JSON accepted")
	}
}

func TestLoadSignedDir(t *testing.T) {
	dir, index, _, wantManifest, now := signedFixture(t)
	roots := []provenance.SignerKeys{index.Keys()}
	entries, hosts, tombstoned, err := LoadSignedDir(dir, roots, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || len(tombstoned) != 0 {
		t.Fatalf("entries = %d tombstoned=%v, want 1/empty", len(entries), tombstoned)
	}
	e := entries[0]
	wantDigest, err := manifest.Digest(&wantManifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(e.ID, "qm-") || e.ID != "qm-"+strings.TrimPrefix(wantDigest, "man:")[:16] {
		t.Fatalf("id = %q, want digest-derived %s", e.ID, wantDigest)
	}
	if e.Name != wantManifest.Model.ID || e.Family != wantManifest.Model.Family || e.Variant != wantManifest.Variant.Name {
		t.Fatalf("display fields = %+v", e)
	}
	if !strings.Contains(e.Trust, "tiler-one") || e.License != wantManifest.License.SPDX {
		t.Fatalf("trust/license = %q / %q", e.Trust, e.License)
	}
	if e.Source != "huggingface.co" || e.VRAMGb < 1 || e.RAMGb < 2 {
		t.Fatalf("source/memory = %q / %.1f / %.1f", e.Source, e.VRAMGb, e.RAMGb)
	}
	if len(hosts) != 2 || hosts[0] != "mirror.example" || hosts[1] != "cdn.example" {
		t.Fatalf("hosts = %v", hosts)
	}
	// The daemon's manifest identity must survive the signed round trip.
	gotDigest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != wantDigest {
		t.Fatalf("entry digest = %s, want %s", gotDigest, wantDigest)
	}
}

func TestLoadSignedDirDedupesDuplicateManifest(t *testing.T) {
	dir, index, tiler, m, now := signedFixture(t)
	env, err := provenance.SignManifest(tiler, &m)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "manifests", "copy.json"), env)
	entries, _, _, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
}

func TestLoadSignedDirRejectsBadInputs(t *testing.T) {
	dir, index, tiler, m, now := signedFixture(t)
	roots := []provenance.SignerKeys{index.Keys()}

	t.Run("empty roots", func(t *testing.T) {
		if _, _, _, err := LoadSignedDir(dir, nil, now); err == nil {
			t.Fatal("loaded without pinned roots")
		}
	})
	t.Run("wrong index root", func(t *testing.T) {
		if _, _, _, err := LoadSignedDir(dir, []provenance.SignerKeys{genSigner(t).Keys()}, now); err == nil {
			t.Fatal("untrusted index accepted")
		}
	})
	t.Run("expired list", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(dir, "tiler-list.json"))
		if err != nil {
			t.Fatal(err)
		}
		var env provenance.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		list := &provenance.TilerList{
			Schema:  0,
			Tilers:  []provenance.TrustedTiler{{Name: "tiler-one", Keys: tiler.Keys()}},
			Expires: now.Add(-time.Second),
		}
		expired, err := provenance.SignTilerList(index, list)
		if err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(dir, "tiler-list.json"), expired)
		defer writeJSONFile(t, filepath.Join(dir, "tiler-list.json"), env)
		if _, _, _, err := LoadSignedDir(dir, roots, now); err == nil {
			t.Fatal("expired list accepted")
		}
	})
	t.Run("tampered manifest", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(dir, "manifests", "model.json"))
		if err != nil {
			t.Fatal(err)
		}
		var env provenance.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		payload, _ := base64.StdEncoding.DecodeString(env.Payload)
		payload = []byte(strings.Replace(string(payload), m.Model.ID, m.Model.ID+"-evil", 1))
		env.Payload = base64.StdEncoding.EncodeToString(payload)
		writeJSONFile(t, filepath.Join(dir, "manifests", "model.json"), env)
		defer writeJSONFile(t, filepath.Join(dir, "manifests", "model.json"), rawEnvelope(t, m, tiler))
		if _, _, _, err := LoadSignedDir(dir, roots, now); err == nil {
			t.Fatal("tampered manifest accepted")
		}
	})
	t.Run("untrusted tiler", func(t *testing.T) {
		env, err := provenance.SignManifest(genSigner(t), &m)
		if err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(dir, "manifests", "model.json"), env)
		defer writeJSONFile(t, filepath.Join(dir, "manifests", "model.json"), rawEnvelope(t, m, tiler))
		if _, _, _, err := LoadSignedDir(dir, roots, now); err == nil {
			t.Fatal("untrusted tiler accepted")
		}
	})
	t.Run("malformed envelope", func(t *testing.T) {
		path := filepath.Join(dir, "manifests", "model.json")
		orig, _ := os.ReadFile(path)
		if err := os.WriteFile(path, []byte("{bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.WriteFile(path, orig, 0o600)
		if _, _, _, err := LoadSignedDir(dir, roots, now); err == nil {
			t.Fatal("malformed envelope accepted")
		}
	})
	t.Run("bad host in list", func(t *testing.T) {
		list := &provenance.TilerList{
			Schema:  0,
			Tilers:  []provenance.TrustedTiler{{Name: "tiler-one", Keys: tiler.Keys()}},
			Hosts:   []string{"bad host"},
			Expires: now.Add(time.Hour),
		}
		env, err := provenance.SignTilerList(index, list)
		if err != nil {
			t.Fatal(err)
		}
		listPath := filepath.Join(dir, "tiler-list.json")
		orig, _ := os.ReadFile(listPath)
		writeJSONFile(t, listPath, env)
		defer os.WriteFile(listPath, orig, 0o600)
		if _, _, _, err := LoadSignedDir(dir, roots, now); err == nil {
			t.Fatal("bad host accepted")
		}
	})
	t.Run("missing manifests directory", func(t *testing.T) {
		empty := t.TempDir()
		raw, _ := os.ReadFile(filepath.Join(dir, "tiler-list.json"))
		if err := os.WriteFile(filepath.Join(empty, "tiler-list.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := LoadSignedDir(empty, roots, now); err == nil {
			t.Fatal("missing manifests directory accepted")
		}
	})
}

func rawEnvelope(t *testing.T, m manifest.Manifest, s *provenance.Signer) *provenance.Envelope {
	t.Helper()
	env, err := provenance.SignManifest(s, &m)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestSignedEntrySupportsMultiFileManifest(t *testing.T) {
	m := manifest.Manifest{
		Files: []manifest.File{
			{Path: "part-1.gguf", Size: 1_000_000_000, Sources: []string{"https://mirror.example/a"}},
			{Path: "part-2.gguf", Size: 2_000_000_000, Sources: []string{"https://mirror.example/b"}},
		},
		Model: manifest.ModelInfo{ID: "example/split"}, Variant: manifest.VariantInfo{Format: "gguf", Name: "Q4_K_M"},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
	}
	e, err := signedEntry(&m, "tiler", "man:"+strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Manifest.Files) != 2 || e.VRAMGb < 1 {
		t.Fatalf("entry = %+v", e)
	}
}

func TestNormalizeHosts(t *testing.T) {
	hosts, err := NormalizeHosts([]string{"https://Mirror.Example/path", "mirror.example:8443", "CDN.example", "cdn.example."})
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 || hosts[0] != "mirror.example" || hosts[1] != "cdn.example" {
		t.Fatalf("hosts = %v", hosts)
	}
	for _, bad := range []string{"", "http://", "bad/path", "a b"} {
		if _, err := NormalizeHosts([]string{bad}); err == nil {
			t.Fatalf("host %q accepted", bad)
		}
	}
}

func writeTombstone(t *testing.T, dir string, signer *provenance.Signer, tomb *provenance.Tombstone) *provenance.Envelope {
	t.Helper()
	env, err := provenance.SignTombstone(signer, tomb)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "tombstones", "tombstone.json"), env)
	return env
}

func TestLoadSignedDirTombstones(t *testing.T) {
	tombFor := func(digest string, now time.Time) *provenance.Tombstone {
		return &provenance.Tombstone{Manifest: digest, Reason: "takedown", By: "test", Time: now}
	}
	digestOf := func(t *testing.T, m manifest.Manifest) string {
		t.Helper()
		d, err := manifest.Digest(&m)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	t.Run("index tombstone delists", func(t *testing.T) {
		dir, index, _, m, now := signedFixture(t)
		digest := digestOf(t, m)
		writeTombstone(t, dir, index, tombFor(digest, now))
		entries, hosts, tombstoned, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("entries = %d, want 0 for tombstoned manifest", len(entries))
		}
		if len(hosts) != 2 {
			t.Fatalf("hosts = %v", hosts)
		}
		if len(tombstoned) != 1 || tombstoned[0] != digest {
			t.Fatalf("tombstoned = %v, want [%s]", tombstoned, digest)
		}
	})

	t.Run("tiler tombstone delists", func(t *testing.T) {
		dir, index, tiler, m, now := signedFixture(t)
		digest := digestOf(t, m)
		writeTombstone(t, dir, tiler, tombFor(digest, now))
		entries, _, tombstoned, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 || len(tombstoned) != 1 || tombstoned[0] != digest {
			t.Fatalf("entries=%d tombstoned=%v", len(entries), tombstoned)
		}
	})

	t.Run("unrelated digest ignored", func(t *testing.T) {
		dir, index, _, _, now := signedFixture(t)
		writeTombstone(t, dir, index, tombFor("man:"+strings.Repeat("cd", 32), now))
		entries, _, tombstoned, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || len(tombstoned) != 0 {
			t.Fatalf("entries=%d tombstoned=%v", len(entries), tombstoned)
		}
	})

	t.Run("untrusted tombstone signer ignored", func(t *testing.T) {
		dir, index, _, m, now := signedFixture(t)
		writeTombstone(t, dir, genSigner(t), tombFor(digestOf(t, m), now))
		entries, _, tombstoned, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || len(tombstoned) != 0 {
			t.Fatalf("entries=%d tombstoned=%v", len(entries), tombstoned)
		}
	})

	t.Run("other tiler cannot delist", func(t *testing.T) {
		dir, index, tiler, m, now := signedFixture(t)
		digest := digestOf(t, m)
		other := genSigner(t)
		// Add the other tiler to the signed trust list but keep the manifest
		// signed only by its own tiler.
		raw, err := os.ReadFile(filepath.Join(dir, "tiler-list.json"))
		if err != nil {
			t.Fatal(err)
		}
		var listEnv provenance.Envelope
		if err := json.Unmarshal(raw, &listEnv); err != nil {
			t.Fatal(err)
		}
		list := &provenance.TilerList{
			Schema: 0,
			Tilers: []provenance.TrustedTiler{
				{Name: "tiler-one", Keys: tiler.Keys()},
				{Name: "tiler-two", Keys: other.Keys()},
			},
			Expires: now.Add(24 * time.Hour),
		}
		updated, err := provenance.SignTilerList(index, list)
		if err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(dir, "tiler-list.json"), updated)
		writeTombstone(t, dir, other, tombFor(digest, now))
		entries, _, tombstoned, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || len(tombstoned) != 0 {
			t.Fatalf("entries=%d tombstoned=%v, want other tiler ignored", len(entries), tombstoned)
		}
	})

	t.Run("tampered tombstone fails load", func(t *testing.T) {
		dir, index, _, m, now := signedFixture(t)
		env := writeTombstone(t, dir, index, tombFor(digestOf(t, m), now))
		payload, err := base64.StdEncoding.DecodeString(env.Payload)
		if err != nil {
			t.Fatal(err)
		}
		payload = []byte(strings.Replace(string(payload), "takedown", "tampered", 1))
		env.Payload = base64.StdEncoding.EncodeToString(payload)
		writeJSONFile(t, filepath.Join(dir, "tombstones", "tombstone.json"), env)
		if _, _, _, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now); err == nil {
			t.Fatal("tampered tombstone accepted")
		}
	})
}

func TestLoadSignedDirAcceptsMultiFileManifest(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	index := genSigner(t)
	tiler := genSigner(t)
	m := manifest.Manifest{
		Schema:  0,
		Tiler:   "qm-tile/0.2.0",
		Model:   manifest.ModelInfo{ID: "example/split", Family: "example", Arch: "llama", Params: 1000, ContextMax: 4096},
		Variant: manifest.VariantInfo{Format: "gguf", Name: "Q4_K_M", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{
			{Path: "split-00001-of-00002.gguf", Size: 16, SHA256: strings.Repeat("ab", 32), Sources: []string{"https://huggingface.co/example/split/resolve/main/split-00001-of-00002.gguf"}},
			{Path: "split-00002-of-00002.gguf", Size: 16, SHA256: strings.Repeat("cd", 32), Sources: []string{"https://huggingface.co/example/split/resolve/main/split-00002-of-00002.gguf"}},
		},
		Tiles: []manifest.Tile{
			{Role: "header", File: 0, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("11", 32)},
			{Role: "layer/0", File: 0, Offset: 8, Length: 8, ID: "tile:" + strings.Repeat("22", 32)},
			{Role: "layer/1", File: 1, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("33", 32)},
			{Role: "layer/2", File: 1, Offset: 8, Length: 8, ID: "tile:" + strings.Repeat("44", 32)},
		},
		License:       manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
		ContentLabels: []string{"general"},
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	list := &provenance.TilerList{
		Schema: 0, Tilers: []provenance.TrustedTiler{{Name: "split-tiler", Keys: tiler.Keys()}},
		Hosts: []string{"mirror.example"}, Expires: now.Add(time.Hour),
	}
	listEnv, err := provenance.SignTilerList(index, list)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "tiler-list.json"), listEnv)
	menv, err := provenance.SignManifest(tiler, &m)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "manifests", "split.json"), menv)
	entries, _, tombstoned, err := LoadSignedDir(dir, []provenance.SignerKeys{index.Keys()}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || len(tombstoned) != 0 || len(entries[0].Manifest.Files) != 2 {
		t.Fatalf("entries=%d tombstoned=%v files=%d", len(entries), tombstoned, len(entries[0].Manifest.Files))
	}
}
