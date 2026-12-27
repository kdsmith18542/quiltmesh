// Package tokenizer implements the requester-side Shared-mode tokenizer:
// strict parsing of signed manifest tokenizer assets (HuggingFace
// tokenizer.json, byte-level BPE or BERT WordPiece, + tokenizer_config.json
// chat template hash),
// local encoding/detokenization, and a bounded verified asset fetcher/cache.
// Prompt and reply text is processed in memory only and never logged.
package tokenizer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"golang.org/x/text/unicode/norm"
)

var (
	ErrInvalidFormat    = errors.New("tokenizer: invalid manifest tokenizer assets")
	ErrUnsupported      = errors.New("tokenizer: unsupported tokenizer format")
	ErrTemplateMismatch = errors.New("tokenizer: template hash mismatch")
	ErrAssetUnavailable = errors.New("tokenizer: asset unavailable")
	ErrInvalidText      = errors.New("tokenizer: invalid text")
	ErrInvalidToken     = errors.New("tokenizer: invalid token id")
)

const (
	maxVocabEntries = 1_000_000
	maxMerges       = 2_000_000
	maxAddedTokens  = 10_000
)

type mergePair struct{ a, b string }

type addedToken struct {
	id      uint64
	content string
	special bool
}

type normalizer func(string) string

// Tokenizer is an immutable parsed tokenizer instance.
type Tokenizer struct {
	vocab        map[string]uint64
	idToToken    map[uint64]string
	ranks        map[mergePair]int
	added        []addedToken
	addedByID    map[uint64]addedToken
	addedList    []string
	norm         normalizer
	split        *splitter // nil leaves text whole
	wholeWords   bool      // a piece in the vocabulary is not merged from bytes
	template     *chatTemplate
	wordPiece    *wordPiece    // nil for byte-level BPE
	byteFallback *byteFallback // nil unless the vocabulary has byte tokens
}

func normalizeFunc(n normalizer) normalizer {
	if n == nil {
		return func(s string) string { return s }
	}
	return n
}

func parseNormalizer(raw json.RawMessage) (normalizer, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return func(s string) string { return s }, nil
	}
	var head struct {
		Type        string            `json:"type"`
		Normalizers []json.RawMessage `json:"normalizers"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, ErrUnsupported
	}
	switch head.Type {
	case "NFC":
		return func(s string) string { return norm.NFC.String(s) }, nil
	case "NFKC":
		return func(s string) string { return norm.NFKC.String(s) }, nil
	case "NFD":
		return func(s string) string { return norm.NFD.String(s) }, nil
	case "NFKD":
		return func(s string) string { return norm.NFKD.String(s) }, nil
	case "Sequence":
		if len(head.Normalizers) == 0 || len(head.Normalizers) > 8 {
			return nil, ErrUnsupported
		}
		funcs := make([]normalizer, 0, len(head.Normalizers))
		for _, item := range head.Normalizers {
			fn, err := parseNormalizer(item)
			if err != nil {
				return nil, err
			}
			funcs = append(funcs, fn)
		}
		return func(s string) string {
			for _, fn := range funcs {
				s = fn(s)
			}
			return s
		}, nil
	default:
		return nil, ErrUnsupported
	}
}

func parsePreTokenizer(raw json.RawMessage) (*splitter, error) {
	type part struct {
		Type    string `json:"type"`
		Pattern struct {
			Regex *string `json:"Regex"`
		} `json:"pattern"`
		Behavior  string `json:"behavior"`
		Invert    bool   `json:"invert"`
		UseRegex  bool   `json:"use_regex"`
		AddPrefix bool   `json:"add_prefix_space"`
	}
	var head struct {
		part
		Pretokenizers []part `json:"pretokenizers"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &head) != nil {
		return nil, ErrUnsupported
	}
	parts := head.Pretokenizers
	if head.Type != "Sequence" {
		parts = []part{head.part}
	}
	// One optional Split, then the byte mapping.
	if len(parts) == 0 || len(parts) > 2 {
		return nil, ErrUnsupported
	}
	last := parts[len(parts)-1]
	if last.Type != "ByteLevel" || last.AddPrefix || last.UseRegex && len(parts) == 2 {
		return nil, ErrUnsupported
	}
	if len(parts) == 1 {
		if last.UseRegex {
			return splitters[gpt2SplitPattern], nil
		}
		return nil, nil
	}
	first := parts[0]
	if first.Type != "Split" || first.Invert || first.Behavior != "Isolated" ||
		first.Pattern.Regex == nil || splitters[*first.Pattern.Regex] == nil {
		return nil, ErrUnsupported
	}
	return splitters[*first.Pattern.Regex], nil
}

func validateDecoder(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var head struct {
		Type     string            `json:"type"`
		Decoders []json.RawMessage `json:"decoders"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return ErrUnsupported
	}
	switch head.Type {
	case "ByteLevel":
		return nil
	case "Sequence":
		if len(head.Decoders) == 0 || len(head.Decoders) > 8 {
			return ErrUnsupported
		}
		for _, item := range head.Decoders {
			if err := validateDecoder(item); err != nil {
				return err
			}
		}
		return nil
	default:
		return ErrUnsupported
	}
}

func validatePostProcessor(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var head struct {
		Type    string            `json:"type"`
		Decoder []json.RawMessage `json:"processors"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return ErrUnsupported
	}
	switch head.Type {
	case "ByteLevel":
		return nil
	case "TemplateProcessing":
		var tp struct {
			Single        []map[string]json.RawMessage `json:"single"`
			Pair          []map[string]json.RawMessage `json:"pair"`
			SpecialTokens map[string]json.RawMessage   `json:"special_tokens"`
		}
		if err := json.Unmarshal(raw, &tp); err != nil || tp.SpecialTokens == nil ||
			len(tp.Single) > 16 || len(tp.Pair) > 32 {
			return ErrUnsupported
		}
		for _, list := range [][]map[string]json.RawMessage{tp.Single, tp.Pair} {
			for _, item := range list {
				if len(item) != 1 {
					return ErrUnsupported
				}
				for kind := range item {
					if kind != "SpecialToken" && kind != "Sequence" && kind != "Pair" {
						return ErrUnsupported
					}
				}
			}
		}
		return nil
	default:
		return ErrUnsupported
	}
}

func parseMerges(raw []json.RawMessage) (map[mergePair]int, error) {
	if len(raw) > maxMerges {
		return nil, ErrInvalidFormat
	}
	ranks := make(map[mergePair]int, len(raw))
	for i, item := range raw {
		var parts []string
		if err := json.Unmarshal(item, &parts); err == nil {
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return nil, ErrInvalidFormat
			}
		} else {
			var line string
			if err := json.Unmarshal(item, &line); err != nil {
				return nil, ErrInvalidFormat
			}
			a, b, ok := strings.Cut(line, " ")
			if !ok || a == "" || b == "" {
				return nil, ErrInvalidFormat
			}
			parts = []string{a, b}
		}
		pair := mergePair{a: parts[0], b: parts[1]}
		if _, dup := ranks[pair]; dup {
			return nil, ErrInvalidFormat
		}
		ranks[pair] = i
	}
	return ranks, nil
}

const configFile = "tokenizer_config.json"

// configToken reads a token given as text or as an object with its content.
func configToken(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var token struct {
		Content string `json:"content"`
	}
	_ = json.Unmarshal(raw, &token)
	return token.Content
}

// Parse validates the signed manifest tokenizer assets and parses the
// tokenizer JSON/config. The caller supplies the verified asset bytes keyed by
// manifest file path.
func Parse(spec *manifest.TokenizerSpec, files map[string][]byte) (*Tokenizer, error) {
	if spec == nil || spec.Format != manifest.TokenizerFormatHFBPE {
		return nil, ErrInvalidFormat
	}
	verifyFile := func(f manifest.File) ([]byte, error) {
		raw, ok := files[f.Path]
		if !ok {
			return nil, ErrInvalidFormat
		}
		if uint64(len(raw)) != f.Size {
			return nil, ErrInvalidFormat
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			return nil, ErrInvalidFormat
		}
		return raw, nil
	}
	var tokRaw, cfgRaw, config []byte
	for _, f := range spec.Files {
		raw, err := verifyFile(f)
		if err != nil {
			return nil, err
		}
		if f.Path == configFile {
			config = raw
		}
		switch f.Path {
		case spec.TokenizerPath:
			tokRaw = raw
		case spec.TemplatePath:
			cfgRaw = raw
		}
	}
	if len(tokRaw) == 0 || len(cfgRaw) == 0 {
		return nil, ErrInvalidFormat
	}
	// The template is a field of tokenizer_config.json or a .jinja file of its
	// own. A .jinja file may print the tokens that the config names.
	var cfg struct {
		ChatTemplate string          `json:"chat_template"`
		BOS          json.RawMessage `json:"bos_token"`
		EOS          json.RawMessage `json:"eos_token"`
	}
	standalone := strings.HasSuffix(spec.TemplatePath, ".jinja")
	if !standalone {
		config = cfgRaw
	}
	if len(config) > 0 {
		if err := json.Unmarshal(config, &cfg); err != nil {
			return nil, ErrInvalidFormat
		}
	}
	if standalone {
		cfg.ChatTemplate = string(cfgRaw)
	}
	// Embedding models have no chat template. The signed template_hash is
	// then TemplateHashForChatTemplate("") — a no-template pin — and the
	// tokenizer serves Encode/Decode only (ApplyChatTemplate fails closed).
	var template *chatTemplate
	chatTemplate := strings.TrimSpace(cfg.ChatTemplate)
	if chatTemplate == "" {
		if spec.TemplateHash != manifest.TemplateHashForChatTemplate("") {
			return nil, ErrTemplateMismatch
		}
	} else {
		if manifest.TemplateHashForChatTemplate(chatTemplate) != spec.TemplateHash {
			return nil, ErrTemplateMismatch
		}
		parsed, err := parseTemplate(chatTemplate)
		if err != nil {
			return nil, err
		}
		parsed.bos, parsed.eos = configToken(cfg.BOS), configToken(cfg.EOS)
		template = parsed
	}

	var doc struct {
		Normalizer    json.RawMessage `json:"normalizer"`
		PreTokenizer  json.RawMessage `json:"pre_tokenizer"`
		PostProcessor json.RawMessage `json:"post_processor"`
		Decoder       json.RawMessage `json:"decoder"`
		AddedTokens   []struct {
			ID         uint64 `json:"id"`
			Content    string `json:"content"`
			Special    bool   `json:"special"`
			Normalized bool   `json:"normalized"`
			Lstrip     bool   `json:"lstrip"`
			Rstrip     bool   `json:"rstrip"`
		} `json:"added_tokens"`
		Model struct {
			Type         string            `json:"type"`
			Vocab        map[string]uint64 `json:"vocab"`
			Merges       []json.RawMessage `json:"merges"`
			ByteFallback bool              `json:"byte_fallback"`
			IgnoreMerges bool              `json:"ignore_merges"`
			UnkToken     string            `json:"unk_token"`
			Prefix       string            `json:"continuing_subword_prefix"`
			MaxWordChars int               `json:"max_input_chars_per_word"`
		} `json:"model"`
	}
	if err := json.Unmarshal(tokRaw, &doc); err != nil {
		return nil, ErrInvalidFormat
	}
	if doc.Model.Type != "BPE" && doc.Model.Type != "WordPiece" || doc.Model.ByteFallback && doc.Model.Type != "BPE" ||
		len(doc.Model.Vocab) == 0 || len(doc.Model.Vocab) > maxVocabEntries ||
		len(doc.AddedTokens) > maxAddedTokens {
		return nil, ErrUnsupported
	}
	t := &Tokenizer{
		vocab:     make(map[string]uint64, len(doc.Model.Vocab)),
		idToToken: make(map[uint64]string, len(doc.Model.Vocab)+len(doc.AddedTokens)),
		addedByID: map[uint64]addedToken{},
	}
	for token, id := range doc.Model.Vocab {
		if token == "" || id > math.MaxUint32 {
			return nil, ErrInvalidFormat
		}
		if _, dup := t.idToToken[id]; dup {
			return nil, ErrInvalidFormat
		}
		t.vocab[token] = id
		t.idToToken[id] = token
	}
	if len(doc.Model.Merges) > 0 {
		ranks, err := parseMerges(doc.Model.Merges)
		if err != nil {
			return nil, err
		}
		t.ranks = ranks
	}
	seenAddedContent := map[string]bool{}
	for _, a := range doc.AddedTokens {
		if a.Content == "" || a.ID > math.MaxUint32 || a.Lstrip || a.Rstrip || seenAddedContent[a.Content] {
			return nil, ErrUnsupported
		}
		if existing, ok := t.idToToken[a.ID]; ok && existing != a.Content {
			return nil, ErrInvalidFormat
		}
		seenAddedContent[a.Content] = true
		at := addedToken{id: a.ID, content: a.Content, special: a.Special}
		t.added = append(t.added, at)
		t.addedByID[a.ID] = at
		t.idToToken[a.ID] = a.Content
		t.vocab[a.Content] = a.ID
	}
	sort.SliceStable(t.added, func(i, j int) bool {
		if len(t.added[i].content) != len(t.added[j].content) {
			return len(t.added[i].content) > len(t.added[j].content)
		}
		return t.added[i].id < t.added[j].id
	})
	for _, a := range t.added {
		t.addedList = append(t.addedList, a.content)
	}
	if doc.Model.Type == "WordPiece" {
		wp, err := parseWordPiece(t.vocab, doc.Model.UnkToken, doc.Model.Prefix, doc.Model.MaxWordChars,
			doc.Normalizer, doc.PreTokenizer, doc.PostProcessor, doc.Decoder)
		if err != nil {
			return nil, err
		}
		t.wordPiece, t.template = wp, template
		return t, nil
	}
	if doc.Model.ByteFallback {
		bf, err := parseByteFallback(t.vocab, doc.Normalizer, doc.PreTokenizer, doc.PostProcessor, doc.Decoder)
		if err != nil {
			return nil, err
		}
		t.byteFallback, t.template = bf, template
		return t, nil
	}
	if err := validatePostProcessor(doc.PostProcessor); err != nil {
		return nil, err
	}
	if err := validateDecoder(doc.Decoder); err != nil {
		return nil, err
	}
	nf, err := parseNormalizer(doc.Normalizer)
	if err != nil {
		return nil, err
	}
	t.norm = normalizeFunc(nf)
	split, err := parsePreTokenizer(doc.PreTokenizer)
	if err != nil {
		return nil, err
	}
	t.split, t.wholeWords = split, doc.Model.IgnoreMerges
	t.template = template
	return t, nil
}

// ApplyChatTemplate renders the signed tokenizer_config.json chat template
// with the supplied role/content messages. It supports a bounded, data-only
// Jinja subset sufficient for Qwen/ChatML templates and fails closed on
// unsupported constructs.
func (t *Tokenizer) ApplyChatTemplate(messages []ChatMessage, opts ChatOptions) (string, error) {
	if t == nil || t.template == nil {
		return "", ErrTemplateUnsupported
	}
	return t.template.render(messages, opts)
}

// Chars / byte mapping helpers (GPT-2 byte-level BPE bijection).
var (
	byteToChar [256]string
	charToByte map[rune]byte
)

func init() {
	bs := make([]int, 0, 256)
	for b := int('!'); b <= int('~'); b++ {
		bs = append(bs, b)
	}
	for b := 0xA1; b <= 0xAC; b++ {
		bs = append(bs, b)
	}
	for b := 0xAE; b <= 0xFF; b++ {
		bs = append(bs, b)
	}
	cs := append([]int(nil), bs...)
	orig := map[int]bool{}
	for _, b := range bs {
		orig[b] = true
	}
	n := 0
	for b := 0; b < 256; b++ {
		if !orig[b] {
			bs = append(bs, b)
			cs = append(cs, 256+n)
			n++
		}
	}
	charToByte = make(map[rune]byte, 256)
	for i, b := range bs {
		ch := rune(cs[i])
		byteToChar[b] = string(ch)
		charToByte[ch] = byte(b)
	}
}

func (t *Tokenizer) encodePlain(text string) ([]uint64, error) {
	if text == "" {
		return nil, nil
	}
	if t.wordPiece != nil {
		return t.wordPiece.encode(t.vocab, text), nil
	}
	if t.byteFallback != nil {
		return t.byteFallback.encode(t, text), nil
	}
	text = t.norm(text)
	var pieces []string
	if t.split != nil {
		pieces = t.split.split(text)
	} else {
		pieces = []string{text}
	}
	var out []uint64
	for _, piece := range pieces {
		var mapped strings.Builder
		for i := 0; i < len(piece); i++ {
			mapped.WriteString(byteToChar[piece[i]])
		}
		if id, ok := t.vocab[mapped.String()]; ok && t.wholeWords {
			out = append(out, id)
			continue
		}
		var symbols []string
		for _, r := range mapped.String() {
			symbols = append(symbols, string(r))
		}
		for _, sym := range t.merge(symbols) {
			id, ok := t.vocab[sym]
			if !ok {
				return nil, ErrInvalidText
			}
			out = append(out, id)
		}
	}
	return out, nil
}

// Encode tokenizes text using the signed tokenizer assets. Output token IDs
// are bounded to uint32 by the protocol. For BERT models they include the
// special tokens the model expects around the text.
func (t *Tokenizer) Encode(text string) ([]uint64, error) {
	if t == nil {
		return nil, ErrInvalidFormat
	}
	ids, err := t.encodeText(text)
	if err != nil || t.wordPiece == nil {
		return ids, err
	}
	out := append([]uint64(nil), t.wordPiece.before...)
	return append(append(out, ids...), t.wordPiece.after...), nil
}

func (t *Tokenizer) encodeText(text string) ([]uint64, error) {
	if len(text) > 1<<20 {
		return nil, ErrInvalidText
	}
	if len(t.added) == 0 {
		return t.encodePlain(text)
	}
	var out []uint64
	pos := 0
	plainStart := 0
	flush := func(end int) error {
		if end <= plainStart {
			return nil
		}
		ids, err := t.encodePlain(text[plainStart:end])
		if err != nil {
			return err
		}
		out = append(out, ids...)
		return nil
	}
	for pos < len(text) {
		matched := false
		for _, content := range t.addedList {
			if strings.HasPrefix(text[pos:], content) {
				if err := flush(pos); err != nil {
					return nil, err
				}
				out = append(out, t.vocab[content])
				pos += len(content)
				plainStart = pos
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		_, size := utf8.DecodeRuneInString(text[pos:])
		if size <= 0 {
			size = 1
		}
		pos += size
	}
	if err := flush(len(text)); err != nil {
		return nil, err
	}
	return out, nil
}

// Decode maps output token IDs back to text. Special added tokens are skipped
// for clean display; any unknown ID fails closed.
func (t *Tokenizer) Decode(tokens []uint64) (string, error) {
	if t == nil {
		return "", ErrInvalidFormat
	}
	if t.wordPiece != nil {
		return "", ErrUnsupported // embedding models produce no tokens
	}
	if t.byteFallback != nil {
		return t.byteFallback.decode(t, tokens)
	}
	var buf bytes.Buffer
	for _, id := range tokens {
		if id > math.MaxUint32 {
			return "", ErrInvalidToken
		}
		if at, ok := t.addedByID[id]; ok {
			if !at.special {
				buf.WriteString(at.content)
			}
			continue
		}
		tok, ok := t.idToToken[id]
		if !ok {
			return "", ErrInvalidToken
		}
		for _, r := range tok {
			b, ok := charToByte[r]
			if !ok {
				return "", ErrInvalidToken
			}
			buf.WriteByte(b)
		}
	}
	return strings.ToValidUTF8(buf.String(), "\uFFFD"), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
