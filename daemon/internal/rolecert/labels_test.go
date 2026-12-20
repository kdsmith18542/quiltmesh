package rolecert

import (
	"strings"
	"testing"
)

func TestDeriveLabelsIndependentDimensionsAndFailClosed(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	roots := []Root{root}
	now := baseTime()

	mk := func(role Role, privacy PrivacyClass) *VerifiedCertificate {
		cert := validCert(t, role, privacy)
		env, err := SignCertificate(signer, &cert)
		if err != nil {
			t.Fatal(err)
		}
		v, err := VerifyCertificate(env, roots, now)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	local, err := DeriveLabels(LabelInput{Local: true, ManifestSigned: true, SpotCheck: SpotCheckPassed})
	if err != nil {
		t.Fatal(err)
	}
	if local.OperatorProvenance != OperatorNone || local.ContentReadability != ReadabilityLocalPrivate ||
		local.Verification.Manifest != ManifestSigned || local.Verification.OperatorRole || local.Verification.SpotCheck != SpotCheckNone {
		t.Fatalf("local labels = %+v", local)
	}

	ordinary, err := DeriveLabels(LabelInput{})
	if err != nil {
		t.Fatal(err)
	}
	if ordinary.OperatorProvenance != OperatorOrdinaryDonor || ordinary.ContentReadability != ReadabilitySharedDonorReadable ||
		ordinary.Verification.OperatorRole || ordinary.Verification.Manifest != ManifestPreview {
		t.Fatalf("ordinary labels = %+v", ordinary)
	}

	boost := mk(RoleBoost, PrivacySharedDonorReadable)
	labels, err := DeriveLabels(LabelInput{Operator: boost, ManifestSigned: true, SpotCheck: SpotCheckPassed})
	if err != nil {
		t.Fatal(err)
	}
	// Maintainer/project role does not imply private or operator-readable;
	// privacy class and manifest/audit verification stay separate dimensions.
	if labels.OperatorProvenance != OperatorProjectBoost || labels.ContentReadability != ReadabilitySharedDonorReadable ||
		!labels.Verification.OperatorRole || labels.Verification.Manifest != ManifestSigned || labels.Verification.SpotCheck != SpotCheckPassed {
		t.Fatalf("project boost labels = %+v", labels)
	}

	attested := mk(RolePremium, PrivacyAttestedPrivate)
	unattested, err := DeriveLabels(LabelInput{Operator: attested})
	if err != nil {
		t.Fatal(err)
	}
	if unattested.OperatorProvenance != OperatorProjectPremium || unattested.ContentReadability != ReadabilityOperatorReadable {
		t.Fatalf("unattested attested-private claim leaked private label: %+v", unattested)
	}
	verified, err := DeriveLabels(LabelInput{Operator: attested, AttestationVerified: true})
	if err != nil || verified.ContentReadability != ReadabilityAttestedPrivate {
		t.Fatalf("attested labels = %+v err=%v", verified, err)
	}

	relay := mk(RoleRelay, PrivacyRelayOnly)
	relayLabels, err := DeriveLabels(LabelInput{Operator: relay})
	if err != nil || relayLabels.OperatorProvenance != OperatorProjectRelay || relayLabels.ContentReadability != ReadabilityRelayOnly || !relayLabels.Verification.OperatorRole {
		t.Fatalf("relay labels = %+v err=%v", relayLabels, err)
	}

	// Third-party roots label independently from project roots.
	thirdRoot, thirdSigner := testRoot(t, "partner", false)
	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	env, err := SignCertificate(thirdSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	third, err := VerifyCertificate(env, []Root{thirdRoot}, now)
	if err != nil {
		t.Fatal(err)
	}
	tl, err := DeriveLabels(LabelInput{Operator: third})
	if err != nil || tl.OperatorProvenance != OperatorThirdPartyBoost || tl.ContentReadability != ReadabilityOperatorReadable {
		t.Fatalf("third-party labels = %+v err=%v", tl, err)
	}

	// Unknown spot-check status fails closed (invalid input).
	if _, err := DeriveLabels(LabelInput{SpotCheck: "QM-CANARY SPOT"}); err == nil {
		t.Fatal("accepted invalid spot-check status")
	} else if strings.Contains(err.Error(), "QM-CANARY") {
		t.Fatalf("label error echoed content: %v", err)
	}

	// Unknown role/privacy values fail closed even if a caller constructs a
	// VerifiedCertificate directly.
	bad := *boost
	bad.Certificate.Role = "admin"
	bl, err := DeriveLabels(LabelInput{Operator: &bad})
	if err != nil || bl.OperatorProvenance != OperatorOrdinaryDonor || bl.Verification.OperatorRole {
		t.Fatalf("unknown role labels = %+v err=%v", bl, err)
	}
	bad = *boost
	bad.Certificate.Role = RoleBoost
	bad.Certificate.PrivacyClass = "local-private"
	bl, err = DeriveLabels(LabelInput{Operator: &bad})
	if err != nil || bl.ContentReadability != ReadabilitySharedDonorReadable {
		t.Fatalf("unknown privacy labels = %+v err=%v", bl, err)
	}
}
