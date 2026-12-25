package tokenizer

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// spaceMark stands for a space in vocabularies made of whole characters.
const spaceMark = "▁"

// byteFallback is a BPE vocabulary of characters, as in Gemma, whose missing
// characters are spelled with one <0xNN> token a byte.
type byteFallback struct {
	ids   [256]uint64
	bytes map[uint64]byte
}

// parseByteFallback accepts the one published layout of these tokenizers:
// spaces become spaceMark, text is merged whole, and decoding undoes both.
func parseByteFallback(vocab map[string]uint64, normalizer, preTokenizer, postProcessor, decoder json.RawMessage) (*byteFallback, error) {
	type part struct {
		Type    string `json:"type"`
		Pattern struct {
			String string `json:"String"`
		} `json:"pattern"`
		Content  string `json:"content"`
		Behavior string `json:"behavior"`
	}
	var norm, pre part
	var dec struct {
		Type     string `json:"type"`
		Decoders []part `json:"decoders"`
	}
	var post struct {
		Type    string                     `json:"type"`
		Special map[string]json.RawMessage `json:"special_tokens"`
	}
	for _, f := range []struct {
		raw json.RawMessage
		to  any
	}{{normalizer, &norm}, {preTokenizer, &pre}, {postProcessor, &post}, {decoder, &dec}} {
		if len(f.raw) == 0 || json.Unmarshal(f.raw, f.to) != nil {
			return nil, ErrUnsupported
		}
	}
	d := dec.Decoders
	if norm.Type != "Replace" || norm.Pattern.String != " " || norm.Content != spaceMark ||
		// No space is left to split at once they are replaced.
		pre.Type != "Split" || pre.Pattern.String != " " || pre.Behavior != "MergedWithPrevious" ||
		post.Type != "TemplateProcessing" || len(post.Special) != 0 ||
		dec.Type != "Sequence" || len(d) != 3 || d[0].Type != "Replace" || d[0].Pattern.String != spaceMark ||
		d[0].Content != " " || d[1].Type != "ByteFallback" || d[2].Type != "Fuse" {
		return nil, ErrUnsupported
	}
	b := &byteFallback{bytes: make(map[uint64]byte, 256)}
	for i := range b.ids {
		id, ok := vocab[fmt.Sprintf("<0x%02X>", i)]
		if !ok {
			return nil, ErrUnsupported
		}
		b.ids[i], b.bytes[id] = id, byte(i)
	}
	return b, nil
}

func (b *byteFallback) encode(t *Tokenizer, text string) []uint64 {
	var symbols []string
	for _, r := range strings.ReplaceAll(text, " ", spaceMark) {
		symbols = append(symbols, string(r))
	}
	var out []uint64
	for _, sym := range t.merge(symbols) {
		if id, ok := t.vocab[sym]; ok {
			out = append(out, id)
			continue
		}
		for i := 0; i < len(sym); i++ {
			out = append(out, b.ids[sym[i]])
		}
	}
	return out
}

func (b *byteFallback) decode(t *Tokenizer, tokens []uint64) (string, error) {
	var out strings.Builder
	var run []byte // consecutive byte tokens
	flush := func() {
		if utf8.Valid(run) {
			out.Write(run)
		} else {
			out.WriteString(strings.Repeat("\uFFFD", len(run)))
		}
		run = run[:0]
	}
	for _, id := range tokens {
		if at, ok := t.addedByID[id]; ok && at.special {
			continue
		}
		if c, ok := b.bytes[id]; ok {
			run = append(run, c)
			continue
		}
		tok, ok := t.idToToken[id]
		if !ok {
			return "", ErrInvalidToken
		}
		flush()
		out.WriteString(strings.ReplaceAll(tok, spaceMark, " "))
	}
	flush()
	return out.String(), nil
}
