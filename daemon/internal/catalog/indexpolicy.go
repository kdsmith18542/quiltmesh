package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

const (
	PolicySchemaVersion = 0
	maxPolicyBytes      = 1 << 20
	maxPolicyIndexes    = 32
	maxKeysPerIndex     = 16
)

var (
	ErrInvalidPolicy      = errors.New("catalog policy: invalid index policy")
	ErrUntrustedIndex     = errors.New("catalog policy: index is not trusted")
	ErrThirdPartyDisabled = errors.New("catalog policy: third-party index not acknowledged/opt-in")
	ErrSharedNotEnabled   = errors.New("catalog policy: shared mode not enabled for index")
	ErrManifestShareOptIn = errors.New("catalog policy: per-manifest donor share opt-in required")
)

var (
	indexIDRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	indexNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/-]{0,63}$`)
)

// IndexEntry is one explicitly configured catalogue trust root.
type IndexEntry struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	Project       bool                    `json:"project,omitempty"`
	Trusted       bool                    `json:"trusted"`
	SharedEnabled bool                    `json:"shared_enabled,omitempty"`
	Acknowledged  bool                    `json:"acknowledged,omitempty"`
	Keys          []provenance.SignerKeys `json:"keys"`
}

// IndexPolicy is a strict local policy for default project and explicitly
// opted-in third-party curated indexes (10 §7 / C6).
type IndexPolicy struct {
	Schema  int          `json:"schema"`
	Indexes []IndexEntry `json:"indexes"`
}

func ValidatePolicy(p *IndexPolicy) error {
	if p == nil || p.Schema != PolicySchemaVersion || len(p.Indexes) == 0 || len(p.Indexes) > maxPolicyIndexes {
		return ErrInvalidPolicy
	}
	ids := map[string]bool{}
	names := map[string]bool{}
	keySet := map[provenance.SignerKeys]bool{}
	trustedCount := 0
	for _, e := range p.Indexes {
		if !indexIDRE.MatchString(e.ID) || !indexNameRE.MatchString(e.Name) || ids[e.ID] || names[strings.ToLower(e.Name)] {
			return ErrInvalidPolicy
		}
		if len(e.Keys) == 0 || len(e.Keys) > maxKeysPerIndex {
			return ErrInvalidPolicy
		}
		for _, k := range e.Keys {
			if err := provenance.ValidateSignerKeys(k); err != nil || keySet[k] {
				return ErrInvalidPolicy
			}
			keySet[k] = true
		}
		if !e.Project && !e.Acknowledged {
			return ErrThirdPartyDisabled
		}
		if e.Trusted {
			trustedCount++
		}
		ids[e.ID] = true
		names[strings.ToLower(e.Name)] = true
	}
	if trustedCount == 0 {
		return ErrInvalidPolicy
	}
	return nil
}

// ParsePolicy strict-decodes and validates an index policy JSON document.
func ParsePolicy(raw []byte) (*IndexPolicy, error) {
	if len(raw) == 0 || len(raw) > maxPolicyBytes {
		return nil, ErrInvalidPolicy
	}
	var p IndexPolicy
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, ErrInvalidPolicy
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidPolicy
	}
	if err := ValidatePolicy(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// LoadPolicyFile reads and validates an index policy file.
func LoadPolicyFile(path string) (*IndexPolicy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePolicy(raw)
}

func (p *IndexPolicy) entry(id string) (*IndexEntry, error) {
	if p == nil {
		return nil, ErrInvalidPolicy
	}
	for i := range p.Indexes {
		if p.Indexes[i].ID == id {
			if !p.Indexes[i].Trusted {
				return nil, ErrUntrustedIndex
			}
			if !p.Indexes[i].Project && !p.Indexes[i].Acknowledged {
				return nil, ErrThirdPartyDisabled
			}
			return &p.Indexes[i], nil
		}
	}
	return nil, ErrUntrustedIndex
}

// TrustedKeys returns the pinned keys for one trusted index.
func (p *IndexPolicy) TrustedKeys(id string) ([]provenance.SignerKeys, error) {
	e, err := p.entry(id)
	if err != nil {
		return nil, err
	}
	return append([]provenance.SignerKeys(nil), e.Keys...), nil
}

// SharedKeys returns pinned keys for trusted indexes explicitly enabled for
// Shared mode. A user removing/trusting off an index stops future Shared use.
func (p *IndexPolicy) SharedKeys() ([]provenance.SignerKeys, error) {
	if p == nil {
		return nil, ErrInvalidPolicy
	}
	var out []provenance.SignerKeys
	for i := range p.Indexes {
		e := &p.Indexes[i]
		if !e.Trusted || !e.SharedEnabled {
			continue
		}
		if !e.Project && !e.Acknowledged {
			continue
		}
		out = append(out, e.Keys...)
	}
	if len(out) == 0 {
		return nil, ErrSharedNotEnabled
	}
	return out, nil
}

// SharedAllowed reports whether index id is trusted/acknowledged and opted in
// for Shared mode, and enforces a separate per-manifest donor opt-in flag.
func (p *IndexPolicy) SharedAllowed(id string, manifestOptIn bool) error {
	e, err := p.entry(id)
	if err != nil {
		return err
	}
	if !e.SharedEnabled {
		return ErrSharedNotEnabled
	}
	if !manifestOptIn {
		return ErrManifestShareOptIn
	}
	return nil
}

// Warning returns the plain-language third-party warning label for UI copy.
func (p *IndexPolicy) Warning(id string) (string, error) {
	e, err := p.entry(id)
	if err != nil {
		return "", err
	}
	if e.Project {
		return "Project index", nil
	}
	return fmt.Sprintf("Third-party index %s — not reviewed by Quiltmesh", e.Name), nil
}

// Without returns a policy copy with index id removed so future follows stop;
// existing downloaded local files are not touched by this policy object.
func (p *IndexPolicy) Without(id string) (*IndexPolicy, error) {
	if p == nil {
		return nil, ErrInvalidPolicy
	}
	out := &IndexPolicy{Schema: p.Schema, Indexes: make([]IndexEntry, 0, len(p.Indexes))}
	found := false
	for _, e := range p.Indexes {
		if e.ID == id {
			found = true
			continue
		}
		out.Indexes = append(out.Indexes, IndexEntry{
			ID: e.ID, Name: e.Name, Project: e.Project, Trusted: e.Trusted,
			SharedEnabled: e.SharedEnabled, Acknowledged: e.Acknowledged,
			Keys: append([]provenance.SignerKeys(nil), e.Keys...),
		})
	}
	if !found {
		return nil, ErrUntrustedIndex
	}
	if err := ValidatePolicy(out); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadIndexDir verifies one followed index's signed catalogue directory using
// only that index's pinned keys. When logRoots are supplied, proof bundles are
// required via LoadSignedDirWithProofs.
func (p *IndexPolicy) LoadIndexDir(id, dir string, logRoots []transparency.LogRoot, now time.Time) ([]Entry, []string, []string, error) {
	keys, err := p.TrustedKeys(id)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(logRoots) > 0 {
		return LoadSignedDirWithProofs(dir, keys, logRoots, now)
	}
	return LoadSignedDir(dir, keys, now)
}
