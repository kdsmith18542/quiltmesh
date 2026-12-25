// qm-tile validates a GGUF file, computes its canonical tiles and BLAKE3/SHA-256
// hashes, and emits a SPEC §4 manifest ready for qm-sign.
//
//	qm-tile -out manifest.json -model-id org/repo -family Family \
//	  -variant-name Q4_K_M -license-spdx Apache-2.0 -redistribute \
//	  -source https://huggingface.co/... file.gguf
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

const version = "0.1.0"

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	v = strings.TrimSpace(v)
	if v != "" {
		*s = append(*s, v)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "qm-tile:", err)
		os.Exit(1)
	}
}

func readTokenizerAsset(path, label string, sources []string) (manifest.File, string, error) {
	if strings.TrimSpace(path) == "" || len(sources) == 0 {
		return manifest.File{}, "", fmt.Errorf("tokenizer: both -%s and a -%s-source are required", label, label)
	}
	info, err := os.Stat(path)
	if err != nil {
		return manifest.File{}, "", fmt.Errorf("tokenizer %s: %w", label, err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > manifest.MaxTokenizerAssetBytes {
		return manifest.File{}, "", fmt.Errorf("tokenizer %s must be a bounded regular file", label)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return manifest.File{}, "", fmt.Errorf("tokenizer %s: %w", label, err)
	}
	sum := sha256.Sum256(raw)
	name := filepath.Base(path)
	if err := manifest.ValidateFileName(name); err != nil {
		return manifest.File{}, "", fmt.Errorf("tokenizer %s: %w", label, err)
	}
	return manifest.File{
		Path:    name,
		Size:    uint64(len(raw)),
		SHA256:  hex.EncodeToString(sum[:]),
		Sources: append([]string(nil), sources...),
	}, string(raw), nil
}

// tokenizerAsset is a local file and the URLs it is published at.
type tokenizerAsset struct {
	path    string
	sources []string
}

func (a tokenizerAsset) given() bool { return strings.TrimSpace(a.path) != "" || len(a.sources) > 0 }

// buildTokenizerSpec pins tokenizer.json and where the chat template is: in
// tokenizer_config.json, or in a .jinja file, which then needs the config only
// for the tokens the template prints.
func buildTokenizerSpec(tokenizer, config, template tokenizerAsset, allowNoTemplate bool) (*manifest.TokenizerSpec, error) {
	tokFile, _, err := readTokenizerAsset(tokenizer.path, "tokenizer-json", tokenizer.sources)
	if err != nil {
		return nil, err
	}
	spec := &manifest.TokenizerSpec{
		Format:        manifest.TokenizerFormatHFBPE,
		TokenizerPath: tokFile.Path,
		Files:         []manifest.File{tokFile},
	}
	var cfg struct {
		ChatTemplate string `json:"chat_template"`
	}
	if config.given() || !template.given() {
		cfgFile, cfgRaw, err := readTokenizerAsset(config.path, "tokenizer-config", config.sources)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
			return nil, errors.New("tokenizer: invalid tokenizer_config.json")
		}
		spec.TemplatePath = cfgFile.Path
		spec.Files = append(spec.Files, cfgFile)
	}
	if template.given() {
		tplFile, tplRaw, err := readTokenizerAsset(template.path, "chat-template", template.sources)
		if err != nil {
			return nil, err
		}
		if !strings.HasSuffix(tplFile.Path, ".jinja") {
			return nil, errors.New("tokenizer: the -chat-template file name must end in .jinja")
		}
		if strings.Contains(tplRaw, "bos_token") || strings.Contains(tplRaw, "eos_token") {
			if !config.given() {
				return nil, errors.New("tokenizer: this chat template prints tokens named in -tokenizer-config")
			}
		}
		cfg.ChatTemplate = tplRaw
		spec.TemplatePath = tplFile.Path
		spec.Files = append(spec.Files, tplFile)
	}
	chatTemplate := strings.TrimSpace(cfg.ChatTemplate)
	if chatTemplate == "" && !allowNoTemplate {
		return nil, errors.New("tokenizer: invalid tokenizer_config.json chat_template")
	}
	spec.TemplateHash = manifest.TemplateHashForChatTemplate(chatTemplate)
	names := map[string]bool{}
	for _, f := range spec.Files {
		if names[f.Path] {
			return nil, errors.New("tokenizer: the files need distinct names")
		}
		names[f.Path] = true
	}
	return spec, nil
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("qm-tile", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "", "write manifest JSON to this path (empty = summary only)")
	modelID := fs.String("model-id", "", "model id, e.g. org/repo-family (required)")
	family := fs.String("family", "", "model family (required)")
	arch := fs.String("arch", "", "model architecture (default: GGUF general.architecture)")
	params := fs.Uint64("params", 0, "parameter count")
	contextMax := fs.Uint("context-max", 0, "maximum context length")
	variantName := fs.String("variant-name", "", "variant/quant name, e.g. Q4_K_M (required)")
	qualitySuite := fs.String("quality-suite", "qm-eval-0", "quality eval suite")
	qualityScore := fs.Float64("quality-score", 0, "quality score")
	qualityRef := fs.Float64("quality-ref-score", 0, "reference quality score")
	fileName := fs.String("file-name", "", "manifest file path/name (default: basename of GGUF)")
	licenseSPDX := fs.String("license-spdx", "", "model license SPDX id (required)")
	redistribute := fs.Bool("redistribute", false, "license permits redistribution/seeding (review before enabling)")
	base := fs.String("base", "", "base model manifest digest (fine-tunes, optional)")
	draft := fs.String("draft", "", "draft model manifest digest (optional)")
	expertsGroupSize := fs.Int("experts-group-size", 0, "MoE expert tensors per experts/<i>/<g> tile group (0 = one tile per contiguous expert run)")
	tokenizerJSON := fs.String("tokenizer-json", "", "optional HuggingFace tokenizer.json asset for Shared-mode requesters")
	tokenizerConfig := fs.String("tokenizer-config", "", "optional HuggingFace tokenizer_config.json asset (chat template) for Shared-mode requesters")
	chatTemplate := fs.String("chat-template", "", "optional .jinja chat template, for models that keep it outside tokenizer_config.json")
	modelClass := fs.String("class", "", "model class: chat (default) or embedding")
	pooling := fs.String("pooling", "", "embedding pooling: mean|cls|last|max (required for -class embedding)")
	outputDim := fs.Uint("output-dim", 0, "embedding output dimension (required for -class embedding)")
	maxSeqLen := fs.Uint("max-seq-len", 0, "embedding max sequence length (required for -class embedding)")
	normalize := fs.Bool("normalize", false, "L2-normalize embedding vectors (signed manifest bit)")
	var sources, labels, trackers, tokenizerJSONSources, tokenizerConfigSources, chatTemplateSources stringList
	fs.Var(&sources, "source", "HTTPS source URL for the file (repeatable, required)")
	fs.Var(&labels, "content-label", "content label (repeatable; default general)")
	fs.Var(&trackers, "tracker", "tracker base URL hint (repeatable)")
	fs.Var(&tokenizerJSONSources, "tokenizer-json-source", "HTTPS source URL for -tokenizer-json (repeatable)")
	fs.Var(&tokenizerConfigSources, "tokenizer-config-source", "HTTPS source URL for -tokenizer-config (repeatable)")
	fs.Var(&chatTemplateSources, "chat-template-source", "HTTPS source URL for -chat-template (repeatable)")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Fprintln(stdout, "qm-tile", version)
		return nil
	}
	if fs.NArg() != 1 {
		return errors.New("usage: qm-tile [flags] file.gguf")
	}
	path := fs.Arg(0)
	if strings.TrimSpace(*modelID) == "" || strings.TrimSpace(*family) == "" || strings.TrimSpace(*variantName) == "" ||
		strings.TrimSpace(*licenseSPDX) == "" || len(sources) == 0 {
		return errors.New("-model-id, -family, -variant-name, -license-spdx and at least one -source are required")
	}
	if *expertsGroupSize < 0 {
		return errors.New("-experts-group-size must be zero or positive")
	}
	if len(labels) == 0 {
		labels = []string{"general"}
	}
	if *fileName == "" {
		*fileName = filepath.Base(path)
	}
	fh, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return err
	}
	f, err := gguf.Parse(fh, uint64(st.Size()))
	if err != nil {
		return fmt.Errorf("parse/validate %s: %w", path, err)
	}
	tiles := gguf.CutWithOptions(f, gguf.CutOptions{ExpertGroupSize: *expertsGroupSize})
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		return err
	}
	fileSHA, err := gguf.Hash(fh, tiles)
	if err != nil {
		return fmt.Errorf("hash %s: %w", path, err)
	}
	opts := gguf.ManifestOptions{
		ModelID:         *modelID,
		Family:          *family,
		Arch:            *arch,
		Params:          *params,
		ContextMax:      uint32(*contextMax),
		VariantName:     *variantName,
		QualitySuite:    *qualitySuite,
		QualityScore:    *qualityScore,
		QualityRefScore: *qualityRef,
		FileName:        *fileName,
		Sources:         sources,
		LicenseSPDX:     *licenseSPDX,
		Redistribute:    *redistribute,
		ContentLabels:   labels,
		Trackers:        trackers,
		Class:           strings.TrimSpace(*modelClass),
		Pooling:         strings.TrimSpace(*pooling),
		OutputDim:       uint32(*outputDim),
		MaxSeqLen:       uint32(*maxSeqLen),
		Normalize:       *normalize,
	}
	if *base != "" {
		opts.Base = base
	}
	if *draft != "" {
		opts.Draft = draft
	}
	if *expertsGroupSize > 0 {
		opts.Experts = &manifest.ExpertSpec{GroupSize: *expertsGroupSize}
	}
	tokAsset := tokenizerAsset{*tokenizerJSON, tokenizerJSONSources}
	cfgAsset := tokenizerAsset{*tokenizerConfig, tokenizerConfigSources}
	tplAsset := tokenizerAsset{*chatTemplate, chatTemplateSources}
	if tokAsset.given() || cfgAsset.given() || tplAsset.given() {
		tok, err := buildTokenizerSpec(tokAsset, cfgAsset, tplAsset, opts.Class == manifest.ClassEmbedding)
		if err != nil {
			return err
		}
		opts.Tokenizer = tok
	}
	m, err := gguf.BuildManifest(f, fileSHA, tiles, opts)
	if err != nil {
		return err
	}
	digest, err := manifest.Digest(m)
	if err != nil {
		return err
	}
	stats := gguf.Summarise(tiles)
	fmt.Fprintf(stdout, "ACCEPT %s\n", path)
	fmt.Fprintf(stdout, "  arch=%s gguf=v%d align=%d keys=%d tensors=%d size=%d data_start=%d\n",
		f.Architecture, f.Version, f.Alignment, f.KeyCount, len(f.Tensors), f.Size, f.DataStart)
	fmt.Fprintf(stdout, "  tiles=%d split_roles=%d len[min/median/max]=%d/%d/%d small(<1MiB)=%d big(>256MiB)=%d\n",
		stats.Tiles, stats.SplitRoles, stats.MinLen, stats.MedianLen, stats.MaxLen, stats.SmallUnder1MiB, stats.Over256MiB)
	fmt.Fprintf(stdout, "  file_sha256=%s\n  manifest_digest=%s\n", fileSHA, digest)
	if *outPath != "" {
		raw, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		if dir := filepath.Dir(*outPath); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		tmp := *outPath + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, *outPath); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "  wrote %s\n", *outPath)
	}
	return nil
}
