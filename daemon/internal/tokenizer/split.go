package tokenizer

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Published split patterns end in these alternatives. Go has no lookahead, so
// splitter handles them itself: a run of spaces stops one short of the text
// that follows, and that last space joins the next piece.
const splitTail = `|\s+(?!\S)|\s+`

// splitPatterns are the Split regexes the reader knows, by the model family
// that introduced them. A tokenizer with any other pattern is refused.
var splitPatterns = []string{
	// Qwen3
	`(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+` + splitTail,
	// Qwen3.5 and Qwen4
	`(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?[\p{L}\p{M}]+|\p{N}| ?[^\s\p{L}\p{M}\p{N}]+[\r\n]*|\s*[\r\n]+` + splitTail,
	// GLM-4
	`(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+` + splitTail,
	// gpt-oss
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+` + splitTail,
	// Mistral and Nemotron
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+` + splitTail,
}

// gpt2SplitPattern is what a ByteLevel pre-tokenizer with use_regex applies.
const gpt2SplitPattern = `'(?:[sdmt]|ll|ve|re)| ?\p{L}+| ?\p{N}+| ?[^\s\p{L}\p{N}]+` + splitTail

// splitter cuts text into the pieces that are merged separately.
type splitter struct{ head *regexp.Regexp }

var splitters = func() map[string]*splitter {
	m := map[string]*splitter{}
	for _, p := range append([]string{gpt2SplitPattern}, splitPatterns...) {
		// \s is Unicode white space in the published patterns, ASCII in Go.
		head := strings.ReplaceAll(strings.TrimSuffix(p, splitTail), `[^\s`, `[^\x09-\x0d\x{85}\p{Z}`)
		head = strings.ReplaceAll(head, `\s`, `[\x09-\x0d\x{85}\p{Z}]`)
		m[p] = &splitter{head: regexp.MustCompile(`^(?:` + head + `)`)}
	}
	return m
}()

func (s *splitter) split(text string) []string {
	out := make([]string, 0, len(text)/4+1)
	for text != "" {
		n := 0
		if loc := s.head.FindStringIndex(text); loc != nil {
			n = loc[1]
		}
		if n == 0 {
			n = spaceRun(text)
		}
		out = append(out, text[:n])
		text = text[n:]
	}
	return out
}

// spaceRun is the length of the piece that starts with white space, and of one
// character if text starts with something else.
func spaceRun(text string) int {
	end, last := 0, 0
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if !unicode.IsSpace(r) {
			break
		}
		last = end
		end += size
	}
	switch {
	case end == 0:
		_, size := utf8.DecodeRuneInString(text)
		return size
	case end == len(text) || last == 0:
		return end
	default:
		return last
	}
}
