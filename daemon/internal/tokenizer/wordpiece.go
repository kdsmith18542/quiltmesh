package tokenizer

import (
	"encoding/json"
	"math"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// wordPiece is the BERT tokenizer that embedding models use: words are split
// at spaces and punctuation, then into the longest known pieces.
type wordPiece struct {
	unk           uint64
	prefix        string // marks a piece that continues a word
	maxWordChars  int
	cleanText     bool
	chineseChars  bool
	stripAccents  bool
	lowercase     bool
	before, after []uint64 // special tokens the model expects around the text
}

func parseWordPiece(vocab map[string]uint64, unk, prefix string, maxWordChars int, normalizer, pre, post, decoder json.RawMessage) (*wordPiece, error) {
	unkID, ok := vocab[unk]
	if !ok || prefix == "" || maxWordChars <= 0 || maxWordChars > 1000 {
		return nil, ErrUnsupported
	}
	var n struct {
		Type         string `json:"type"`
		CleanText    bool   `json:"clean_text"`
		ChineseChars bool   `json:"handle_chinese_chars"`
		StripAccents *bool  `json:"strip_accents"`
		Lowercase    bool   `json:"lowercase"`
	}
	if err := json.Unmarshal(normalizer, &n); err != nil || n.Type != "BertNormalizer" {
		return nil, ErrUnsupported
	}
	for raw, want := range map[*json.RawMessage]string{&pre: "BertPreTokenizer", &decoder: "WordPiece"} {
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(*raw, &head); err != nil || head.Type != want {
			return nil, ErrUnsupported
		}
	}
	w := &wordPiece{
		unk: unkID, prefix: prefix, maxWordChars: maxWordChars,
		cleanText: n.CleanText, chineseChars: n.ChineseChars, lowercase: n.Lowercase,
		// Unset follows lowercase, as in the original BERT.
		stripAccents: n.Lowercase,
	}
	if n.StripAccents != nil {
		w.stripAccents = *n.StripAccents
	}
	var p struct {
		Type   string `json:"type"`
		Single []struct {
			Special *struct {
				ID string `json:"id"`
			} `json:"SpecialToken"`
			Sequence *struct {
				ID string `json:"id"`
			} `json:"Sequence"`
		} `json:"single"`
		Special map[string]struct {
			IDs []uint64 `json:"ids"`
		} `json:"special_tokens"`
	}
	if err := json.Unmarshal(post, &p); err != nil || p.Type != "TemplateProcessing" || len(p.Single) > 8 {
		return nil, ErrUnsupported
	}
	seen := false
	for _, part := range p.Single {
		switch {
		case part.Sequence != nil && part.Special == nil && !seen && part.Sequence.ID == "A":
			seen = true
		case part.Special != nil && part.Sequence == nil:
			ids := p.Special[part.Special.ID].IDs
			if len(ids) != 1 || ids[0] > math.MaxUint32 {
				return nil, ErrUnsupported
			}
			if seen {
				w.after = append(w.after, ids[0])
			} else {
				w.before = append(w.before, ids[0])
			}
		default:
			return nil, ErrUnsupported
		}
	}
	if !seen {
		return nil, ErrUnsupported
	}
	return w, nil
}

func isChineseChar(r rune) bool {
	return r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF ||
		r >= 0x20000 && r <= 0x2A6DF || r >= 0x2A700 && r <= 0x2B73F ||
		r >= 0x2B740 && r <= 0x2B81F || r >= 0x2B920 && r <= 0x2CEAF ||
		r >= 0xF900 && r <= 0xFAFF || r >= 0x2F800 && r <= 0x2FA1F
}

func isBertPunct(r rune) bool {
	return r < unicode.MaxASCII && r > ' ' && !unicode.IsLetter(r) && !unicode.IsDigit(r) || unicode.IsPunct(r)
}

func (w *wordPiece) normalize(text string) string {
	var b strings.Builder
	for _, r := range text {
		if w.cleanText {
			// Of the control characters only these three count as spaces.
			switch {
			case r == '\t', r == '\n', r == '\r':
				r = ' '
			case r == unicode.ReplacementChar, unicode.Is(unicode.C, r):
				continue
			case unicode.IsSpace(r):
				r = ' '
			}
		}
		if w.chineseChars && isChineseChar(r) {
			b.WriteByte(' ')
			b.WriteRune(r)
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if w.stripAccents {
		out = strings.Map(func(r rune) rune {
			if unicode.Is(unicode.Mn, r) {
				return -1
			}
			return r
		}, norm.NFD.String(out))
	}
	if w.lowercase {
		out = strings.ToLower(out)
	}
	return out
}

func (w *wordPiece) encode(vocab map[string]uint64, text string) []uint64 {
	var out []uint64
	for _, field := range strings.Fields(w.normalize(text)) {
		start := 0
		for i, r := range field {
			if !isBertPunct(r) {
				continue
			}
			if i > start {
				out = w.appendWord(out, vocab, field[start:i])
			}
			start = i + len(string(r))
			out = w.appendWord(out, vocab, field[i:start])
		}
		if start < len(field) {
			out = w.appendWord(out, vocab, field[start:])
		}
	}
	return out
}

// appendWord adds the pieces of one word, or the unknown token if any part of
// it is not in the vocabulary.
func (w *wordPiece) appendWord(out []uint64, vocab map[string]uint64, word string) []uint64 {
	chars := []rune(word)
	if len(chars) > w.maxWordChars {
		return append(out, w.unk)
	}
	base := len(out)
	for start := 0; start < len(chars); {
		end := len(chars)
		for ; end > start; end-- {
			piece := string(chars[start:end])
			if start > 0 {
				piece = w.prefix + piece
			}
			if id, ok := vocab[piece]; ok {
				out = append(out, id)
				break
			}
		}
		if end == start {
			return append(out[:base], w.unk)
		}
		start = end
	}
	return out
}
