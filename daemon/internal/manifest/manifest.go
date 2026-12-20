package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/canonical"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
)

// Manifest is the product v0 manifest shape (SPEC §4). Signature envelopes are
// added by the provenance layer; this struct is the signed payload.
type Manifest struct {
	Schema        int                  `json:"schema"`
	Tiler         string               `json:"tiler"`
	Model         ModelInfo            `json:"model"`
	Variant       VariantInfo          `json:"variant"`
	Files         []File               `json:"files"`
	Tiles         []Tile               `json:"tiles"`
	Experts       *ExpertSpec          `json:"experts"`
	Base          *string              `json:"base,omitempty"`
	Draft         *string              `json:"draft,omitempty"`
	License       LicenseInfo          `json:"license"`
	ContentLabels []string             `json:"content_labels"`
	Trackers      []string             `json:"trackers,omitempty"`
	Tokenizer     *TokenizerSpec       `json:"tokenizer,omitempty"`
	Pipeline      *pipeline.Descriptor `json:"pipeline,omitempty"`
}

// Model classes (signed). Empty means chat for backward compatibility.
const (
	ClassChat      = "chat"
	ClassEmbedding = "embedding"
)

// Pooling policies for embedding models (signed; required when class is
// embedding).
const (
	PoolingMean = "mean"
	PoolingCLS  = "cls"
	PoolingLast = "last"
	PoolingMax  = "max"
)

type ModelInfo struct {
	ID         string `json:"id"`
	Family     string `json:"family"`
	Arch       string `json:"arch"`
	Params     uint64 `json:"params"`
	ContextMax uint32 `json:"context_max"`
	// Class is "chat" (default) or "embedding" (06 #44, SPEC §10.4).
	Class string `json:"class,omitempty"`
	// Pooling is required for class=embedding.
	Pooling   string `json:"pooling,omitempty"`
	OutputDim uint32 `json:"output_dim,omitempty"`
	MaxSeqLen uint32 `json:"max_seq_len,omitempty"`
	Normalize bool   `json:"normalize,omitempty"`
}

type VariantInfo struct {
	Format  string  `json:"format"`
	Name    string  `json:"name"`
	Quality Quality `json:"quality"`
}

type Quality struct {
	Suite    string  `json:"suite"`
	Score    float64 `json:"score"`
	RefScore float64 `json:"ref_score"`
}

type File struct {
	Path    string   `json:"path"`
	Size    uint64   `json:"size"`
	SHA256  string   `json:"sha256"`
	Sources []string `json:"sources"`
}

type Tile struct {
	Role   string `json:"role"`
	File   int    `json:"file"`
	Offset uint64 `json:"offset"`
	Length uint64 `json:"length"`
	ID     string `json:"id"`
}

type ExpertSpec struct {
	GroupSize int `json:"group_size"`
}

// TokenizerFormatHFBPE is the signed tokenizer asset format supported by the
// requester tokenizer: a HuggingFace tokenizer.json byte-level BPE model plus
// a tokenizer_config.json carrying the chat template whose SHA-256 is pinned
// in TemplateHash (09 §2.2/§3/§9).
const TokenizerFormatHFBPE = "hf-tokenizer-json-bpe/0"

const (
	MaxTokenizerFiles      = 8
	MaxTokenizerAssetBytes = 64 << 20
)

// TokenizerSpec pins the small hashed tokenizer/config assets a Shared-mode
// requester downloads to tokenize prompts and detokenize replies locally
// without downloading model weights. Files are covered by the signed manifest
// digest like model files.
type TokenizerSpec struct {
	Format        string `json:"format"`
	TokenizerPath string `json:"tokenizer_path"`
	TemplatePath  string `json:"template_path"`
	TemplateHash  string `json:"template_hash"`
	Files         []File `json:"files"`
}

// TilerVersion is the current cutting-rule version. Clients also accept
// older supported versions until their published end-of-life.
const TilerVersion = "qm-tile/0.3.0"

func supportedTilerVersion(v string) bool {
	switch v {
	case TilerVersion, "qm-tile/0.2.0":
		return true
	}
	return false
}

type LicenseInfo struct {
	SPDX         string `json:"spdx"`
	Redistribute bool   `json:"redistribute"`
}

var (
	sha256RE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sha256HashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	tileIDRE     = regexp.MustCompile(`^tile:[0-9a-f]{64}$`)
)

// Validate checks the structural invariants clients MUST enforce before
// fetching or running a manifest (SPEC §5 steps 1 and 7, plus source policy).
func Validate(m *Manifest) error {
	if m == nil {
		return errors.New("nil manifest")
	}
	if m.Schema != 0 {
		return fmt.Errorf("unsupported manifest schema %d", m.Schema)
	}
	if !supportedTilerVersion(m.Tiler) {
		return fmt.Errorf("unsupported tiler version %q", m.Tiler)
	}
	if m.Experts != nil && m.Experts.GroupSize <= 0 {
		return errors.New("experts.group_size must be positive")
	}
	if len(m.Files) == 0 {
		return errors.New("manifest has no files")
	}
	if len(m.Tiles) == 0 {
		return errors.New("manifest has no tiles")
	}
	if m.License.SPDX == "" {
		return errors.New("missing license spdx")
	}
	if err := validateModelClass(&m.Model); err != nil {
		return err
	}
	seenPaths := map[string]bool{}
	for i, f := range m.Files {
		if err := validateAssetFile(f, fmt.Sprintf("file %d", i)); err != nil {
			return err
		}
		if seenPaths[strings.ToLower(f.Path)] {
			return fmt.Errorf("file %d: duplicate path %q", i, f.Path)
		}
		seenPaths[strings.ToLower(f.Path)] = true
	}
	if err := validateTokenizerSpec(m.Tokenizer); err != nil {
		return err
	}
	if m.Pipeline != nil {
		if m.Tokenizer == nil {
			return errors.New("pipeline: tokenizer assets are required")
		}
		if m.Variant.Format != pipeline.VariantFormat {
			return errors.New("pipeline: variant format must be onnx")
		}
		allowed := make(map[string]uint64, len(m.Files))
		for _, f := range m.Files {
			allowed[f.Path] = f.Size
		}
		if err := pipeline.Validate(m.Pipeline, pipeline.ValidateOptions{AllowedFiles: allowed}); err != nil {
			return err
		}
	}
	byFile := make([][]Tile, len(m.Files))
	seenTiles := map[string]bool{}
	for i, t := range m.Tiles {
		if t.File < 0 || t.File >= len(m.Files) {
			return fmt.Errorf("tile %d: bad file index %d", i, t.File)
		}
		if strings.TrimSpace(t.Role) == "" {
			return fmt.Errorf("tile %d: empty role", i)
		}
		if t.Length == 0 {
			return fmt.Errorf("tile %d: zero length", i)
		}
		if !tileIDRE.MatchString(t.ID) {
			return fmt.Errorf("tile %d: bad id %q", i, t.ID)
		}
		if seenTiles[t.ID] {
			return fmt.Errorf("tile %d: duplicate id %q", i, t.ID)
		}
		seenTiles[t.ID] = true
		byFile[t.File] = append(byFile[t.File], t)
	}
	for fi, tiles := range byFile {
		sort.Slice(tiles, func(i, j int) bool { return tiles[i].Offset < tiles[j].Offset })
		var pos uint64
		for _, t := range tiles {
			if t.Offset != pos {
				return fmt.Errorf("file %d: tile gap/overlap at offset %d (want %d)", fi, t.Offset, pos)
			}
			next := pos + t.Length
			if next < pos || next > m.Files[fi].Size {
				return fmt.Errorf("file %d: tiles exceed file size", fi)
			}
			pos = next
		}
		if pos != m.Files[fi].Size {
			return fmt.Errorf("file %d: tiles cover %d of %d bytes", fi, pos, m.Files[fi].Size)
		}
	}
	return nil
}

func validateAssetFile(f File, label string) error {
	if err := validateFileName(f.Path); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if f.Size == 0 {
		return fmt.Errorf("%s: zero size", label)
	}
	if !sha256RE.MatchString(f.SHA256) {
		return fmt.Errorf("%s: bad sha256 %q", label, f.SHA256)
	}
	if len(f.Sources) == 0 {
		return fmt.Errorf("%s: no HTTPS sources", label)
	}
	for _, source := range f.Sources {
		u, err := url.Parse(source)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%s: source %q is not an https URL", label, source)
		}
	}
	return nil
}

func validateTokenizerSpec(t *TokenizerSpec) error {
	if t == nil {
		return nil
	}
	if t.Format != TokenizerFormatHFBPE {
		return fmt.Errorf("tokenizer: unsupported format %q", t.Format)
	}
	if len(t.Files) == 0 || len(t.Files) > MaxTokenizerFiles {
		return errors.New("tokenizer: files must be 1..8")
	}
	if !sha256HashRE.MatchString(t.TemplateHash) {
		return errors.New("tokenizer: invalid template_hash")
	}
	seen := map[string]bool{}
	paths := map[string]bool{}
	var total uint64
	for i, f := range t.Files {
		if err := validateAssetFile(f, fmt.Sprintf("tokenizer file %d", i)); err != nil {
			return err
		}
		lower := strings.ToLower(f.Path)
		if seen[lower] {
			return fmt.Errorf("tokenizer file %d: duplicate path %q", i, f.Path)
		}
		seen[lower] = true
		paths[f.Path] = true
		if f.Size > MaxTokenizerAssetBytes || total > MaxTokenizerAssetBytes-f.Size {
			return errors.New("tokenizer: asset total exceeds size bound")
		}
		total += f.Size
	}
	if t.TokenizerPath == "" || t.TemplatePath == "" || t.TokenizerPath == t.TemplatePath {
		return errors.New("tokenizer: tokenizer_path and template_path are required and distinct")
	}
	if !paths[t.TokenizerPath] || !paths[t.TemplatePath] {
		return errors.New("tokenizer: paths must reference tokenizer files")
	}
	return nil
}

// TemplateHashForChatTemplate computes the pinned sha256 hash used for
// tokenizer_config.json's chat_template field.
func TemplateHashForChatTemplate(template string) string {
	sum := sha256.Sum256([]byte(template))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ValidateFileName enforces the plain-file-name rule from SPEC §5 step 6.
func ValidateFileName(name string) error { return validateFileName(name) }

func validateFileName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid file name %q", name)
	}
	if strings.ContainsAny(name, `/\`) || name != path.Base(name) {
		return fmt.Errorf("file name %q contains a path separator", name)
	}
	if strings.ContainsAny(name, "\x00<>:\"|?*") {
		return fmt.Errorf("file name %q contains forbidden characters", name)
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("file name %q has a trailing dot or space", name)
	}
	base := strings.ToUpper(strings.TrimSuffix(name, path.Ext(name)))
	for _, reserved := range []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"} {
		if base == reserved {
			return fmt.Errorf("file name %q is reserved on Windows", name)
		}
	}
	return nil
}

// CanonicalJSON emits deterministic canonical JSON for hashing/digests:
// sorted object keys, no HTML escaping, no trailing newline. Objects are
// ASCII-keyed in manifests; this is the MVP digest form for manifest IDs.
func CanonicalJSON(v any) ([]byte, error) {
	return canonical.JSON(v)
}

// Digest returns man:<sha256 hex> of the canonical payload bytes.
func Digest(m *Manifest) (string, error) {
	b, err := CanonicalJSON(m)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "man:" + hex.EncodeToString(sum[:]), nil
}

func validateModelClass(m *ModelInfo) error {
	class := strings.TrimSpace(m.Class)
	switch class {
	case "", ClassChat:
		if strings.TrimSpace(m.Pooling) != "" {
			return errors.New("pooling is only valid for class=embedding")
		}
	case ClassEmbedding:
		switch strings.TrimSpace(m.Pooling) {
		case PoolingMean, PoolingCLS, PoolingLast, PoolingMax:
		case "":
			return errors.New("embedding model requires pooling")
		default:
			return fmt.Errorf("unsupported pooling %q", m.Pooling)
		}
		if m.MaxSeqLen == 0 {
			return errors.New("embedding model requires max_seq_len")
		}
		if m.OutputDim == 0 {
			// advisory in the design; still require it so apps can size
			// indexes before download (06 #44).
			return errors.New("embedding model requires output_dim")
		}
	default:
		return fmt.Errorf("unsupported model class %q", m.Class)
	}
	return nil
}
