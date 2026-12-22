package chain

import (
	"context"
	"crypto/subtle"
	"fmt"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

// linkTTL outlasts a long conversation on one chain.
const linkTTL = time.Hour

// OpenLink exchanges introduces over the relay and returns the encrypted
// session of one link end. The peer must present exactly peerKey, the key its
// donor signed, so a relay cannot put itself in between.
func OpenLink(ctx context.Context, ep sharednet.EndpointConfig, own *relaywire.KeyPair, peerKey []byte) (*sharednet.Endpoint, *relaywire.Session, error) {
	if own == nil || len(peerKey) != 32 {
		return nil, nil, sharednet.ErrInvalidConfig
	}
	endpoint, err := sharednet.NewEndpoint(ep)
	if err != nil {
		return nil, nil, err
	}
	now, err := sharednet.RelayNow(ctx, ep.HTTP, ep.RelayURL, time.Now)
	if err != nil {
		return nil, nil, err
	}
	intro, err := relaywire.NewIntroduce(ep.SessionID, ep.RelayTicket, own, now().UTC())
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", sharednet.ErrInvalidConfig, err)
	}
	raw, err := relaywire.EncodeIntroduce(intro)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", sharednet.ErrInvalidConfig, err)
	}
	if err := endpoint.Send(ctx, raw); err != nil {
		return nil, nil, err
	}
	raw, err = endpoint.Recv(ctx)
	if err != nil {
		return nil, nil, err
	}
	peer, err := relaywire.DecodeIntroduce(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid peer introduce", sharednet.ErrPeerRejected)
	}
	if peer.SessionID != ep.SessionID || peer.RelayTicket != ep.RelayTicket {
		return nil, nil, fmt.Errorf("%w: peer session mismatch", sharednet.ErrPeerRejected)
	}
	if subtle.ConstantTimeCompare(peer.PublicKey, peerKey) != 1 {
		return nil, nil, fmt.Errorf("%w: peer key mismatch", sharednet.ErrPeerRejected)
	}
	session, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: ep.Role, OwnKey: own, OwnIntroduce: intro, PeerIntroduce: peer,
		Path: relaywire.Path{RelayURL: ep.RelayURL, RelayTicket: ep.RelayTicket}, Now: now,
		TTL: linkTTL,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", sharednet.ErrPeerRejected, err)
	}
	return endpoint, session, nil
}
