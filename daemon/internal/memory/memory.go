// Package memory keeps the short facts a user wants Local chats to know, one
// Markdown file per memory in a private folder the user can also edit with any
// text editor. Nothing here is sent anywhere or logged.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxChars is the longest memory a chat uses.
	MaxChars = 500
	// MaxCount is the most memories the folder may hold.
	MaxCount = 500
	// PickChars is the most memory text added to one message.
	PickChars = 1500
	// maxFileBytes bounds what is read of a file edited outside the app.
	maxFileBytes = 16 << 10
	// ChatChars is the most memory text added to one conversation.
	ChatChars = 2 * PickChars
	// laterCount is how many of the best fits a later message may add to a
	// conversation. The first message fills PickChars instead: a small embedding
	// model orders memories well, but not well enough to send only a few.
	laterCount = 12
)

var (
	ErrNotFound = errors.New("memory not found")
	ErrInvalid  = fmt.Errorf("a memory must be 1 to %d characters of text", MaxChars)
	ErrFull     = fmt.Errorf("there are already %d memories; delete some first", MaxCount)
	ErrOff      = errors.New("memory is turned off")
)

// Memory is one file. A file longer than MaxChars is listed but not used.
type Memory struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	TooLong bool   `json:"tooLong,omitempty"`
	changed time.Time
}

// Embedder turns texts into vectors on this device. query marks the user's
// question; the other texts are memories.
type Embedder func(ctx context.Context, query bool, texts []string) ([][]float32, error)

// Store is the memory folder and its on/off choice.
type Store struct {
	dir      string
	settings string
	mu       sync.Mutex
	vectors  map[string][]float32 // by memory text; never written to disk
}

// Open uses <stateDir>/memory, which is made when the first memory is saved.
func Open(stateDir string) *Store {
	return &Store{dir: filepath.Join(stateDir, "memory"),
		settings: filepath.Join(stateDir, "memory.json"), vectors: map[string][]float32{}}
}

// Dir is the folder that holds the files.
func (s *Store) Dir() string { return s.dir }

// Enabled reports the user's choice; memory is off until they turn it on.
func (s *Store) Enabled() bool {
	b, err := os.ReadFile(s.settings)
	if err != nil {
		return false
	}
	var v struct {
		Enabled bool `json:"enabled"`
	}
	return json.Unmarshal(b, &v) == nil && v.Enabled
}

// SetEnabled saves the user's choice. The files stay when it is turned off.
func (s *Store) SetEnabled(on bool) error {
	b, err := json.Marshal(map[string]bool{"enabled": on})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writePrivate(s.settings, b)
}

// List returns the memories, newest first.
func (s *Store) List() ([]Memory, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return []Memory{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Memory{}
	for _, e := range entries {
		if len(out) >= MaxCount {
			break
		}
		if !e.Type().IsRegular() || !validID(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		text, long, err := readText(filepath.Join(s.dir, e.Name()))
		if err != nil || text == "" {
			continue
		}
		out = append(out, Memory{ID: e.Name(), Text: text, TooLong: long, changed: info.ModTime()})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].changed.After(out[j].changed) })
	return out, nil
}

// Add saves a new memory. A memory with the same text is returned as it is.
func (s *Store) Add(text string) (Memory, error) {
	text, err := cleanText(text)
	if err != nil {
		return Memory{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.List()
	if err != nil {
		return Memory{}, err
	}
	for _, m := range all {
		if strings.EqualFold(m.Text, text) {
			return m, nil
		}
	}
	if len(all) >= MaxCount {
		return Memory{}, ErrFull
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return Memory{}, err
	}
	base := slug(text)
	for i := 1; i <= 2*MaxCount; i++ {
		id := base + ".md"
		if i > 1 {
			id = fmt.Sprintf("%s-%d.md", base, i)
		}
		f, err := os.OpenFile(filepath.Join(s.dir, id), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return Memory{}, err
		}
		_, werr := f.WriteString(text + "\n")
		if err := errors.Join(werr, f.Close()); err != nil {
			_ = os.Remove(f.Name())
			return Memory{}, err
		}
		return Memory{ID: id, Text: text}, nil
	}
	return Memory{}, errors.New("no free file name for the memory")
}

// Update replaces a memory's text and keeps its file name.
func (s *Store) Update(id, text string) (Memory, error) {
	text, err := cleanText(text)
	if err != nil {
		return Memory{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.path(id)
	if err != nil {
		return Memory{}, err
	}
	if err := writePrivate(path, []byte(text+"\n")); err != nil {
		return Memory{}, err
	}
	return Memory{ID: id, Text: text}, nil
}

// Delete removes a memory's file.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.path(id)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// path finds an existing memory file. Links are refused, so an id never
// reaches a file outside the folder.
func (s *Store) path(id string) (string, error) {
	if !validID(id) {
		return "", ErrNotFound
	}
	path := filepath.Join(s.dir, id)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", ErrNotFound
	}
	return path, nil
}

// Pick returns the memories to add to a message. When they all fit in
// PickChars it returns all of them, except any in skip, which the conversation
// already holds. Otherwise it returns the closest to the message: by meaning with embed, or, when embed is
// nil or fails, those that share words with it and then the newest.
func (s *Store) Pick(ctx context.Context, message string, skip []string, embed Embedder) ([]Memory, error) {
	if !s.Enabled() {
		return nil, ErrOff
	}
	all, err := s.List()
	if err != nil {
		return nil, err
	}
	skipped, held := map[string]bool{}, 0
	for _, t := range skip {
		skipped[t] = true
		held += utf8.RuneCountInString(t)
	}
	total, usable := 0, all[:0]
	for _, m := range all {
		if m.TooLong {
			continue
		}
		total += utf8.RuneCountInString(m.Text)
		usable = append(usable, m)
	}
	ranked := usable
	if total > PickChars {
		ranked = nil
		if embed != nil {
			ranked, err = s.byMeaning(ctx, message, usable, embed)
		}
		if embed == nil || err != nil {
			ranked = byWords(message, usable)
		}
		if len(skip) > 0 {
			ranked = ranked[:min(len(ranked), laterCount)]
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	out, left := []Memory{}, PickChars
	for _, m := range ranked {
		n := utf8.RuneCountInString(m.Text)
		if n > left {
			break
		}
		left -= n
		if !skipped[m.Text] && held+n <= ChatChars {
			held += n
			out = append(out, m)
		}
	}
	return out, nil
}

type scored struct {
	m     Memory
	score float64
}

func best(list []scored) []Memory {
	sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
	out := make([]Memory, len(list))
	for i, x := range list {
		out[i] = x.m
	}
	return out
}

func (s *Store) byMeaning(ctx context.Context, message string, all []Memory, embed Embedder) ([]Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep, missing := map[string][]float32{}, []string{}
	for _, m := range all {
		if v, ok := s.vectors[m.Text]; ok {
			keep[m.Text] = v
		} else {
			missing = append(missing, m.Text)
		}
	}
	if len(missing) > 0 {
		vecs, err := embed(ctx, false, missing)
		if err != nil {
			return nil, err
		}
		if len(vecs) != len(missing) {
			return nil, errors.New("memory: wrong number of vectors")
		}
		for i, t := range missing {
			keep[t] = vecs[i]
		}
	}
	s.vectors = keep // drops the vectors of deleted memories
	q, err := embed(ctx, true, []string{message})
	if err != nil {
		return nil, err
	}
	if len(q) != 1 {
		return nil, errors.New("memory: wrong number of vectors")
	}
	var list []scored
	for _, m := range all {
		list = append(list, scored{m, cosine(q[0], keep[m.Text])})
	}
	return best(list), nil
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot, na, nb = dot+x*y, na+x*x, nb+y*y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// byWords ranks memories by the words they share with the message, and keeps
// the order of the rest. A word in few memories counts for more.
func byWords(message string, all []Memory) []Memory {
	count, sets := map[string]int{}, make([]map[string]bool, len(all))
	for i, m := range all {
		sets[i] = words(m.Text)
		for w := range sets[i] {
			count[w]++
		}
	}
	asked := words(message)
	var list []scored
	for i, m := range all {
		score := 0.0
		for w := range asked {
			// A word in over a fifth of the memories says little about any.
			if sets[i][w] && count[w]*5 <= len(all) {
				score += math.Log(float64(1+len(all)) / float64(count[w]))
			}
		}
		list = append(list, scored{m, score})
	}
	return best(list)
}

func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if utf8.RuneCountInString(w) > 1 {
			out[w] = true
		}
	}
	return out
}

func cleanText(s string) (string, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) || utf8.RuneCountInString(s) > MaxChars {
		return "", ErrInvalid
	}
	return s, nil
}

// readText returns a file's text without the properties block some note
// editors put first.
func readText(path string) (text string, long bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes))
	if err != nil {
		return "", false, err
	}
	text = strings.TrimPrefix(strings.ToValidUTF8(string(b), ""), "\ufeff")
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\x00", "")
	if rest, ok := strings.CutPrefix(text, "---\n"); ok {
		if _, body, ok := strings.Cut(rest, "\n---\n"); ok {
			text = body
		}
	}
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > MaxChars {
		return string(r[:MaxChars]), true, nil
	}
	return text, false, nil
}

// validID accepts only a plain Markdown file name in the folder itself.
func validID(id string) bool {
	return len(id) <= 255 && utf8.ValidString(id) && strings.HasSuffix(id, ".md") &&
		!strings.HasPrefix(id, ".") && !strings.ContainsAny(id, "/\\:\x00") && filepath.Base(id) == id
}

// slug names a file after the memory's first words.
func slug(text string) string {
	parts := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	r := []rune(strings.Join(parts[:min(len(parts), 6)], "-"))
	name := strings.Trim(string(r[:min(len(r), 40)]), "-")
	if len(name) < 5 { // also keeps clear of Windows device names such as "con"
		name = strings.Trim("memory-"+name, "-")
	}
	return name
}

func writePrivate(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}
