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
	// Signed is set once the manifest's signatures were checked. Trust is only
	// text for people.
	Signed bool `json:"-"`
	// Retired models are no longer offered. They stay in the catalogue so that
	// people who have the files can still use and delete them.
	Retired bool `json:"retired,omitempty"`
	// Sampling is what the model's maker advises, nil if unknown.
	Sampling *Sampling         `json:"sampling,omitempty"`
	Manifest manifest.Manifest `json:"manifest"`
}

// Sampling is how the next token is chosen. All fields are used as they are: a
// TopK or MinP of 0 and a TopP of 1 turn that filter off.
type Sampling struct {
	Temperature     float64 `json:"temperature"`
	TopP            float64 `json:"topP"`
	TopK            int     `json:"topK"`
	MinP            float64 `json:"minP"`
	PresencePenalty float64 `json:"presencePenalty,omitempty"`
	// ThinkingStart and ThinkingEnd mark the model's thoughts, for a model
	// whose format llama-server's thinking cap does not recognise.
	ThinkingStart string `json:"thinkingStart,omitempty"`
	ThinkingEnd   string `json:"thinkingEnd,omitempty"`
}

var (
	loadOnce sync.Once
	loaded   []Entry
	loadErr  error
)

func loadBuiltin() ([]Entry, error) {
	entries, err := assetFS.ReadDir("assets")
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(entries))
	for _, name := range entries {
		if name.IsDir() {
			continue
		}
		b, err := assetFS.ReadFile("assets/" + name.Name())
		if err != nil {
			return nil, fmt.Errorf("catalog asset %s: %w", name.Name(), err)
		}
		var e Entry
		if err := json.Unmarshal(b, &e); err != nil {
			return nil, fmt.Errorf("catalog asset %s: %w", name.Name(), err)
		}
		if e.ID == "" {
			return nil, fmt.Errorf("catalog asset %s: missing id", name.Name())
		}
		if err := manifest.Validate(&e.Manifest); err != nil {
			return nil, fmt.Errorf("catalog asset %s: invalid manifest: %w", name.Name(), err)
		}
		out = append(out, e)
	}
	return out, nil
}

func loadConfigured(cfg startupCatalogueConfig) ([]Entry, error) {
	builtin, err := loadBuiltin()
	if err != nil {
		return nil, err
	}
	if cfg.stateDir != "" && len(cfg.keys) > 0 {
		chosen, _ := LoadStartupCatalogue(builtin, BuiltinSerial, cfg.stateDir, cfg.keys, cfg.appVersion)
		return chosen, nil
	}
	return builtin, nil
}

// Load returns the catalogue entries for this process: the built-in list, or
// a higher-serial verified saved signed catalogue when ActivateSavedCatalogue
// was called before the first Load.
func Load() ([]Entry, error) {
	loadOnce.Do(func() {
		loaded, loadErr = loadConfigured(startupCatalogue)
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
