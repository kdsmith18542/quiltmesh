package rolecert

import "testing"

func TestProjectVerifierUsesTheBuiltInKeys(t *testing.T) {
	v, err := ProjectVerifier()
	if err != nil {
		t.Fatal(err)
	}
	if len(v.roots) != 1 || !v.roots[0].Project || v.CertificateEnvelope() != nil {
		t.Fatalf("built-in verifier = %+v", v)
	}
}
