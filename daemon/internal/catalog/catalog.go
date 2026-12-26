// Package catalog loads the built-in preview model catalogue. Signatures and
// transparency-log envelopes are pending S7/S4, so the built-in entries are
// explicitly labelled as preview catalogue entries, not freshly verified
// public manifests.
package catalog

import (
	"embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

//go:embed assets/*.json
var assetFS embed.FS

type Entry struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Family      string   `json:"family"`
	Variant     string   `json:"variant"`
	Description string   `json:"description"`
	VRAMGb      float64  `json:"vramGb"`
	RAMGb       float64  `json:"ramGb"`
	Context     string   `json:"context"`
	License     string   `json:"license"`
	Source      string   `json:"source"`
	Trust       string   `json:"trust"`
	Tags        []string `json:"tags"`
	// Retired models are no longer offered. They stay in the catalogue so that
	// people who have the files can still use and delete them.
	Retired  bool              `json:"retired,omitempty"`
	Manifest manifest.Manifest `json:"manifest"`
}

var (
	loadOnce sync.Once
	loaded   []Entry
	loadErr  error
)

// Load returns the valid built-in catalogue entries.
func Load() ([]Entry, error) {
	loadOnce.Do(func() {
		entries, err := assetFS.ReadDir("assets")
		if err != nil {
			loadErr = err
			return
		}
		for _, name := range entries {
			if name.IsDir() {
				continue
			}
			b, err := assetFS.ReadFile("assets/" + name.Name())
			if err != nil {
				loadErr = fmt.Errorf("catalog asset %s: %w", name.Name(), err)
				return
			}
			var e Entry
			if err := json.Unmarshal(b, &e); err != nil {
				loadErr = fmt.Errorf("catalog asset %s: %w", name.Name(), err)
				return
			}
			if e.ID == "" {
				loadErr = fmt.Errorf("catalog asset %s: missing id", name.Name())
				return
			}
			if err := manifest.Validate(&e.Manifest); err != nil {
				loadErr = fmt.Errorf("catalog asset %s: invalid manifest: %w", name.Name(), err)
				return
			}
			loaded = append(loaded, e)
		}
	})
	return append([]Entry(nil), loaded...), loadErr
}

func Get(id string) (Entry, bool) {
	entries, err := Load()
	if err != nil {
		return Entry{}, false
	}
	for _, e := range entries {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}
