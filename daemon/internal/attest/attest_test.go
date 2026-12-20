package attest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

type reportFunc func(ctx context.Context, report []byte, nonce []byte) (*Report, error)

func (f reportFunc) VerifyReport(ctx context.Context, report []byte, nonce []byte) (*Report, error) {
	return f(ctx, report, nonce)
}

func testDigest(ch string) string { return "sha256:" + strings.Repeat(ch, 32) }

func makeProof(t *testing.T, now time.Time, logSigner *provenance.Signer, digest string) *ImageProof {
	t.Helper()
	leaf := transparency.LeafHash([]byte(digest))
	cp := transparency.Checkpoint{
		V: transparency.SchemaVersion, LogID: "project-log", Origin: "project/quiltmesh/transparency/v0",
		TreeSize: 1, RootHash: hex.EncodeToString(leaf[:]),
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	cpEnv, err := transparency.SignCheckpoint(logSigner, &cp)
	if err != nil {
		t.Fatal(err)
	}
	return &ImageProof{
		Schema: SchemaVersion, LogID: "project-log", ImageDigest: digest,
		LeafIndex: 0, TreeSize: 1, Checkpoint: cpEnv,
	}
}

type imageFixture struct {
	now        time.Time
	updateKeys []*provenance.Signer
	pinned     []provenance.SignerKeys
	logSigner  *provenance.Signer
	logRoots   []transparency.LogRoot
}

func newImageFixture(t *testing.T) imageFixture {
	t.Helper()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var signers []*provenance.Signer
	var pinned []provenance.SignerKeys
	for i := 0; i < 3; i++ {
		s, err := provenance.GenerateSigner(nil)
		if err != nil {
			t.Fatal(err)
		}
		signers = append(signers, s)
		pinned = append(pinned, s.Keys())
	}
	logSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	logRoots := []transparency.LogRoot{{
		Name: "project-log", LogID: "project-log", Origin: "project/quiltmesh/transparency/v0", Keys: logSigner.Keys(),
	}}
	return imageFixture{now: now, updateKeys: signers, pinned: pinned, logSigner: logSigner, logRoots: logRoots}
}

func (f imageFixture) bundle(t *testing.T, rec ImageRecord, signers []*provenance.Signer) ImageBundle {
	t.Helper()
	env, err := SignImageRecord(signers, &rec)
	if err != nil {
		t.Fatal(err)
	}
	return ImageBundle{Record: env, Proof: makeProof(t, f.now, f.logSigner, rec.ImageDigest)}
}

func baseRecord(now time.Time, digest string) ImageRecord {
	return ImageRecord{
		V: SchemaVersion, ImageDigest: digest, Platform: "sev-snp", RollbackEpoch: 1,
		PublishedAt: now.Add(-time.Hour), ExpiresAt: now.Add(24 * time.Hour),
		BuildEvidenceURL: "https://builds.example/quiltmesh-private/2026-12-19",
	}
}

func TestImagePolicyProofThresholdExpiryRevocationAndRollback(t *testing.T) {
	f := newImageFixture(t)
	now := f.now
	digest := testDigest("aa")
	rec := baseRecord(now, digest)
	bundle := f.bundle(t, rec, f.updateKeys[:2])
	policy, err := NewPolicy(f.pinned, f.logRoots, []ImageBundle{bundle})
	if err != nil {
		t.Fatal(err)
	}
	img, err := policy.Authorize(digest, "sev-snp", now)
	if err != nil || img.Record.ImageDigest != digest || img.Record.RollbackEpoch != 1 {
		t.Fatalf("authorize = %+v err=%v", img, err)
	}
	if _, err := VerifyImageRecord(bundle.Record, f.pinned, now); err != nil {
		t.Fatalf("verify record: %v", err)
	}
	// Wrong digest/platform and insufficient/threshold-invalid records fail.
	if _, err := policy.Authorize(testDigest("bb"), "sev-snp", now); !errors.Is(err, ErrImageNotTrusted) {
		t.Fatalf("unknown digest error = %v", err)
	}
	if _, err := policy.Authorize(digest, "tdx", now); !errors.Is(err, ErrImageNotTrusted) {
		t.Fatalf("wrong platform error = %v", err)
	}
	if _, err := VerifyImageRecord(func() *provenance.Envelope {
		env, err := SignImageRecord(f.updateKeys[:1], &rec)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}(), f.pinned, now); !errors.Is(err, ErrThreshold) {
		t.Fatalf("single signature error = %v", err)
	}
	// Emergency requires all pinned keys.
	emergency := rec
	emergency.Emergency = true
	env2, err := SignImageRecord(f.updateKeys[:2], &emergency)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyImageRecord(env2, f.pinned, now); !errors.Is(err, ErrEmergencyThreshold) {
		t.Fatalf("partial emergency error = %v", err)
	}
	env3, err := SignImageRecord(f.updateKeys, &emergency)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyImageRecord(env3, f.pinned, now); err != nil {
		t.Fatalf("full emergency error = %v", err)
	}
	// Unknown signer fails closed.
	unknown, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	unknownEnv := f.bundle(t, rec, []*provenance.Signer{f.updateKeys[0], unknown}).Record
	if _, err := VerifyImageRecord(unknownEnv, f.pinned, now); !errors.Is(err, ErrUnknownSigner) {
		t.Fatalf("unknown signer error = %v", err)
	}
	// Expired/revoked/future records are rejected.
	expired := baseRecord(now, testDigest("cc"))
	expired.PublishedAt = now.Add(-48 * time.Hour)
	expired.ExpiresAt = now.Add(-time.Hour)
	expiredPolicy, err := NewPolicy(f.pinned, f.logRoots, []ImageBundle{f.bundle(t, expired, f.updateKeys[:2])})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := expiredPolicy.Authorize(expired.ImageDigest, "sev-snp", now); !errors.Is(err, ErrImageExpired) {
		t.Fatalf("expired error = %v", err)
	}
	revoked := rec
	revoked.Revoked = true
	revokedPolicy, err := NewPolicy(f.pinned, f.logRoots, []ImageBundle{f.bundle(t, revoked, f.updateKeys[:2])})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revokedPolicy.Authorize(digest, "sev-snp", now); !errors.Is(err, ErrImageRevoked) {
		t.Fatalf("revoked error = %v", err)
	}
	if _, err := VerifyImageRecord(func() *provenance.Envelope {
		env, err := SignImageRecord(f.updateKeys[:2], &revoked)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}(), f.pinned, now); !errors.Is(err, ErrImageRevoked) {
		t.Fatalf("verify revoked error = %v", err)
	}
	future := baseRecord(now, testDigest("dd"))
	future.PublishedAt = now.Add(time.Hour)
	future.ExpiresAt = now.Add(48 * time.Hour)
	if _, err := VerifyImageRecord(func() *provenance.Envelope {
		env, err := SignImageRecord(f.updateKeys[:2], &future)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}(), f.pinned, now); !errors.Is(err, ErrImageFuture) {
		t.Fatalf("future error = %v", err)
	}
	// Tampered/wrong-log proof fails closed.
	badProof := f.bundle(t, rec, f.updateKeys[:2])
	badProof.Proof.Hashes = []string{strings.Repeat("00", 32)}
	badPolicy, err := NewPolicy(f.pinned, f.logRoots, []ImageBundle{badProof})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badPolicy.Authorize(digest, "sev-snp", now); !errors.Is(err, ErrImageProof) {
		t.Fatalf("bad proof error = %v", err)
	}
	otherLog, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	wrongRoot := []transparency.LogRoot{{
		Name: "project-log", LogID: "project-log", Origin: "project/quiltmesh/transparency/v0", Keys: otherLog.Keys(),
	}}
	wrongPolicy, err := NewPolicy(f.pinned, wrongRoot, []ImageBundle{bundle})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrongPolicy.Authorize(digest, "sev-snp", now); !errors.Is(err, ErrImageProof) {
		t.Fatalf("wrong log root error = %v", err)
	}
	// Newer published rollback epoch rejects the older image.
	newer := baseRecord(now, testDigest("ee"))
	newer.RollbackEpoch = 2
	rollbackPolicy, err := NewPolicy(f.pinned, f.logRoots, []ImageBundle{bundle, f.bundle(t, newer, f.updateKeys[:2])})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackPolicy.Authorize(digest, "sev-snp", now); !errors.Is(err, ErrImageRollback) {
		t.Fatalf("rollback error = %v", err)
	}
	if img, err := rollbackPolicy.Authorize(newer.ImageDigest, "sev-snp", now); err != nil || img.Record.RollbackEpoch != 2 {
		t.Fatalf("newer image authorize = %+v err=%v", img, err)
	}
	// Invalid inputs fail closed.
	for _, bad := range []ImageRecord{
		{},
		func() ImageRecord { r := rec; r.ImageDigest = "sha256:xyz"; return r }(),
		func() ImageRecord { r := rec; r.BuildEvidenceURL = "http://insecure.example/x"; return r }(),
		func() ImageRecord { r := rec; r.ExpiresAt = r.PublishedAt; return r }(),
	} {
		if err := ValidateImageRecord(&bad); !errors.Is(err, ErrInvalidImageRecord) {
			t.Fatalf("bad record error = %v", err)
		}
	}
	// Policy JSON decoding is strict.
	raw, err := json.Marshal(map[string]any{
		"schema": SchemaVersion, "update_keys": f.pinned, "log_roots": f.logRoots,
		"bundles": []ImageBundle{bundle},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := DecodePolicyJSON(raw); err != nil || p == nil {
		t.Fatalf("decode policy = %v err=%v", p, err)
	}
	if _, err := DecodePolicyJSON([]byte(`{"schema":0,"extra":true}`)); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("unknown field policy error = %v", err)
	}
	if _, err := DecodePolicyJSON(append(raw, []byte(` {}`)...)); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("trailing policy error = %v", err)
	}
}

func TestAttestationVerifierNonceSessionKeyFreshnessAndPolicy(t *testing.T) {
	f := newImageFixture(t)
	now := f.now
	digest := testDigest("aa")
	rec := baseRecord(now, digest)
	policy, err := NewPolicy(f.pinned, f.logRoots, []ImageBundle{f.bundle(t, rec, f.updateKeys[:2])})
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte("client-nonce-0123456789abcdef")
	sessionKey := make([]byte, SessionKeySize)
	if _, err := rand.Read(sessionKey); err != nil {
		t.Fatal(err)
	}
	baseReport := Report{
		Nonce: append([]byte(nil), nonce...), ImageDigest: digest, Platform: "sev-snp",
		SessionKey: append([]byte(nil), sessionKey...), IssuedAt: now.Add(-time.Second),
	}
	reports := reportFunc(func(_ context.Context, report []byte, _ []byte) (*Report, error) {
		r := baseReport
		r.Nonce = append([]byte(nil), baseReport.Nonce...)
		r.SessionKey = append([]byte(nil), baseReport.SessionKey...)
		return &r, nil
	})
	verifier := &Verifier{Policy: policy, Reports: reports, Now: func() time.Time { return now }}
	att, err := verifier.Verify(context.Background(), []byte("vendor-report"), nonce, sessionKey)
	if err != nil || att.ImageDigest != digest || att.Platform != "sev-snp" ||
		att.RollbackEpoch != 1 || string(att.SessionKey) != string(sessionKey) || !att.VerifiedAt.Equal(now) {
		t.Fatalf("attestation = %+v err=%v", att, err)
	}
	// Nonce/session-key/freshness/report errors all fail closed.
	if _, err := verifier.Verify(context.Background(), []byte("report"), []byte("short"), sessionKey); !errors.Is(err, ErrInvalidNonce) {
		t.Fatalf("short nonce error = %v", err)
	}
	if _, err := verifier.Verify(context.Background(), []byte("report"), make([]byte, 32), sessionKey); !errors.Is(err, ErrInvalidNonce) {
		t.Fatalf("zero nonce error = %v", err)
	}
	if _, err := verifier.Verify(context.Background(), []byte("report"), nonce, []byte("short")); !errors.Is(err, ErrInvalidSessionKey) {
		t.Fatalf("short session key error = %v", err)
	}
	if _, err := verifier.Verify(context.Background(), nil, nonce, sessionKey); !errors.Is(err, ErrInvalidReport) {
		t.Fatalf("empty report error = %v", err)
	}
	badNonceVerifier := &Verifier{Policy: policy, Reports: reportFunc(func(context.Context, []byte, []byte) (*Report, error) {
		r := baseReport
		r.Nonce = []byte("different-nonce-0123456789abcdef")
		return &r, nil
	}), Now: func() time.Time { return now }}
	if _, err := badNonceVerifier.Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrNonceMismatch) {
		t.Fatalf("nonce mismatch error = %v", err)
	}
	badKeyVerifier := &Verifier{Policy: policy, Reports: reportFunc(func(context.Context, []byte, []byte) (*Report, error) {
		r := baseReport
		r.SessionKey = make([]byte, SessionKeySize)
		r.SessionKey[0] = 1
		return &r, nil
	}), Now: func() time.Time { return now }}
	if _, err := badKeyVerifier.Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("session mismatch error = %v", err)
	}
	for name, issued := range map[string]time.Time{
		"stale":   now.Add(-MaxAttestationAge - time.Second),
		"future":  now.Add(MaxClockSkew + time.Second),
		"missing": {},
	} {
		r := baseReport
		r.IssuedAt = issued
		v := &Verifier{Policy: policy, Reports: reportFunc(func(context.Context, []byte, []byte) (*Report, error) { return &r, nil }), Now: func() time.Time { return now }}
		if _, err := v.Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrReportStale) {
			t.Fatalf("%s report error = %v", name, err)
		}
	}
	unavailable := &Verifier{Policy: policy, Reports: nil, Now: func() time.Time { return now }}
	if _, err := unavailable.Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrReportUnavailable) {
		t.Fatalf("unavailable verifier error = %v", err)
	}
	rejecting := &Verifier{Policy: policy, Reports: reportFunc(func(context.Context, []byte, []byte) (*Report, error) {
		return nil, errors.New("vendor quote invalid QM-ATTEST-CANARY")
	}), Now: func() time.Time { return now }}
	if _, err := rejecting.Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrReportInvalid) || strings.Contains(err.Error(), "QM-ATTEST-CANARY") {
		t.Fatalf("rejected report error = %v", err)
	}
	wrongImage := baseReport
	wrongImage.ImageDigest = testDigest("ff")
	wrongVerifier := &Verifier{Policy: policy, Reports: reportFunc(func(context.Context, []byte, []byte) (*Report, error) {
		return &wrongImage, nil
	}), Now: func() time.Time { return now }}
	if _, err := wrongVerifier.Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrImageNotTrusted) {
		t.Fatalf("wrong image error = %v", err)
	}
	// Nil/corrupt policy fails closed with no attestation.
	if _, err := (&Verifier{Reports: reports}).Verify(context.Background(), []byte("report"), nonce, sessionKey); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("nil policy error = %v", err)
	}
}
