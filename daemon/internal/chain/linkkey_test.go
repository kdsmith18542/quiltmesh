package chain

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func donor(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return "ed25519:" + base64.RawURLEncoding.EncodeToString(pub), priv
}

func TestLinkKeySignatureBindsEveryField(t *testing.T) {
	id, priv := donor(t)
	otherID, _ := donor(t)
	key := LinkKey{
		Manifest: "model@1", Chain: "chain-000001", Link: "0-1", Stage: 1, Send: true,
		PublicKey: make([]byte, 32),
	}
	key.PublicKey[0] = 1
	sig := SignLinkKey(priv, key)
	if err := VerifyLinkKey(id, key, sig); err != nil {
		t.Fatalf("genuine signature refused: %v", err)
	}
	if VerifyLinkKey(otherID, key, sig) == nil {
		t.Error("accepted for another donor")
	}
	for name, change := range map[string]func(*LinkKey){
		"manifest":  func(k *LinkKey) { k.Manifest = "model@2" },
		"chain":     func(k *LinkKey) { k.Chain = "chain-000002" },
		"link":      func(k *LinkKey) { k.Link = "1-2" },
		"stage":     func(k *LinkKey) { k.Stage = 2 },
		"direction": func(k *LinkKey) { k.Send = false },
		"key":       func(k *LinkKey) { k.PublicKey = make([]byte, 32) },
	} {
		changed := key
		change(&changed)
		if VerifyLinkKey(id, changed, sig) == nil {
			t.Errorf("signature still verifies after changing the %s", name)
		}
	}
}
