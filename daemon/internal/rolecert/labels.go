package rolecert

import (
	"errors"
	"strings"
)

// Operator provenance labels (12 §2.1): labels are derived from the verified
// certificate/root, never from remote UI text.
const (
	OperatorNone              = "none"
	OperatorOrdinaryDonor     = "ordinary-donor"
	OperatorProjectBoost      = "project-boost"
	OperatorProjectPremium    = "project-premium"
	OperatorProjectRelay      = "project-relay"
	OperatorThirdPartyBoost   = "third-party-boost"
	OperatorThirdPartyPremium = "third-party-premium"
	OperatorThirdPartyRelay   = "third-party-relay"
)

// Content readability labels. Project/maintainer labels never imply private:
// attested-private is shown only when the separate runtime attestation check
// passed.
const (
	ReadabilityLocalPrivate        = "local-private"
	ReadabilitySharedDonorReadable = "shared-donor-readable"
	ReadabilityOperatorReadable    = "operator-readable"
	ReadabilityRelayOnly           = "relay-only"
	ReadabilityAttestedPrivate     = "attested-private"
)

// Verification labels.
const (
	ManifestSigned   = "signed"
	ManifestPreview  = "preview"
	SpotCheckNone    = "none"
	SpotCheckPending = "pending"
	SpotCheckPassed  = "passed"
	SpotCheckFailed  = "failed"
)

// VerificationLabels is the independent verification dimension.
type VerificationLabels struct {
	Manifest     string `json:"manifest"` // signed | preview
	OperatorRole bool   `json:"operatorRole"`
	SpotCheck    string `json:"spotCheck"` // none | pending | passed | failed
}

// Labels are the three independent daemon-derived dimensions from 12 §2.1.
type Labels struct {
	OperatorProvenance string             `json:"operatorProvenance"`
	ContentReadability string             `json:"contentReadability"`
	Verification       VerificationLabels `json:"verification"`
}

// LabelInput supplies the actual route facts. Operator must be nil unless the
// certificate passed VerifyCertificateWithRevocations (including revocation);
// an invalid/expired/revoked certificate falls back to ordinary-donor.
type LabelInput struct {
	Local               bool
	Operator            *VerifiedCertificate
	ManifestSigned      bool
	AttestationVerified bool
	SpotCheck           string
}

// DeriveLabels computes the three independent labels from the actual route,
// verified operator certificate and separate attestation/spot-check state.
// Unknown values fail closed to ordinary/unlabelled states.
func DeriveLabels(in LabelInput) (Labels, error) {
	spot := strings.ToLower(strings.TrimSpace(in.SpotCheck))
	if spot == "" {
		spot = SpotCheckNone
	}
	switch spot {
	case SpotCheckNone, SpotCheckPending, SpotCheckPassed, SpotCheckFailed:
	default:
		return Labels{}, errors.New("rolecert: invalid spot-check status")
	}
	manifest := ManifestPreview
	if in.ManifestSigned {
		manifest = ManifestSigned
	}
	if in.Local {
		// Local inference is private and has no operator role or peer route.
		return Labels{
			OperatorProvenance: OperatorNone,
			ContentReadability: ReadabilityLocalPrivate,
			Verification: VerificationLabels{
				Manifest:     manifest,
				OperatorRole: false,
				SpotCheck:    SpotCheckNone,
			},
		}, nil
	}
	out := Labels{
		OperatorProvenance: OperatorOrdinaryDonor,
		ContentReadability: ReadabilitySharedDonorReadable,
		Verification: VerificationLabels{
			Manifest:     manifest,
			OperatorRole: false,
			SpotCheck:    spot,
		},
	}
	if in.Operator == nil {
		return out, nil
	}
	cert := in.Operator.Certificate
	root := in.Operator.Root
	switch cert.Role {
	case RoleBoost:
		if root.Project {
			out.OperatorProvenance = OperatorProjectBoost
		} else {
			out.OperatorProvenance = OperatorThirdPartyBoost
		}
	case RolePremium:
		if root.Project {
			out.OperatorProvenance = OperatorProjectPremium
		} else {
			out.OperatorProvenance = OperatorThirdPartyPremium
		}
	case RoleRelay:
		if root.Project {
			out.OperatorProvenance = OperatorProjectRelay
		} else {
			out.OperatorProvenance = OperatorThirdPartyRelay
		}
	default:
		// Unknown role fails closed to ordinary donor/no operator trust.
		return Labels{
			OperatorProvenance: OperatorOrdinaryDonor,
			ContentReadability: ReadabilitySharedDonorReadable,
			Verification: VerificationLabels{
				Manifest:     manifest,
				OperatorRole: false,
				SpotCheck:    spot,
			},
		}, nil
	}
	out.Verification.OperatorRole = true
	switch cert.PrivacyClass {
	case PrivacySharedDonorReadable:
		out.ContentReadability = ReadabilitySharedDonorReadable
	case PrivacyOperatorReadable:
		out.ContentReadability = ReadabilityOperatorReadable
	case PrivacyRelayOnly:
		out.ContentReadability = ReadabilityRelayOnly
	case PrivacyAttestedPrivate:
		// A certificate claim alone never proves attested-private; separate
		// runtime attestation must have passed. Unattested stays operator-readable.
		if in.AttestationVerified {
			out.ContentReadability = ReadabilityAttestedPrivate
		} else {
			out.ContentReadability = ReadabilityOperatorReadable
		}
	default:
		// Unknown privacy claim fails closed to donor-readable.
		out.ContentReadability = ReadabilitySharedDonorReadable
	}
	return out, nil
}
