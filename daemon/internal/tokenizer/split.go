package tokenizer

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Published split patterns end in these alternatives. Go has no lookahead, so
// splitter handles them itself: a run of spaces stops one short of the text
// that follows, and that last space joins the next piece.
const splitTail = `|\s+(?!\S)|\s+`

// kimiSplitPattern is the pre-tokenizer published by Kimi Linear's
// tokenization_kimi.py. Go's regexp has no class intersection, so splitters
// expands the two Han-excluding classes below before compiling it.
const kimiSplitPattern = `[\p{Han}]+|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]*[\p{Ll}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]+[\p{Ll}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+` + splitTail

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
	// Kimi Linear (tokenization_kimi.py pat_str; Han runs stay whole and are
	// excluded from the Latin-case alternatives by class intersection).
	kimiSplitPattern,
}

// gpt2SplitPattern is what a ByteLevel pre-tokenizer with use_regex applies.
const gpt2SplitPattern = `'(?:[sdmt]|ll|ve|re)| ?\p{L}+| ?\p{N}+| ?[^\s\p{L}\p{N}]+` + splitTail

// splitter cuts text into the pieces that are merged separately.
type splitter struct{ head *regexp.Regexp }

var splitters = func() map[string]*splitter {
	m := map[string]*splitter{}
	for _, p := range append([]string{gpt2SplitPattern}, splitPatterns...) {
		expanded := p
		if strings.Contains(p, `&&[^\p{Han}]`) {
			expanded = expandKimiClasses(p)
		}
		// \s is Unicode white space in the published patterns, ASCII in Go.
		head := strings.ReplaceAll(strings.TrimSuffix(expanded, splitTail), `[^\s`, `[^\x09-\x0d\x{85}\p{Z}`)
		head = strings.ReplaceAll(head, `\s`, `[\x09-\x0d\x{85}\p{Z}]`)
		m[p] = &splitter{head: regexp.MustCompile(`^(?:` + head + `)`)}
	}
	return m
}()

// expandKimiClasses replaces Go-unsupported character-class intersections in
// the Kimi pattern with equivalent explicit Unicode ranges.
func expandKimiClasses(pattern string) string {
	han := unicode.Scripts["Han"]
	class := func(match func(rune) bool) string {
		var b strings.Builder
		b.WriteByte('[')
		start := rune(-1)
		prev := rune(-1)
		flush := func() {
			if start < 0 {
				return
			}
			if start == prev {
				fmt.Fprintf(&b, `\x{%x}`, start)
			} else {
				fmt.Fprintf(&b, `\x{%x}-\x{%x}`, start, prev)
			}
			start = -1
		}
		for r := rune(0); r <= utf8.MaxRune; r++ {
			if match(r) {
				if start < 0 {
					start = r
				}
				prev = r
			} else {
				flush()
			}
		}
		flush()
		b.WriteByte(']')
		return b.String()
	}
	upper := class(func(r rune) bool {
		return (unicode.Is(unicode.Lu, r) || unicode.Is(unicode.Lt, r) ||
			unicode.Is(unicode.Lm, r) || unicode.Is(unicode.Lo, r) || unicode.Is(unicode.M, r)) && !unicode.Is(han, r)
	})
	lower := class(func(r rune) bool {
		return (unicode.Is(unicode.Ll, r) || unicode.Is(unicode.Lm, r) ||
			unicode.Is(unicode.Lo, r) || unicode.Is(unicode.M, r)) && !unicode.Is(han, r)
	})
	pattern = strings.ReplaceAll(pattern, `[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]`, upper)
	return strings.ReplaceAll(pattern, `[\p{Ll}\p{Lm}\p{Lo}\p{M}&&[^\p{Han}]]`, lower)
}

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
