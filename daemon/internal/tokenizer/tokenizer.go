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
	"unicode"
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
	maxVocabEntries  = 1_000_000
	maxMerges        = 2_000_000
	maxAddedTokens   = 10_000
	qwenSplitPattern = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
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
	vocab      map[string]uint64
	idToToken  map[uint64]string
	ranks      map[mergePair]int
	added      []addedToken
	addedByID  map[uint64]addedToken
	addedList  []string
	norm       normalizer
	splitRegex bool // apply Qwen/GPT byte-level regex splitter
	template   *chatTemplate
	wordPiece  *wordPiece // nil for byte-level BPE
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

func parsePreTokenizer(raw json.RawMessage) (bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return false, ErrUnsupported
	}
	var head struct {
		Type          string            `json:"type"`
		Pretokenizers []json.RawMessage `json:"pretokenizers"`
		Pattern       struct {
			Regex *string `json:"Regex"`
		} `json:"pattern"`
		Behavior  string `json:"behavior"`
		Invert    bool   `json:"invert"`
		UseRegex  bool   `json:"use_regex"`
		Trim      bool   `json:"trim_offsets"`
		AddPrefix bool   `json:"add_prefix_space"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return false, ErrUnsupported
	}
	switch head.Type {
	case "ByteLevel":
		return head.UseRegex, nil
	case "Sequence":
		if len(head.Pretokenizers) == 0 || len(head.Pretokenizers) > 8 {
			return false, ErrUnsupported
		}
		haveByteLevel := false
		split := false
		for _, item := range head.Pretokenizers {
			var part struct {
				Type    string `json:"type"`
				Pattern struct {
					Regex *string `json:"Regex"`
				} `json:"pattern"`
				Behavior  string `json:"behavior"`
				Invert    bool   `json:"invert"`
				UseRegex  bool   `json:"use_regex"`
				AddPrefix bool   `json:"add_prefix_space"`
				Trim      bool   `json:"trim_offsets"`
			}
			if err := json.Unmarshal(item, &part); err != nil {
				return false, ErrUnsupported
			}
			switch part.Type {
			case "Split":
				if split || part.Invert || part.Behavior != "Isolated" || part.Pattern.Regex == nil ||
					*part.Pattern.Regex != qwenSplitPattern {
					return false, ErrUnsupported
				}
				split = true
			case "ByteLevel":
				if haveByteLevel {
					return false, ErrUnsupported
				}
				haveByteLevel = true
			default:
				return false, ErrUnsupported
			}
		}
		if !haveByteLevel {
			return false, ErrUnsupported
		}
		return split, nil
	default:
		return false, ErrUnsupported
	}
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
	var tokRaw, cfgRaw []byte
	for _, f := range spec.Files {
		raw, err := verifyFile(f)
		if err != nil {
			return nil, err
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
	var cfg struct {
		ChatTemplate string `json:"chat_template"`
	}
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		return nil, ErrInvalidFormat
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
	if doc.Model.Type != "BPE" && doc.Model.Type != "WordPiece" || doc.Model.ByteFallback || doc.Model.IgnoreMerges ||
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
	t.splitRegex = split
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

func isLetter(r rune) bool { return unicode.IsLetter(r) }
func isNumber(r rune) bool { return unicode.IsNumber(r) }
func isCRLF(r rune) bool   { return r == '\r' || r == '\n' }

func contractionLen(r []rune) int {
	lower := strings.ToLower(string(r[:min(len(r), 4)]))
	for _, c := range []string{"'re", "'ve", "'ll", "'s", "'t", "'m", "'d"} {
		if strings.HasPrefix(lower, c) {
			return len([]rune(c))
		}
	}
	return 0
}

func splitQwen(text string) []string {
	r := []rune(text)
	out := make([]string, 0, len(r)/2+1)
	for i := 0; i < len(r); {
		start := i
		if r[i] == '\'' {
			if n := contractionLen(r[i:]); n > 0 {
				out = append(out, string(r[i:i+n]))
				i += n
				continue
			}
		}
		if isLetter(r[i]) {
			i++
			for i < len(r) && isLetter(r[i]) {
				i++
			}
			out = append(out, string(r[start:i]))
			continue
		}
		if !isCRLF(r[i]) && !isLetter(r[i]) && !isNumber(r[i]) && i+1 < len(r) && isLetter(r[i+1]) {
			i += 2
			for i < len(r) && isLetter(r[i]) {
				i++
			}
			out = append(out, string(r[start:i]))
			continue
		}
		if isNumber(r[i]) {
			i++
			out = append(out, string(r[start:i]))
			continue
		}
		if r[i] == ' ' && i+1 < len(r) && !unicode.IsSpace(r[i+1]) && !isLetter(r[i+1]) && !isNumber(r[i+1]) {
			j := i + 1
			for j < len(r) && !unicode.IsSpace(r[j]) && !isLetter(r[j]) && !isNumber(r[j]) {
				j++
			}
			if j > i+1 {
				for j < len(r) && isCRLF(r[j]) {
					j++
				}
				out = append(out, string(r[start:j]))
				i = j
				continue
			}
		}
		if !unicode.IsSpace(r[i]) && !isLetter(r[i]) && !isNumber(r[i]) {
			j := i + 1
			for j < len(r) && !unicode.IsSpace(r[j]) && !isLetter(r[j]) && !isNumber(r[j]) {
				j++
			}
			for j < len(r) && isCRLF(r[j]) {
				j++
			}
			out = append(out, string(r[start:j]))
			i = j
			continue
		}
		if unicode.IsSpace(r[i]) {
			j := i
			lastNL := -1
			for j < len(r) && unicode.IsSpace(r[j]) {
				if isCRLF(r[j]) {
					lastNL = j
				}
				j++
			}
			end := j
			if lastNL >= i {
				end = lastNL + 1
			}
			out = append(out, string(r[start:end]))
			i = end
			continue
		}
		_, size := utf8.DecodeRuneInString(string(r[i]))
		if size == 0 {
			size = 1
		}
		out = append(out, string(r[i]))
		i++
	}
	return out
}

func (t *Tokenizer) bpeWord(word string) ([]string, error) {
	symbols := make([]string, 0, len(word))
	for _, r := range word {
		symbols = append(symbols, string(r))
	}
	if len(symbols) == 0 {
		return nil, nil
	}
	for len(symbols) > 1 {
		bestRank := math.MaxInt
		bestA, bestB := "", ""
		for i := 0; i+1 < len(symbols); i++ {
			if rank, ok := t.ranks[mergePair{a: symbols[i], b: symbols[i+1]}]; ok && rank < bestRank {
				bestRank = rank
				bestA, bestB = symbols[i], symbols[i+1]
			}
		}
		if bestRank == math.MaxInt {
			break
		}
		merged := make([]string, 0, len(symbols))
		for i := 0; i < len(symbols); {
			if i+1 < len(symbols) && symbols[i] == bestA && symbols[i+1] == bestB {
				merged = append(merged, bestA+bestB)
				i += 2
			} else {
				merged = append(merged, symbols[i])
				i++
			}
		}
		symbols = merged
	}
	return symbols, nil
}

func (t *Tokenizer) encodePlain(text string) ([]uint64, error) {
	if text == "" {
		return nil, nil
	}
	if t.wordPiece != nil {
		return t.wordPiece.encode(t.vocab, text), nil
	}
	text = t.norm(text)
	var pieces []string
	if t.splitRegex {
		pieces = splitQwen(text)
	} else {
		pieces = []string{text}
	}
	var out []uint64
	for _, piece := range pieces {
		var mapped strings.Builder
		for i := 0; i < len(piece); i++ {
			mapped.WriteString(byteToChar[piece[i]])
		}
		symbols, err := t.bpeWord(mapped.String())
		if err != nil {
			return nil, err
		}
		for _, sym := range symbols {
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
