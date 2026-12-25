package sharednode

import (
	"crypto/ed25519"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

var peerKey = ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))

// donorSide and requesterSide are how each role proves or checks the donor.
func donorSide(role relaywire.Role) ed25519.PrivateKey {
	if role == relaywire.RoleDonor {
		return peerKey
	}
	return nil
}

func requesterSide(role relaywire.Role) string {
	if role == relaywire.RoleRequester {
		return identity.NodeID(peerKey.Public().(ed25519.PublicKey))
	}
	return ""
}
