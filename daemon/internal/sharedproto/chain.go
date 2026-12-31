package sharedproto

import (
	"errors"
	"regexp"
)

// Chain messages set up and end a stage chain (docs/design/skippy-chain.md).
const (
	TypeChainLink   Type = "chain_link"   // requester: the donor's two links
	TypeChainReady  Type = "chain_ready"  // donor: links open, stage loaded
	TypeChainClose  Type = "chain_close"  // requester: the reply is complete
	TypeChainClosed Type = "chain_closed" // donor: stage done, with link digests
)

// ChatKeyBytes is the size of a chat's key.
const ChatKeyBytes = 32

// WarmCaps ends the capability class of a chain donor that can keep a chat's
// state between replies and forget it again. It rides in the class because
// older programs reject announcements and messages with fields they do not know.
const WarmCaps = ":warm"

// StandbyCaps, in the capability class of a chain donor and before WarmCaps,
// says it takes a chain dropped before its message as no failure. Requesters
// set chains up ahead of a message only when every donor says so.
const StandbyCaps = ":standby"

// CancelUnused is the reason of a stage_cancel for a chain that was set up
// ahead of a message and never got one.
const CancelUnused = "user_cancel"

// MaxChainStages bounds the donors in one chain.
const (
	MaxChainStages = 8
	maxChainLayers = 1 << 16
)

var linkRE = regexp.MustCompile(`^[0-7]-[0-7]$`)

// ChainKey is a donor's signed one-time key for one end of one link.
type ChainKey struct {
	Link      string
	Send      bool
	PublicKey []byte
	Signature []byte
}

// ChainEnd is one link as the donor holding one end of it needs it: where to
// meet, and the key its neighbour signed.
type ChainEnd struct {
	Link          string
	Session       string
	RelayTicket   string
	PeerID        string
	PeerKey       []byte
	PeerSignature []byte
}

var errChain = errors.New("invalid chain message fields")

func validKeyPair(key, sig []byte) bool { return len(key) == 32 && len(sig) == 64 }

func validateChain(m *Message) error {
	if !reqRE.MatchString(m.Chain) || !leaseRE.MatchString(m.Lease) {
		return errChain
	}
	switch m.Type {
	case TypeChainLink:
		if len(m.Links) != 2 || m.Links[0].Link == m.Links[1].Link {
			return errChain
		}
		for _, l := range m.Links {
			if !linkRE.MatchString(l.Link) || !sessionRE.MatchString(l.Session) || !validSafeText(l.RelayTicket, 1024) ||
				!validSafeText(l.PeerID, 128) || !validKeyPair(l.PeerKey, l.PeerSignature) {
				return errChain
			}
		}
	case TypeChainClosed:
		if !validSHA(m.InputDigest) || !validSHA(m.OutputDigest) {
			return errChain
		}
	}
	return nil
}

// validateChainOffer checks the chain fields of a stage_offer: all absent, or
// a consistent set.
func validateChainOffer(m *Message) error {
	if m.Chain == "" {
		if m.StageIndex != 0 || m.StageCount != 0 || m.LayerStart != 0 || m.LayerEnd != 0 || m.Sampling != (Sampling{}) || m.ChainSplits != nil ||
			m.Keep || m.ChatKey != nil {
			return errChain
		}
		return nil
	}
	if !reqRE.MatchString(m.Chain) || m.StageCount < 2 || m.StageCount > MaxChainStages ||
		m.StageIndex >= m.StageCount || m.LayerStart >= m.LayerEnd || m.LayerEnd > maxChainLayers ||
		!validSampling(m.Sampling) {
		return errChain
	}
	if withKey := m.Keep && m.StageIndex == 0; withKey != (len(m.ChatKey) == ChatKeyBytes) || !withKey && len(m.ChatKey) > 0 {
		return errChain
	}
	return validateSplits(m)
}

// validateSplits checks that the split points rise and place this stage where
// the offer says it is.
func validateSplits(m *Message) error {
	if uint64(len(m.ChainSplits)) != m.StageCount-1 {
		return errChain
	}
	previous := uint64(0)
	for _, split := range m.ChainSplits {
		if split <= previous || split >= maxChainLayers {
			return errChain
		}
		previous = split
	}
	first, last := m.StageIndex == 0, m.StageIndex == m.StageCount-1
	if (first && m.LayerStart != 0) || (!first && m.LayerStart != m.ChainSplits[m.StageIndex-1]) ||
		(!last && m.LayerEnd != m.ChainSplits[m.StageIndex]) {
		return errChain
	}
	return nil
}

func validateLinkKeys(keys []ChainKey) error {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) != 2 || keys[0].Link == keys[1].Link {
		return errChain
	}
	for _, k := range keys {
		if !linkRE.MatchString(k.Link) || !validKeyPair(k.PublicKey, k.Signature) {
			return errChain
		}
	}
	return nil
}

func linkKeyArray(keys []ChainKey) []any {
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = map[string]any{"link": k.Link, "send": k.Send, "public_key": k.PublicKey, "signature": k.Signature}
	}
	return out
}

func linkArray(links []ChainEnd) []any {
	out := make([]any, len(links))
	for i, l := range links {
		out[i] = map[string]any{
			"link": l.Link, "session": l.Session, "relay_ticket": l.RelayTicket,
			"peer_id": l.PeerID, "peer_key": l.PeerKey, "peer_signature": l.PeerSignature,
		}
	}
	return out
}

func chainEntries(v any, keys ...string) ([]map[string]any, error) {
	list, ok := v.([]any)
	if !ok || len(list) != 2 {
		return nil, errChain
	}
	out := make([]map[string]any, len(list))
	for i, item := range list {
		entry, ok := item.(map[string]any)
		if !ok || checkKeysMap(entry, keys...) != nil {
			return nil, errChain
		}
		out[i] = entry
	}
	return out, nil
}

func decodeLinkKeys(v any) ([]ChainKey, error) {
	entries, err := chainEntries(v, "link", "send", "public_key", "signature")
	if err != nil {
		return nil, err
	}
	out := make([]ChainKey, len(entries))
	for i, e := range entries {
		var errs [4]error
		out[i].Link, errs[0] = getText(e, "link", false)
		out[i].Send, errs[1] = getBool(e, "send", false)
		out[i].PublicKey, errs[2] = getBytes(e, "public_key", false)
		out[i].Signature, errs[3] = getBytes(e, "signature", false)
		if errors.Join(errs[:]...) != nil {
			return nil, errChain
		}
	}
	return out, nil
}

func decodeLinks(v any) ([]ChainEnd, error) {
	entries, err := chainEntries(v, "link", "session", "relay_ticket", "peer_id", "peer_key", "peer_signature")
	if err != nil {
		return nil, err
	}
	out := make([]ChainEnd, len(entries))
	for i, e := range entries {
		var errs [6]error
		out[i].Link, errs[0] = getText(e, "link", false)
		out[i].Session, errs[1] = getText(e, "session", false)
		out[i].RelayTicket, errs[2] = getText(e, "relay_ticket", false)
		out[i].PeerID, errs[3] = getText(e, "peer_id", false)
		out[i].PeerKey, errs[4] = getBytes(e, "peer_key", false)
		out[i].PeerSignature, errs[5] = getBytes(e, "peer_signature", false)
		if errors.Join(errs[:]...) != nil {
			return nil, errChain
		}
	}
	return out, nil
}

// decodeChain fills the fields of the four chain_* messages.
func decodeChain(top map[string]any, m *Message) error {
	allowed := []string{"v", "t", "lease", "chain"}
	switch m.Type {
	case TypeChainLink:
		allowed = append(allowed, "links")
	case TypeChainClosed:
		allowed = append(allowed, "in_digest", "out_digest")
	}
	for k := range top {
		known := false
		for _, a := range allowed {
			known = known || k == a
		}
		if !known {
			return errChain
		}
	}
	var err error
	if m.Lease, err = getText(top, "lease", false); err != nil {
		return err
	}
	if m.Chain, err = getText(top, "chain", false); err != nil {
		return err
	}
	switch m.Type {
	case TypeChainLink:
		m.Links, err = decodeLinks(top["links"])
	case TypeChainClosed:
		if m.InputDigest, err = getText(top, "in_digest", false); err != nil {
			return err
		}
		m.OutputDigest, err = getText(top, "out_digest", false)
	}
	return err
}

// decodeChainOffer fills the optional chain fields of a stage_offer.
func decodeChainOffer(top map[string]any, m *Message) error {
	var err error
	if m.Chain, err = getText(top, "chain", true); err != nil {
		return err
	}
	for key, field := range map[string]*uint64{
		"stage_index": &m.StageIndex, "stage_count": &m.StageCount,
		"layer_start": &m.LayerStart, "layer_end": &m.LayerEnd,
	} {
		if *field, err = getUint(top, key, true); err != nil {
			return err
		}
	}
	if v, ok := top["sampling"]; ok {
		if m.Sampling, err = decodeSampling(v, "sampling"); err != nil {
			return err
		}
	}
	if v, ok := top["splits"]; ok {
		if m.ChainSplits, err = getUintArray(v, false); err != nil {
			return err
		}
	}
	if m.Keep, err = getBool(top, "keep", true); err != nil {
		return err
	}
	m.ChatKey, err = getBytes(top, "chat_key", true)
	return err
}
