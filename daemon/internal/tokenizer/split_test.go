package tokenizer

import (
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// The pieces are those of the Hugging Face tokenizers library. The numbers
// index splitPatterns; -1 is the ByteLevel pattern.
func TestSplitMatchesTheReference(t *testing.T) {
	for _, c := range []struct {
		text     string
		patterns []int
		want     []string
	}{
		{"a  b\n\n   c", []int{0, 1, 2, 3, 4}, []string{"a", " ", " b", "\n\n", "  ", " c"}},
		{"a  b\n\n   c", []int{-1}, []string{"a", " ", " b", "\n\n  ", " c"}},
		{"  if x:\n\treturn 12345 ", []int{0, 1, 4}, []string{" ", " if", " x", ":\n", "\treturn", " ", "1", "2", "3", "4", "5", " "}},
		{"  if x:\n\treturn 12345 ", []int{2, 3}, []string{" ", " if", " x", ":\n", "\treturn", " ", "123", "45", " "}},
		{"  if x:\n\treturn 12345 ", []int{-1}, []string{" ", " if", " x", ":", "\n", "\t", "return", " 12345", " "}},
		{"I'M x's 'LL", []int{0, 1, 2, 4}, []string{"I", "'M", " x", "'s", " '", "LL"}},
		{"I'M x's 'LL", []int{3}, []string{"I'M", " x's", " '", "LL"}},
		{"I'M x's 'LL", []int{-1}, []string{"I", "'", "M", " x", "'s", " '", "LL"}},
		{"\u0928\u092e\u0938\u094d\u0924\u0947 e\u0301", []int{0, 2}, []string{"\u0928\u092e\u0938", "\u094d\u0924", "\u0947", " e", "\u0301"}},
		{"\u0928\u092e\u0938\u094d\u0924\u0947 e\u0301", []int{1, 3, 4}, []string{"\u0928\u092e\u0938\u094d\u0924\u0947", " e\u0301"}},
		{"\u0928\u092e\u0938\u094d\u0924\u0947 e\u0301", []int{-1}, []string{"\u0928\u092e\u0938", "\u094d", "\u0924", "\u0947", " e", "\u0301"}},
		{"//a.b/\n/", []int{0, 1, 2}, []string{"//", "a", ".b", "/\n", "/"}},
		{"//a.b/\n/", []int{3, 4}, []string{"//", "a", ".b", "/\n/"}},
		{"//a.b/\n/", []int{-1}, []string{"//", "a", ".", "b", "/", "\n", "/"}},
		{"HTTPServer iPhone's", []int{0, 1, 2, -1}, []string{"HTTPServer", " iPhone", "'s"}},
		{"HTTPServer iPhone's", []int{3}, []string{"HTTPServer", " i", "Phone's"}},
		{"HTTPServer iPhone's", []int{4}, []string{"HTTPServer", " i", "Phone", "'s"}},
		{"a\u00a0b\u0085 \u3000c", []int{0, 1, 2, 3, 4}, []string{"a", "\u00a0b", "\u0085 ", "\u3000c"}},
		{"a\u00a0b\u0085 \u3000c", []int{-1}, []string{"a", "\u00a0", "b", "\u0085 ", "\u3000", "c"}},
		{"!\r\n\r\n ?", []int{0, 1, 2, 3, 4}, []string{"!\r\n\r\n", " ?"}},
		{"!\r\n\r\n ?", []int{-1}, []string{"!", "\r\n\r\n", " ?"}},
		{"\u0130 \u01c5a \u6f22\u5b57ab", []int{0, 1, 2, 3, 4, -1}, []string{"\u0130", " \u01c5a", " \u6f22\u5b57ab"}},
		// Kimi Linear (pattern 5): Han runs stay whole and exclude Han from Latin words.
		{"hello, world!", []int{5}, []string{"hello", ",", " world", "!"}},
		{"\u4e2d\u6587\u6d4b\u8bd5\uff1a\u5317\u4eac\u6b22\u8fce\u4f60\uff01\u4e0d\u662f\u6240\u6709\u4e2d\u6587\u90fd\u662f\u82f1\u6587\u3002", []int{5}, []string{"\u4e2d\u6587\u6d4b\u8bd5", "\uff1a", "\u5317\u4eac\u6b22\u8fce\u4f60", "\uff01", "\u4e0d\u662f\u6240\u6709\u4e2d\u6587\u90fd\u662f\u82f1\u6587", "\u3002"}},
		{"Mixed \u4e2d\u6587 English 123 and emoji \U0001f600 test.", []int{5}, []string{"Mixed", " ", "\u4e2d\u6587", " English", " ", "123", " and", " emoji", " \U0001f600", " test", "."}},
		{"HTTPServer iPhone's", []int{5}, []string{"HTTPServer", " i", "Phone's"}},
		{"a  b\n\n   c", []int{5}, []string{"a", " ", " b", "\n\n", "  ", " c"}},
	} {
		for _, i := range c.patterns {
			pattern := gpt2SplitPattern
			if i >= 0 {
				pattern = splitPatterns[i]
			}
			if got := splitters[pattern].split(c.text); !slices.Equal(got, c.want) {
				t.Errorf("pattern %d, %q: got %q, want %q", i, c.text, got, c.want)
			}
		}
	}
}

func TestSplitKeepsEveryByte(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	alphabet := []string{" ", "  ", "\n", "\r", "\t", "a", "B", "1", "'s", "'", "/", "!", "\u00e9", "\u0301", "\u6f22", "\u00a0", "\xff"}
	for range 2000 {
		var b strings.Builder
		for range r.Intn(20) {
			b.WriteString(alphabet[r.Intn(len(alphabet))])
		}
		for pattern, s := range splitters {
			if got := strings.Join(s.split(b.String()), ""); got != b.String() {
				t.Fatalf("%s: %q became %q", pattern, b.String(), got)
			}
		}
	}
}

// slowMerge rescans all pairs for each join, the textbook form of merge.
func slowMerge(ranks map[mergePair]int, symbols []string) []string {
	for {
		at, best := -1, 0
		for i := 0; i+1 < len(symbols); i++ {
			if rank, ok := ranks[mergePair{symbols[i], symbols[i+1]}]; ok && (at < 0 || rank < best) {
				at, best = i, rank
			}
		}
		if at < 0 {
			return symbols
		}
		symbols = slices.Concat(symbols[:at], []string{symbols[at] + symbols[at+1]}, symbols[at+2:])
	}
}

func TestMergeMatchesRescanning(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	words := []string{"a", "b", "c"}
	tok := &Tokenizer{ranks: map[mergePair]int{}}
	for len(tok.ranks) < 40 {
		a, b := words[r.Intn(len(words))], words[r.Intn(len(words))]
		if _, ok := tok.ranks[mergePair{a, b}]; !ok {
			tok.ranks[mergePair{a, b}] = len(tok.ranks)
			words = append(words, a+b)
		}
	}
	for range 3000 {
		symbols := make([]string, r.Intn(40))
		for i := range symbols {
			symbols[i] = words[r.Intn(3)]
		}
		want := slowMerge(tok.ranks, slices.Clone(symbols))
		if got := tok.merge(slices.Clone(symbols)); !slices.Equal(got, want) {
			t.Fatalf("%q: got %q, want %q", symbols, got, want)
		}
	}
}
