package gguf

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// ManifestOptions carries operator-supplied model metadata for turning a
// validated/tiled GGUF into a SPEC §4 manifest ready for qm-sign.
type ManifestOptions struct {
	ModelID         string
	Family          string
	Arch            string
	Params          uint64
	ContextMax      uint32
	VariantName     string
	QualitySuite    string
	QualityScore    float64
	QualityRefScore float64
	FileName        string
	Sources         []string
	LicenseSPDX     string
	Redistribute    bool
	ContentLabels   []string
	Trackers        []string
	Base            *string
	Draft           *string
	Experts         *manifest.ExpertSpec
	Tokenizer       *manifest.TokenizerSpec
	// Class/Pooling/OutputDim/MaxSeqLen/Normalize populate the signed
	// embedding model fields (06 #44). Class empty means chat.
	Class     string
	Pooling   string
	OutputDim uint32
	MaxSeqLen uint32
	Normalize bool
}

// BuildManifest constructs and validates a v0 GGUF manifest from a parsed
// file and its hashed tiles. It does not sign; feed the output to qm-sign.
func BuildManifest(f *File, fileSHA string, tiles []Tile, opts ManifestOptions) (*manifest.Manifest, error) {
	if f == nil {
		return nil, errors.New("nil gguf file")
	}
	if len(tiles) == 0 {
		return nil, errors.New("no tiles")
	}
	fileName := strings.TrimSpace(opts.FileName)
	if fileName == "" {
		return nil, errors.New("manifest: missing file name")
	}
	arch := strings.TrimSpace(opts.Arch)
	if arch == "" {
		arch = f.Architecture
	}
	if arch == "" {
		return nil, errors.New("manifest: missing model arch (GGUF has no general.architecture)")
	}
	if strings.TrimSpace(opts.ModelID) == "" {
		return nil, errors.New("manifest: missing model id")
	}
	if strings.TrimSpace(opts.VariantName) == "" {
		return nil, errors.New("manifest: missing variant name")
	}
	if len(opts.Sources) == 0 {
		return nil, errors.New("manifest: at least one HTTPS source is required")
	}
	if strings.TrimSpace(opts.LicenseSPDX) == "" {
		return nil, errors.New("manifest: missing license SPDX")
	}
	if strings.TrimSpace(opts.QualitySuite) == "" {
		return nil, errors.New("manifest: missing quality suite")
	}
	if fileSHA == "" {
		return nil, errors.New("manifest: missing file SHA-256")
	}
	groupedExperts := false
	for _, t := range tiles {
		parts := strings.Split(t.Role, "/")
		if len(parts) >= 3 && parts[0] == "experts" {
			if _, err := strconv.Atoi(parts[2]); err == nil {
				groupedExperts = true
			}
		}
	}
	if opts.Experts != nil && !groupedExperts {
		return nil, errors.New("manifest: experts.group_size requires grouped expert tiles")
	}
	if opts.Experts == nil && groupedExperts {
		return nil, errors.New("manifest: grouped expert tiles require experts.group_size")
	}
	labels := append([]string(nil), opts.ContentLabels...)
	if len(labels) == 0 {
		labels = []string{"general"}
	}
	m := &manifest.Manifest{
		Schema: 0,
		Tiler:  TilerVersion,
		Model: manifest.ModelInfo{
			ID:         opts.ModelID,
			Family:     opts.Family,
			Arch:       arch,
			Params:     opts.Params,
			ContextMax: opts.ContextMax,
			Class:      opts.Class,
			Pooling:    opts.Pooling,
			OutputDim:  opts.OutputDim,
			MaxSeqLen:  opts.MaxSeqLen,
			Normalize:  opts.Normalize,
		},
		Variant: manifest.VariantInfo{
			Format: "gguf",
			Name:   opts.VariantName,
			Quality: manifest.Quality{
				Suite:    opts.QualitySuite,
				Score:    opts.QualityScore,
				RefScore: opts.QualityRefScore,
			},
		},
		Files: []manifest.File{{
			Path:    fileName,
			Size:    f.Size,
			SHA256:  fileSHA,
			Sources: append([]string(nil), opts.Sources...),
		}},
		Tiles:         make([]manifest.Tile, 0, len(tiles)),
		Experts:       opts.Experts,
		Base:          opts.Base,
		Draft:         opts.Draft,
		License:       manifest.LicenseInfo{SPDX: opts.LicenseSPDX, Redistribute: opts.Redistribute},
		ContentLabels: labels,
		Trackers:      append([]string(nil), opts.Trackers...),
		Tokenizer:     opts.Tokenizer,
	}
	for i, t := range tiles {
		if !strings.HasPrefix(t.ID, "tile:") {
			return nil, fmt.Errorf("tile %d (%s) is not hashed", i, t.Role)
		}
		m.Tiles = append(m.Tiles, manifest.Tile{
			Role:   t.Role,
			File:   0,
			Offset: t.Offset,
			Length: t.Length,
			ID:     t.ID,
		})
	}
	if err := manifest.Validate(m); err != nil {
		return nil, fmt.Errorf("manifest validation: %w", err)
	}
	return m, nil
}
