package tokenizer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// Config configures the verified tokenizer asset cache/service.
type Config struct {
	CacheDir  string
	HTTP      *http.Client
	AllowHost func(host string) bool
	// MirrorBase is the project mirror. When set, every asset is tried first
	// at <MirrorBase>/m/<sha256>, then at its manifest sources.
	MirrorBase string
}

// Service fetches/caches signed tokenizer assets and caches parsed tokenizers
// by manifest digest. Prompts/replies are never stored or logged.
type Service struct {
	dir       string
	http      *http.Client
	allowHost func(string) bool
	mirror    string
	mu        sync.Mutex
	parsed    map[string]*Tokenizer
}

func defaultAllowHost(host string) bool {
	host = strings.ToLower(host)
	return host == "huggingface.co" || (strings.HasSuffix(host, ".hf.co") && len(host) > len(".hf.co"))
}

// NewService creates a tokenizer asset service. CacheDir is created lazily
// with 0700 permissions; cached assets are regular 0600 files named by hash.
func NewService(cfg Config) (*Service, error) {
	if strings.TrimSpace(cfg.CacheDir) == "" {
		return nil, errors.New("tokenizer: cache directory required")
	}
	allow := cfg.AllowHost
	if allow == nil {
		allow = defaultAllowHost
	}
	mirror := strings.TrimRight(strings.TrimSpace(cfg.MirrorBase), "/")
	if mirror != "" {
		u, err := url.Parse(mirror)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("tokenizer: mirror base must be an https URL")
		}
		mirrorHost, base := strings.ToLower(u.Hostname()), allow
		allow = func(h string) bool { return strings.EqualFold(h, mirrorHost) || base(h) }
	}
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Service{
		dir:       cfg.CacheDir,
		http:      hc,
		allowHost: allow,
		mirror:    mirror,
		parsed:    map[string]*Tokenizer{},
	}, nil
}

// CachePath returns the content-addressed cache path for a verified asset.
func (s *Service) CachePath(sha256Hex string) string {
	return filepath.Join(s.dir, sha256Hex)
}

func (s *Service) findCached(f manifest.File) ([]byte, bool, error) {
	path := s.CachePath(f.SHA256)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(f.Size) {
		return nil, false, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != f.SHA256 {
		return nil, false, nil
	}
	return raw, true, nil
}

func (s *Service) sourceAllowed(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	return s.allowHost(strings.ToLower(u.Hostname()))
}

// sourcesFor lists where to fetch f, the project mirror first.
func (s *Service) sourcesFor(f manifest.File) []string {
	if s.mirror == "" {
		return f.Sources
	}
	first := s.mirror + "/m/" + f.SHA256
	out := []string{first}
	for _, src := range f.Sources {
		if src != first {
			out = append(out, src)
		}
	}
	return out
}

func (s *Service) fetchAsset(ctx context.Context, f manifest.File) ([]byte, error) {
	if raw, ok, err := s.findCached(f); err == nil && ok {
		return raw, nil
	}
	if f.Size > manifest.MaxTokenizerAssetBytes {
		return nil, ErrAssetUnavailable
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, ErrAssetUnavailable
	}
	_ = os.Chmod(s.dir, 0o700)
	client := *s.http
	prevRedirect := s.http.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return ErrAssetUnavailable
		}
		if !s.sourceAllowed(req.URL.String()) {
			return ErrAssetUnavailable
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}
	for _, source := range s.sourcesFor(f) {
		if !s.sourceAllowed(source) {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(f.Size)+1))
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || uint64(len(raw)) != f.Size {
			continue
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			continue
		}
		tmp, err := os.CreateTemp(s.dir, ".tok-*")
		if err != nil {
			return nil, ErrAssetUnavailable
		}
		name := tmp.Name()
		cleanup := func() {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
		if err := securefile.Restrict(name); err != nil {
			cleanup()
			return nil, ErrAssetUnavailable
		}
		if _, err := tmp.Write(raw); err != nil {
			cleanup()
			return nil, ErrAssetUnavailable
		}
		if err := tmp.Sync(); err != nil {
			cleanup()
			return nil, ErrAssetUnavailable
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(name)
			return nil, ErrAssetUnavailable
		}
		if err := os.Rename(name, s.CachePath(f.SHA256)); err != nil {
			_ = os.Remove(name)
			return nil, ErrAssetUnavailable
		}
		_ = securefile.Restrict(s.CachePath(f.SHA256))
		return raw, nil
	}
	return nil, fmt.Errorf("%w: no allowed source succeeded", ErrAssetUnavailable)
}

func (s *Service) load(ctx context.Context, m *manifest.Manifest) (*Tokenizer, error) {
	if m == nil || m.Tokenizer == nil {
		return nil, ErrInvalidFormat
	}
	if err := manifest.Validate(m); err != nil {
		return nil, ErrInvalidFormat
	}
	keyRaw, err := manifest.CanonicalJSON(m.Tokenizer)
	if err != nil {
		return nil, ErrInvalidFormat
	}
	keySum := sha256.Sum256(keyRaw)
	key := hex.EncodeToString(keySum[:])
	s.mu.Lock()
	if tok := s.parsed[key]; tok != nil {
		s.mu.Unlock()
		return tok, nil
	}
	s.mu.Unlock()
	files := make(map[string][]byte, len(m.Tokenizer.Files))
	for _, f := range m.Tokenizer.Files {
		raw, err := s.fetchAsset(ctx, f)
		if err != nil {
			return nil, ErrAssetUnavailable
		}
		files[f.Path] = raw
	}
	tok, err := Parse(m.Tokenizer, files)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if existing := s.parsed[key]; existing != nil {
		tok = existing
	} else {
		s.parsed[key] = tok
	}
	s.mu.Unlock()
	return tok, nil
}

// Encode tokenizes text using verified signed-manifest tokenizer assets.
func (s *Service) Encode(ctx context.Context, m manifest.Manifest, text string) ([]uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tok, err := s.load(ctx, &m)
	if err != nil {
		return nil, err
	}
	return tok.Encode(text)
}

// EncodeChat renders the signed manifest chat template with messages and
// tokenizes the result locally. Prompt text stays in memory only.
func (s *Service) EncodeChat(ctx context.Context, m manifest.Manifest, messages []ChatMessage, opts ChatOptions) ([]uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tok, err := s.load(ctx, &m)
	if err != nil {
		return nil, err
	}
	text, err := tok.ApplyChatTemplate(messages, opts)
	if err != nil {
		return nil, err
	}
	return tok.Encode(text)
}

// Decode detokenizes output token IDs using verified signed-manifest assets.
func (s *Service) Decode(ctx context.Context, m manifest.Manifest, tokens []uint64) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tok, err := s.load(ctx, &m)
	if err != nil {
		return "", err
	}
	return tok.Decode(tokens)
}
