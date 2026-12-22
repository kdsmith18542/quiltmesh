// Package chain holds the donor-to-donor links of a Skippy stage chain
// (docs/design/skippy-chain.md).
package chain

import (
	"crypto/ed25519"
	"errors"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

const linkKeyContext = "quiltmesh-chain-link-v1\x00"

// ErrLinkKey reports a link key that its donor did not sign.
var ErrLinkKey = errors.New("chain: link key signature does not verify")

// LinkKey is the one-time X25519 key a donor uses for one end of one link.
type LinkKey struct {
	Manifest  string `json:"manifest"`
	Chain     string `json:"chain"`
	Link      string `json:"link"`
	Stage     uint32 `json:"stage"`
	Send      bool   `json:"send"` // true for the sending end
	PublicKey []byte `json:"public_key"`
}

func (k LinkKey) signingBytes() ([]byte, error) {
	raw, err := manifest.CanonicalJSON(k)
	if err != nil {
		return nil, err
	}
	return append([]byte(linkKeyContext), raw...), nil
}

// SignLinkKey signs k with the donor's node key. It returns nil if k cannot
// be encoded, which no verifier accepts.
func SignLinkKey(priv ed25519.PrivateKey, k LinkKey) []byte {
	msg, err := k.signingBytes()
	if err != nil {
		return nil
	}
	return ed25519.Sign(priv, msg)
}

// VerifyLinkKey checks that donorID signed exactly k.
func VerifyLinkKey(donorID string, k LinkKey, sig []byte) error {
	pub, err := identity.ParseNodeID(donorID)
	if err != nil {
		return ErrLinkKey
	}
	msg, err := k.signingBytes()
	if err != nil || !ed25519.Verify(pub, msg, sig) {
		return ErrLinkKey
	}
	return nil
}
