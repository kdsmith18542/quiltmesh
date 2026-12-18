package provenance

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

type signerKeyFile struct {
	Schema  int    `json:"schema"`
	Ed25519 string `json:"ed25519"`
	MLDSA65 string `json:"mldsa65"`
}

// EncodeSigner serializes a signer's private keys for an operator key file.
// Callers must store the result with 0600 permissions.
func EncodeSigner(s *Signer) ([]byte, error) {
	if s == nil || len(s.Ed25519) != ed25519.PrivateKeySize || s.MLDSA65 == nil {
		return nil, errors.New("signer is missing a private key")
	}
	raw, err := json.MarshalIndent(signerKeyFile{
		Schema:  0,
		Ed25519: base64.RawURLEncoding.EncodeToString(s.Ed25519),
		MLDSA65: base64.RawURLEncoding.EncodeToString(s.MLDSA65.Bytes()),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// DecodeSigner parses an operator key file produced by EncodeSigner.
func DecodeSigner(raw []byte) (*Signer, error) {
	var f signerKeyFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse signer key file: %w", err)
	}
	if f.Schema != 0 {
		return nil, fmt.Errorf("unsupported signer key file schema %d", f.Schema)
	}
	edRaw, err := base64.RawURLEncoding.DecodeString(f.Ed25519)
	if err != nil {
		return nil, fmt.Errorf("decode ed25519 key: %w", err)
	}
	if len(edRaw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("ed25519 private key length %d", len(edRaw))
	}
	seed := edRaw[:ed25519.SeedSize]
	edPriv := ed25519.NewKeyFromSeed(seed)
	mlRaw, err := base64.RawURLEncoding.DecodeString(f.MLDSA65)
	if err != nil {
		return nil, fmt.Errorf("decode mldsa65 key: %w", err)
	}
	mlPriv := new(mldsa65.PrivateKey)
	if err := mlPriv.UnmarshalBinary(mlRaw); err != nil {
		return nil, fmt.Errorf("decode mldsa65 key: %w", err)
	}
	return &Signer{Ed25519: edPriv, MLDSA65: mlPriv}, nil
}
