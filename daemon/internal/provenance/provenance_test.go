package provenance

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func testManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	return &manifest.Manifest{
		Schema: 0,
		Tiler:  "qm-tile/0.2.0",
		Model: manifest.ModelInfo{
			ID:         "example/model",
			Family:     "example",
			Arch:       "llama",
			Params:     7000000000,
			ContextMax: 32768,
		},
		Variant: manifest.VariantInfo{
			Format:  "gguf",
			Name:    "Q4_K_M",
			Quality: manifest.Quality{Suite: "qm-eval-0", Score: 0, RefScore: 0},
		},
		Files: []manifest.File{{
			Path:    "example-model.Q4_K_M.gguf",
			Size:    16,
			SHA256:  strings.Repeat("ab", 32),
			Sources: []string{"https://huggingface.co/example/model/resolve/main/example-model.Q4_K_M.gguf"},
		}},
		Tiles: []manifest.Tile{
			{Role: "header", File: 0, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("11", 32)},
			{Role: "layer/0", File: 0, Offset: 8, Length: 8, ID: "tile:" + strings.Repeat("22", 32)},
		},
		License:       manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
		ContentLabels: []string{"general"},
	}
}

func trustedFor(s *Signer, name string) []TrustedTiler {
	return []TrustedTiler{{Name: name, Keys: s.Keys()}}
}

func envelopeJSONRoundtrip(t *testing.T, env *Envelope) *Envelope {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var out Envelope
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	return &out
}

func TestPAEVector(t *testing.T) {
	got := string(PAE("http://example.com/HelloWorld", []byte("hello world")))
	want := "DSSEv1 29 http://example.com/HelloWorld 11 hello world"
	if got != want {
		t.Fatalf("PAE = %q, want %q", got, want)
	}
}

func TestSignAndVerifyManifest(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest(t)
	env, err := SignManifest(signer, m)
	if err != nil {
		t.Fatal(err)
	}
	if env.PayloadType != ManifestPayloadType {
		t.Fatalf("payloadType = %q", env.PayloadType)
	}
	if len(env.Signatures) != 2 {
		t.Fatalf("signatures = %d, want 2", len(env.Signatures))
	}
	trusted := []TrustedTiler{
		{Name: "other", Keys: mustSigner(t).Keys()},
		{Name: "tiler-a", Keys: signer.Keys()},
	}
	got, tiler, err := VerifyManifest(envelopeJSONRoundtrip(t, env), trusted)
	if err != nil {
		t.Fatalf("VerifyManifest: %v", err)
	}
	if tiler == nil || tiler.Name != "tiler-a" {
		t.Fatalf("tiler = %+v", tiler)
	}
	wantDigest, err := manifest.Digest(m)
	if err != nil {
		t.Fatal(err)
	}
	if envDigest := mustVerifyEnvelope(t, env).Digest(); envDigest != wantDigest {
		t.Fatalf("envelope digest = %s, want %s", envDigest, wantDigest)
	}
	gotDigest, err := manifest.Digest(got)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != wantDigest {
		t.Fatalf("payload digest = %s, want %s", gotDigest, wantDigest)
	}
}

func TestVerifyManifestDigestIsExactPayloadHash(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	env, err := SignManifest(signer, testManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	want := "man:" + hex.EncodeToString(sum[:])
	if got := mustVerifyEnvelope(t, env).Digest(); got != want {
		t.Fatalf("digest = %s, want %s", got, want)
	}
}

func TestVerifyManifestRejectsTampering(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest(t)
	env, err := SignManifest(signer, m)
	if err != nil {
		t.Fatal(err)
	}
	trusted := trustedFor(signer, "tiler-a")

	t.Run("payload", func(t *testing.T) {
		payload, _ := base64.StdEncoding.DecodeString(env.Payload)
		payload = []byte(strings.Replace(string(payload), "example/model", "example/other", 1))
		bad := *env
		bad.Payload = base64.StdEncoding.EncodeToString(payload)
		if _, _, err := VerifyManifest(&bad, trusted); err == nil {
			t.Fatal("tampered payload accepted")
		}
	})
	t.Run("signature", func(t *testing.T) {
		bad := *env
		bad.Signatures = append([]Signature(nil), env.Signatures...)
		raw, _ := base64.StdEncoding.DecodeString(bad.Signatures[0].Sig)
		raw[0] ^= 0xff
		bad.Signatures[0].Sig = base64.StdEncoding.EncodeToString(raw)
		if _, _, err := VerifyManifest(&bad, trusted); err == nil {
			t.Fatal("tampered signature accepted")
		}
	})
	t.Run("payloadType", func(t *testing.T) {
		bad := *env
		bad.PayloadType = "application/json"
		if _, _, err := VerifyManifest(&bad, trusted); err == nil {
			t.Fatal("wrong payloadType accepted")
		}
	})
	t.Run("nil envelope", func(t *testing.T) {
		if _, _, err := VerifyManifest(nil, trusted); err == nil {
			t.Fatal("nil envelope accepted")
		}
	})
	t.Run("bad signature base64", func(t *testing.T) {
		bad := *env
		bad.Signatures = append([]Signature(nil), env.Signatures...)
		bad.Signatures[0].Sig = "not base64!"
		if _, _, err := VerifyManifest(&bad, trusted); err == nil {
			t.Fatal("bad signature encoding accepted")
		}
	})
}

func TestVerifyManifestSignaturePolicy(t *testing.T) {
	a, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest(t)
	envA, err := SignManifest(a, m)
	if err != nil {
		t.Fatal(err)
	}
	envB, err := SignManifest(b, m)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("missing mldsa65", func(t *testing.T) {
		env := *envA
		env.Signatures = env.Signatures[:1]
		if _, _, err := VerifyManifest(&env, trustedFor(a, "a")); !errors.Is(err, ErrInsufficientSigAlgs) {
			t.Fatalf("err = %v, want ErrInsufficientSigAlgs", err)
		}
	})
	t.Run("missing ed25519", func(t *testing.T) {
		env := *envA
		env.Signatures = env.Signatures[1:]
		if _, _, err := VerifyManifest(&env, trustedFor(a, "a")); !errors.Is(err, ErrInsufficientSigAlgs) {
			t.Fatalf("err = %v, want ErrInsufficientSigAlgs", err)
		}
	})
	t.Run("mismatched pair", func(t *testing.T) {
		env := *envA
		env.Signatures = []Signature{envA.Signatures[0], envB.Signatures[1]}
		if _, _, err := VerifyManifest(&env, trustedFor(a, "a")); !errors.Is(err, ErrUntrustedSigner) {
			t.Fatalf("err = %v, want ErrUntrustedSigner", err)
		}
	})
	t.Run("duplicate key id", func(t *testing.T) {
		env := *envA
		env.Signatures = append(append([]Signature(nil), envA.Signatures...), envA.Signatures[0])
		if _, _, err := VerifyManifest(&env, trustedFor(a, "a")); !errors.Is(err, ErrDuplicateSignature) {
			t.Fatalf("err = %v, want ErrDuplicateSignature", err)
		}
	})
	t.Run("unknown algorithm", func(t *testing.T) {
		env := *envA
		env.Signatures = append([]Signature(nil), envA.Signatures...)
		env.Signatures[0].KeyID = "rsa:" + env.Signatures[0].KeyID
		if _, _, err := VerifyManifest(&env, trustedFor(a, "a")); err == nil {
			t.Fatal("unknown algorithm accepted")
		}
	})
	t.Run("untrusted signer", func(t *testing.T) {
		if _, _, err := VerifyManifest(envA, trustedFor(b, "b")); !errors.Is(err, ErrUntrustedSigner) {
			t.Fatalf("err = %v, want ErrUntrustedSigner", err)
		}
	})
	t.Run("empty trust list", func(t *testing.T) {
		if _, _, err := VerifyManifest(envA, nil); !errors.Is(err, ErrUntrustedSigner) {
			t.Fatalf("err = %v, want ErrUntrustedSigner", err)
		}
	})
	t.Run("co-signed trusted cosigner", func(t *testing.T) {
		merged := *envA
		merged.Signatures = append(append([]Signature(nil), envA.Signatures...), envB.Signatures...)
		got, tiler, err := VerifyManifest(&merged, trustedFor(b, "b"))
		if err != nil {
			t.Fatalf("co-signed VerifyManifest: %v", err)
		}
		if tiler.Name != "b" || got == nil {
			t.Fatalf("tiler = %+v", tiler)
		}
	})
	t.Run("co-signed untrusted", func(t *testing.T) {
		merged := *envA
		merged.Signatures = append(append([]Signature(nil), envA.Signatures...), envB.Signatures...)
		c, _ := GenerateSigner(nil)
		if _, _, err := VerifyManifest(&merged, trustedFor(c, "c")); !errors.Is(err, ErrUntrustedSigner) {
			t.Fatalf("err = %v, want ErrUntrustedSigner", err)
		}
	})
}

func TestVerifyManifestRequiresCanonicalPayload(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest(t)
	canonical, err := manifest.CanonicalJSON(m)
	if err != nil {
		t.Fatal(err)
	}
	nonCanonical := []byte(strings.Replace(string(canonical), `"schema":0`, `"schema": 0`, 1))
	if string(nonCanonical) == string(canonical) {
		t.Fatal("test setup: canonical payload not changed")
	}
	// Must still parse to the same valid manifest; only canonicality differs.
	var parsed manifest.Manifest
	if err := json.Unmarshal(nonCanonical, &parsed); err != nil {
		t.Fatal(err)
	}
	if err := manifest.Validate(&parsed); err != nil {
		t.Fatal(err)
	}
	env, err := signer.Sign(ManifestPayloadType, nonCanonical)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyManifest(env, trustedFor(signer, "a")); !errors.Is(err, ErrCanonicalMismatch) {
		t.Fatalf("err = %v, want ErrCanonicalMismatch", err)
	}
}

func TestSignManifestRejectsInvalidManifest(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := testManifest(t)
	m.Files[0].Path = "../escape.gguf"
	if _, err := SignManifest(signer, m); err == nil {
		t.Fatal("signed invalid manifest")
	}
	if _, err := SignManifest(signer, nil); err == nil {
		t.Fatal("signed nil manifest")
	}
}

func TestSignerKeysRoundtrip(t *testing.T) {
	s, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := s.Keys()
	if err := ValidateTrustedTiler(TrustedTiler{Name: "a", Keys: keys}); err != nil {
		t.Fatalf("valid keys rejected: %v", err)
	}
	if _, err := parseEdKey(keys.Ed25519); err != nil {
		t.Fatalf("ed key: %v", err)
	}
	if _, err := parseMLKey(keys.MLDSA65); err != nil {
		t.Fatalf("ml key: %v", err)
	}
	if err := ValidateTrustedTiler(TrustedTiler{Name: "", Keys: keys}); err == nil {
		t.Fatal("empty name accepted")
	}
	if err := ValidateTrustedTiler(TrustedTiler{Name: "a", Keys: SignerKeys{Ed25519: keys.Ed25519, MLDSA65: "wrong:" + "x"}}); err == nil {
		t.Fatal("bad mldsa key accepted")
	}
	if err := ValidateTrustedTiler(TrustedTiler{Name: "a", Keys: SignerKeys{Ed25519: "ed25519:AAAA", MLDSA65: keys.MLDSA65}}); err == nil {
		t.Fatal("bad ed25519 key accepted")
	}
}

func testTilerList(t *testing.T, tilers ...*Signer) *TilerList {
	t.Helper()
	list := &TilerList{Schema: 0, Hosts: []string{"https://index.example"}, Expires: time.Now().Add(30 * 24 * time.Hour)}
	for i, s := range tilers {
		list.Tilers = append(list.Tilers, TrustedTiler{Name: "tiler-" + string(rune('a'+i)), Keys: s.Keys()})
	}
	return list
}

func TestSignAndVerifyTilerList(t *testing.T) {
	index, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := GenerateSigner(nil)
	b, _ := GenerateSigner(nil)
	now := time.Now().UTC().Truncate(time.Second)
	list := testTilerList(t, a, b)
	list.Expires = now.Add(30 * 24 * time.Hour)
	env, err := SignTilerList(index, list)
	if err != nil {
		t.Fatal(err)
	}
	otherIndex, _ := GenerateSigner(nil)
	got, err := VerifyTilerList(envelopeJSONRoundtrip(t, env), []SignerKeys{otherIndex.Keys(), index.Keys()}, now)
	if err != nil {
		t.Fatalf("VerifyTilerList: %v", err)
	}
	if len(got.Tilers) != 2 || got.Tilers[0].Name != "tiler-a" || got.Tilers[1].Keys != b.Keys() {
		t.Fatalf("list = %+v", got)
	}
}

func TestVerifyTilerListFailures(t *testing.T) {
	index, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := GenerateSigner(nil)
	a, _ := GenerateSigner(nil)
	now := time.Now().UTC().Truncate(time.Second)
	valid := func() *TilerList {
		l := testTilerList(t, a)
		l.Expires = now.Add(time.Hour)
		return l
	}
	env, err := SignTilerList(index, valid())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("expired", func(t *testing.T) {
		list := valid()
		list.Expires = now.Add(-time.Second)
		expired, err := SignTilerList(index, list)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyTilerList(expired, []SignerKeys{index.Keys()}, now); !errors.Is(err, ErrTrustListExpired) {
			t.Fatalf("err = %v, want ErrTrustListExpired", err)
		}
	})
	t.Run("untrusted index", func(t *testing.T) {
		if _, err := VerifyTilerList(env, []SignerKeys{other.Keys()}, now); err == nil {
			t.Fatal("untrusted index accepted")
		}
	})
	t.Run("empty trusted indexes", func(t *testing.T) {
		if _, err := VerifyTilerList(env, nil, now); err == nil {
			t.Fatal("empty index list accepted")
		}
	})
	t.Run("tampered payload", func(t *testing.T) {
		bad := *env
		payload, _ := base64.StdEncoding.DecodeString(env.Payload)
		payload = []byte(strings.Replace(string(payload), "tiler-a", "tiler-z", 1))
		bad.Payload = base64.StdEncoding.EncodeToString(payload)
		if _, err := VerifyTilerList(&bad, []SignerKeys{index.Keys()}, now); err == nil {
			t.Fatal("tampered tiler list accepted")
		}
	})
	t.Run("wrong payload type", func(t *testing.T) {
		bad := *env
		bad.PayloadType = ManifestPayloadType
		if _, err := VerifyTilerList(&bad, []SignerKeys{index.Keys()}, now); err == nil {
			t.Fatal("wrong payload type accepted")
		}
	})
	t.Run("non-canonical payload", func(t *testing.T) {
		canonical, err := manifest.CanonicalJSON(valid())
		if err != nil {
			t.Fatal(err)
		}
		nonCanonical := []byte(strings.Replace(string(canonical), `"schema":0`, `"schema": 0`, 1))
		if string(nonCanonical) == string(canonical) {
			t.Fatal("test setup: payload not changed")
		}
		bad, err := index.Sign(TilerListPayloadType, nonCanonical)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyTilerList(bad, []SignerKeys{index.Keys()}, now); !errors.Is(err, ErrCanonicalMismatch) {
			t.Fatalf("err = %v, want ErrCanonicalMismatch", err)
		}
	})
	t.Run("empty tilers", func(t *testing.T) {
		list := valid()
		list.Tilers = nil
		empty, err := SignTilerList(index, list)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyTilerList(empty, []SignerKeys{index.Keys()}, now); err == nil {
			t.Fatal("empty tiler list accepted")
		}
	})
	t.Run("invalid embedded tiler key", func(t *testing.T) {
		list := valid()
		list.Tilers[0].Keys.Ed25519 = "ed25519:notakey"
		if _, err := SignTilerList(index, list); err == nil {
			t.Fatal("signed tiler list with bad tiler key")
		}
		badKey, err := manifest.CanonicalJSON(list)
		if err != nil {
			t.Fatal(err)
		}
		forged, err := index.Sign(TilerListPayloadType, badKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyTilerList(forged, []SignerKeys{index.Keys()}, now); err == nil {
			t.Fatal("verified tiler list with bad tiler key")
		}
	})
	t.Run("unsupported schema", func(t *testing.T) {
		list := valid()
		list.Schema = 1
		if _, err := SignTilerList(index, list); err == nil {
			t.Fatal("signed unsupported schema")
		}
		forgedPayload, err := manifest.CanonicalJSON(list)
		if err != nil {
			t.Fatal(err)
		}
		forged, err := index.Sign(TilerListPayloadType, forgedPayload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyTilerList(forged, []SignerKeys{index.Keys()}, now); err == nil {
			t.Fatal("verified unsupported schema")
		}
	})
}

func mustSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustVerifyEnvelope(t *testing.T, env *Envelope) *VerifiedEnvelope {
	t.Helper()
	v, err := VerifyEnvelope(env, env.PayloadType)
	if err != nil {
		t.Fatalf("VerifyEnvelope: %v", err)
	}
	return v
}

func TestSignAndVerifyTombstone(t *testing.T) {
	signer, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	digest := "man:" + strings.Repeat("ab", 32)
	ts := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	tomb := &Tombstone{Manifest: digest, Reason: "takedown", By: "project-index", Time: ts}
	env, err := SignTombstone(signer, tomb)
	if err != nil {
		t.Fatal(err)
	}
	got, verified, err := VerifyTombstone(envelopeJSONRoundtrip(t, env))
	if err != nil {
		t.Fatalf("VerifyTombstone: %v", err)
	}
	if got.Manifest != digest || got.Reason != "takedown" || !got.Time.Equal(ts) {
		t.Fatalf("tombstone = %+v", got)
	}
	if !verified.HasSigner(signer.Keys()) || !verified.HasAnySigner([]SignerKeys{signer.Keys()}) {
		t.Fatal("tombstone signer not reported verified")
	}
	if verified.HasAnySigner([]SignerKeys{mustSigner(t).Keys()}) {
		t.Fatal("tombstone matched unrelated signer")
	}

	// Tampering the payload is rejected.
	bad := *env
	payload, _ := base64.StdEncoding.DecodeString(env.Payload)
	payload = []byte(strings.Replace(string(payload), "takedown", "other", 1))
	bad.Payload = base64.StdEncoding.EncodeToString(payload)
	if _, _, err := VerifyTombstone(&bad); err == nil {
		t.Fatal("tampered tombstone accepted")
	}

	// Non-canonical payload is rejected even with valid signatures.
	canonical, err := manifest.CanonicalJSON(tomb)
	if err != nil {
		t.Fatal(err)
	}
	nonCanonical := []byte(strings.Replace(string(canonical), `"reason":"takedown"`, `"reason": "takedown"`, 1))
	if string(nonCanonical) == string(canonical) {
		t.Fatal("test setup: canonical payload unchanged")
	}
	signedNonCanonical, err := signer.Sign(TombstonePayloadType, nonCanonical)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyTombstone(signedNonCanonical); !errors.Is(err, ErrCanonicalMismatch) {
		t.Fatalf("err = %v, want ErrCanonicalMismatch", err)
	}
}

func TestValidateTombstone(t *testing.T) {
	now := time.Now().UTC()
	good := &Tombstone{Manifest: "man:" + strings.Repeat("0f", 32), Reason: "copyright", By: "index", Time: now}
	if err := ValidateTombstone(good); err != nil {
		t.Fatalf("valid tombstone rejected: %v", err)
	}
	cases := []*Tombstone{
		nil,
		{Manifest: "bad", Reason: "x", By: "y", Time: now},
		{Manifest: good.Manifest, Reason: "", By: "y", Time: now},
		{Manifest: good.Manifest, Reason: "x", By: "", Time: now},
		{Manifest: good.Manifest, Reason: "x", By: "y"},
	}
	for i, c := range cases {
		if err := ValidateTombstone(c); err == nil {
			t.Fatalf("case %d invalid tombstone accepted", i)
		}
	}
}

func TestSignerKeyFileRoundTrip(t *testing.T) {
	s, err := GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeSigner(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSigner(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Keys() != s.Keys() {
		t.Fatalf("decoded keys differ: got %+v want %+v", got.Keys(), s.Keys())
	}
	m := testManifest(t)
	env, err := SignManifest(got, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyManifest(env, trustedFor(s, "a")); err != nil {
		t.Fatalf("signature from decoded key failed: %v", err)
	}
	if _, err := EncodeSigner(nil); err == nil {
		t.Fatal("encoded nil signer")
	}
	for _, bad := range []string{"not json", `{"schema":1}`, `{"schema":0,"ed25519":"bad","mldsa65":"bad"}`, `{"schema":0,"ed25519":"AAAA","mldsa65":"AAAA"}`} {
		if _, err := DecodeSigner([]byte(bad)); err == nil {
			t.Fatalf("accepted bad key file %q", bad)
		}
	}
}
