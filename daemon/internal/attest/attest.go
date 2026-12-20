// Package attest implements the client-side private-network attestation policy
// from SPEC §10.1 and 08 §9. It verifies a vendor-report verifier result
// against a fresh client nonce, expected session key and a hybrid-signed,
// transparency-logged image registry, enforcing image expiry/revocation,
// rollback-epoch monotonicity and fail-closed errors. Hardware/vendor quote
// parsers (AMD SEV-SNP, Intel TDX, confidential GPU) plug in through
// ReportVerifier; this package never falls back to Shared mode on failure.
package attest

import (
	"context"
	"crypto/subtle"
	"errors"
	"regexp"
	"time"
)

const (
	SchemaVersion       = 0
	NormalThreshold     = 2
	EmergencyThreshold  = 3
	MaxClockSkew        = 5 * time.Minute
	MaxImageTTL         = 30 * 24 * time.Hour
	MaxAttestationAge   = 5 * time.Minute
	MaxReportBytes      = 1 << 20
	MinNonceBytes       = 16
	MaxNonceBytes       = 64
	SessionKeySize      = 32
	MaxImageBundles     = 128
	MaxPinnedUpdateKeys = 16
)

var (
	ErrInvalidImageRecord = errors.New("attest: invalid image record")
	ErrImageFuture        = errors.New("attest: image record published in the future")
	ErrImageExpired       = errors.New("attest: image record expired")
	ErrImageRevoked       = errors.New("attest: image record revoked")
	ErrImageRollback      = errors.New("attest: image rollback epoch lower than latest published image")
	ErrThreshold          = errors.New("attest: image threshold signatures not met")
	ErrEmergencyThreshold = errors.New("attest: emergency image record requires all pinned keys")
	ErrUnknownSigner      = errors.New("attest: image record contains an unknown signer")
	ErrImageNotTrusted    = errors.New("attest: image record is not trusted")
	ErrImageProof         = errors.New("attest: invalid image transparency proof")
	ErrInvalidPolicy      = errors.New("attest: invalid image policy")
	ErrInvalidNonce       = errors.New("attest: invalid client nonce")
	ErrInvalidSessionKey  = errors.New("attest: invalid session key")
	ErrReportInvalid      = errors.New("attest: attestation report rejected")
	ErrReportUnavailable  = errors.New("attest: report verifier unavailable")
	ErrNonceMismatch      = errors.New("attest: attestation report nonce mismatch")
	ErrSessionMismatch    = errors.New("attest: attestation report session key mismatch")
	ErrReportStale        = errors.New("attest: attestation report stale or future-dated")
	ErrInvalidReport      = errors.New("attest: invalid report size or fields")
)

var (
	digestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	platformRE = regexp.MustCompile(`^[a-z0-9][a-z0-9+._-]{0,31}$`)
)

func validSafeString(s string, max int) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// Report is the vendor verifier's verified attestation metadata. It carries
// no prompt/answer content and binds the measured image to a fresh nonce and
// the session public key.
type Report struct {
	Nonce       []byte
	ImageDigest string
	Platform    string
	SessionKey  []byte
	IssuedAt    time.Time
}

// ReportVerifier verifies a vendor/hardware attestation report and nonce
// binding. Implementations must fail closed on invalid signatures or stale
// nonce binding; this package adds independent policy checks afterwards.
type ReportVerifier interface {
	VerifyReport(ctx context.Context, report []byte, nonce []byte) (*Report, error)
}

// Attestation is the metadata-only result of a successful private-network
// attestation verification.
type Attestation struct {
	ImageDigest   string    `json:"imageDigest"`
	Platform      string    `json:"platform"`
	RollbackEpoch uint64    `json:"rollbackEpoch"`
	SessionKey    []byte    `json:"sessionKey"`
	VerifiedAt    time.Time `json:"verifiedAt"`
}

// Verifier checks a report against the image policy and expected session key.
type Verifier struct {
	Policy  *Policy
	Reports ReportVerifier
	Now     func() time.Time
}

// Verify runs the report verifier and enforces fresh nonce binding, session
// key binding, attestation freshness and the logged image policy/rollback
// checks. Any failure returns an error and no Attestation; callers must not
// silently downgrade to Shared mode.
func (v *Verifier) Verify(ctx context.Context, report, nonce, expectedSessionKey []byte) (*Attestation, error) {
	if v == nil || v.Policy == nil {
		return nil, ErrInvalidPolicy
	}
	if v.Reports == nil {
		return nil, ErrReportUnavailable
	}
	if len(nonce) < MinNonceBytes || len(nonce) > MaxNonceBytes || allZero(nonce) {
		return nil, ErrInvalidNonce
	}
	if len(expectedSessionKey) != SessionKeySize || allZero(expectedSessionKey) {
		return nil, ErrInvalidSessionKey
	}
	if len(report) == 0 || len(report) > MaxReportBytes {
		return nil, ErrInvalidReport
	}
	now := time.Now().UTC()
	if v.Now != nil {
		now = v.Now().UTC()
	}
	verified, err := v.Reports.VerifyReport(ctx, report, nonce)
	if err != nil || verified == nil {
		return nil, ErrReportInvalid
	}
	if subtle.ConstantTimeCompare(verified.Nonce, nonce) != 1 {
		return nil, ErrNonceMismatch
	}
	if subtle.ConstantTimeCompare(verified.SessionKey, expectedSessionKey) != 1 {
		return nil, ErrSessionMismatch
	}
	if verified.IssuedAt.IsZero() || verified.IssuedAt.After(now.Add(MaxClockSkew)) ||
		now.Sub(verified.IssuedAt) > MaxAttestationAge {
		return nil, ErrReportStale
	}
	if !digestRE.MatchString(verified.ImageDigest) || !platformRE.MatchString(verified.Platform) {
		return nil, ErrInvalidReport
	}
	img, err := v.Policy.Authorize(verified.ImageDigest, verified.Platform, now)
	if err != nil {
		return nil, err
	}
	return &Attestation{
		ImageDigest:   img.Record.ImageDigest,
		Platform:      img.Record.Platform,
		RollbackEpoch: img.Record.RollbackEpoch,
		SessionKey:    append([]byte(nil), expectedSessionKey...),
		VerifiedAt:    now,
	}, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return len(b) > 0
}
