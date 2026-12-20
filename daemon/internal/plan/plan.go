// Package plan turns compiler/session plans into deterministic tile priority
// tiers for the transfer scheduler (SPEC §7): header first, then draft-model
// tiles, then tiles the plan needs, then everything else. Within a tier the
// sidecar applies rarest-first with manifest order as the final tie-break.
package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// Priority is a tile scheduling tier; lower values run before higher ones.
type Priority uint8

const (
	PriorityHeader Priority = 0
	PriorityDraft  Priority = 1
	PriorityNeeded Priority = 2
	PriorityRest   Priority = 3
)

// Spec is an optional compiler/session plan applied to one manifest digest.
type Spec struct {
	// Draft marks the download as a draft model, prioritizing all non-header
	// tiles ahead of ordinary model tiles.
	Draft bool `json:"draft,omitempty"`
	// NeededTiles are tile ids the current session/plan needs next.
	NeededTiles []string `json:"needed_tiles,omitempty"`
	// NeededRoles are tile roles (for example "embed", "layer/0",
	// "experts/0/0") the current session/plan needs next.
	NeededRoles []string `json:"needed_roles,omitempty"`
}

// File is an optional operator/compiler plan file keyed by manifest digest.
type File struct {
	Default   *Spec           `json:"default,omitempty"`
	Manifests map[string]Spec `json:"manifests,omitempty"`
}

// LoadFile reads and validates a JSON tile priority plan.
func LoadFile(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("plan: parse %s: %w", path, err)
	}
	if f.Default != nil {
		if err := validateSpec(*f.Default); err != nil {
			return nil, fmt.Errorf("plan: default: %w", err)
		}
	}
	for digest, spec := range f.Manifests {
		if !isManifestDigest(digest) {
			return nil, fmt.Errorf("plan: bad manifest digest %q", digest)
		}
		if err := validateSpec(spec); err != nil {
			return nil, fmt.Errorf("plan: %s: %w", digest, err)
		}
	}
	return &f, nil
}

func validateSpec(spec Spec) error {
	for _, id := range spec.NeededTiles {
		if strings.TrimSpace(id) == "" {
			return errors.New("empty needed tile id")
		}
	}
	for _, role := range spec.NeededRoles {
		if strings.TrimSpace(role) == "" {
			return errors.New("empty needed tile role")
		}
	}
	return nil
}

func isManifestDigest(s string) bool {
	if len(s) != len("man:")+64 || !strings.HasPrefix(s, "man:") {
		return false
	}
	for _, c := range s[len("man:"):] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// SpecFor returns the plan for manDigest, falling back to Default, then an
// empty plan.
func (f *File) SpecFor(manDigest string) Spec {
	if f == nil {
		return Spec{}
	}
	if spec, ok := f.Manifests[manDigest]; ok {
		return spec
	}
	if f.Default != nil {
		return *f.Default
	}
	return Spec{}
}

// Priorities returns one scheduling tier per tile, aligned with tiles.
func Priorities(tiles []manifest.Tile, spec Spec) []Priority {
	neededIDs := make(map[string]bool, len(spec.NeededTiles))
	for _, id := range spec.NeededTiles {
		neededIDs[id] = true
	}
	neededRoles := make(map[string]bool, len(spec.NeededRoles))
	for _, role := range spec.NeededRoles {
		neededRoles[role] = true
	}
	out := make([]Priority, len(tiles))
	for i, tile := range tiles {
		switch {
		case tile.Role == "header":
			out[i] = PriorityHeader
		case spec.Draft:
			out[i] = PriorityDraft
		case neededIDs[tile.ID] || neededRoles[tile.Role]:
			out[i] = PriorityNeeded
		default:
			out[i] = PriorityRest
		}
	}
	return out
}

// Uint8 converts priorities to the wire form sent to the sidecar.
func Uint8(priorities []Priority) []uint8 {
	out := make([]uint8, len(priorities))
	for i, p := range priorities {
		out[i] = uint8(p)
	}
	return out
}
