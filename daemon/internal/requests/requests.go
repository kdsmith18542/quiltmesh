// Package requests implements the metadata-only Model requests/vote service
// described in 10-model-catalogue-and-requests.md (06 #39).
//
// It stores public request metadata and aggregate vote counts only. It never
// accepts model weights or file uploads, never requires an account, and never
// stores voter identity, device keys or IP addresses.
package requests

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	StatusOpen        = "open"
	StatusDuplicate   = "duplicate"
	StatusUnderReview = "under_review"
	StatusAccepted    = "accepted"
	StatusDeclined    = "declined"
	StatusBlocked     = "blocked"
	StatusTombstoned  = "tombstoned"
	StatusWithdrawn   = "withdrawn"
)

// Model classes for catalogue buckets (06 #44). Empty means chat.
const (
	ClassChat      = "chat"
	ClassEmbedding = "embedding"
)

var validStatuses = map[string]bool{
	StatusOpen:        true,
	StatusDuplicate:   true,
	StatusUnderReview: true,
	StatusAccepted:    true,
	StatusDeclined:    true,
	StatusBlocked:     true,
	StatusTombstoned:  true,
	StatusWithdrawn:   true,
}

// Upstream identifies the proposed upstream model without accepting files.
type Upstream struct {
	Host   string `json:"host"`
	Repo   string `json:"repo,omitempty"`
	Commit string `json:"commit,omitempty"`
	File   string `json:"file,omitempty"`
	URL    string `json:"url,omitempty"`
}

type License struct {
	SPDX        string `json:"spdx"`
	EvidenceURL string `json:"evidenceUrl,omitempty"`
}

// ManifestRef links an accepted request to a signed manifest digest. The
// request service never creates, publishes or serves model manifests/files;
// maintainers validate and sign them out of band before linking them here.
type ManifestRef struct {
	Manifest string   `json:"manifest"`
	Variants []string `json:"variants,omitempty"`
}

// Request is the public request record. Everything in this struct is safe to
// return publicly: there are no voter, device, IP or bucket fields.
type Request struct {
	ID             string        `json:"id"`
	ModelName      string        `json:"modelName"`
	Class          string        `json:"class,omitempty"`
	Upstream       Upstream      `json:"upstream"`
	License        License       `json:"license"`
	WantedVariants []string      `json:"wantedVariants"`
	Notes          string        `json:"notes"`
	Status         string        `json:"status"`
	StatusNote     string        `json:"statusNote"`
	DuplicateOf    string        `json:"duplicateOf,omitempty"`
	Manifests      []ManifestRef `json:"manifests,omitempty"`
	CreatedAt      time.Time     `json:"createdAt"`
	UpdatedAt      time.Time     `json:"updatedAt"`
	Votes          int           `json:"votes"`
}

// CreateInput is the metadata-only POST /v0/requests body. Bucket is an
// anonymous client-generated rate bucket; it is hashed in memory for dedupe
// and never stored or returned.
type CreateInput struct {
	Bucket         string   `json:"bucket"`
	ModelName      string   `json:"modelName"`
	Class          string   `json:"class,omitempty"`
	Upstream       Upstream `json:"upstream"`
	License        License  `json:"license"`
	WantedVariants []string `json:"wantedVariants"`
	Notes          string   `json:"notes"`
}

// AdminPatch is the maintainer PATCH body. Nil fields are left unchanged.
type AdminPatch struct {
	Status      *string        `json:"status,omitempty"`
	StatusNote  *string        `json:"statusNote,omitempty"`
	DuplicateOf *string        `json:"duplicateOf,omitempty"`
	Manifests   *[]ManifestRef `json:"manifests,omitempty"`
}

const (
	ReportKindRequest = "request"
	ReportKindAnswer  = "answer"
)

// Report is a private abuse/moderation report stored for maintainers only.
// Request reports carry RequestID; Shared mode answer reports carry Model
// instead and never prompt or reply content.
type Report struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind,omitempty"`
	RequestID string    `json:"requestId,omitempty"`
	Model     string    `json:"model,omitempty"`
	Reason    string    `json:"reason"`
	Note      string    `json:"note,omitempty"`
	Contact   string    `json:"contact,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// AnswerReportInput is the metadata-only POST /v0/answers/report body. The
// optional note is user-supplied; prompt and reply content are not fields.
type AnswerReportInput struct {
	Bucket  string `json:"bucket"`
	Model   string `json:"model"`
	Reason  string `json:"reason"`
	Note    string `json:"note,omitempty"`
	Contact string `json:"contact,omitempty"`
}

var (
	spdxRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+-]{0,79}$`)
	variantRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	hostRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	repoSegRE  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	commitRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{3,127}$`)
	manifestRE = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	modelIDRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
)

func cloneRequest(r Request) Request {
	out := r
	out.WantedVariants = append([]string(nil), r.WantedVariants...)
	if out.WantedVariants == nil {
		out.WantedVariants = []string{}
	}
	if r.Manifests != nil {
		out.Manifests = make([]ManifestRef, len(r.Manifests))
		for i, m := range r.Manifests {
			out.Manifests[i] = ManifestRef{
				Manifest: m.Manifest,
				Variants: append([]string(nil), m.Variants...),
			}
		}
	}
	return out
}

// cleanText strips control characters, normalizes line endings and bounds the
// text to max runes. It returns an error for invalid UTF-8.
func cleanText(raw string, max int, multiline bool) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("invalid utf-8")
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r == '\n' && multiline:
			b.WriteRune('\n')
		case r == '\t' && multiline:
			b.WriteRune('\t')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if !multiline {
		out = strings.Join(strings.Fields(out), " ")
	}
	if utf8.RuneCountInString(out) > max {
		return "", fmt.Errorf("text exceeds %d characters", max)
	}
	return out, nil
}

func normalizeHost(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" {
		return "", errors.New("missing upstream host")
	}
	if len(h) > 253 {
		return "", errors.New("upstream host too long")
	}
	if strings.Contains(h, ":") || net.ParseIP(h) != nil {
		return "", errors.New("upstream host must be a public hostname")
	}
	if !hostRE.MatchString(h) {
		return "", errors.New("invalid upstream host")
	}
	if h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".home.arpa") {
		return "", errors.New("upstream host must be a public hostname")
	}
	return h, nil
}

func normalizeHTTPSURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", "", errors.New("invalid upstream url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", "", errors.New("url must be an absolute https URL without credentials")
	}
	if u.RawQuery != "" {
		// Query strings are common on resolve links; keep them, but size bound.
		if len(u.RawQuery) > 512 {
			return "", "", errors.New("url query too long")
		}
	}
	if u.Fragment != "" {
		u.Fragment = ""
	}
	if u.Port() != "" && u.Port() != "443" {
		return "", "", errors.New("url must use the default https port")
	}
	host, err := normalizeHost(u.Hostname())
	if err != nil {
		return "", "", err
	}
	u.Host = host
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), host, nil
}

func normalizeRepo(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > 200 {
		return "", errors.New("upstream repo too long")
	}
	if strings.ContainsAny(raw, `\<>:"|?*#`) {
		return "", errors.New("invalid upstream repo")
	}
	raw = strings.Trim(raw, "/")
	if raw == "" {
		return "", errors.New("invalid upstream repo")
	}
	parts := strings.Split(raw, "/")
	if len(parts) > 4 {
		return "", errors.New("invalid upstream repo")
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || !repoSegRE.MatchString(p) {
			return "", errors.New("invalid upstream repo")
		}
	}
	if len(parts) == 1 {
		return "", errors.New("upstream repo must be an owner/name path")
	}
	return strings.Join(parts, "/"), nil
}

func normalizeFileName(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !utf8.ValidString(raw) || len(raw) > 256 || strings.ContainsAny(raw, `\<>:"|?*`) || strings.HasPrefix(raw, "/") {
		return "", errors.New("invalid upstream file name")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", errors.New("invalid upstream file name")
		}
	}
	parts := strings.Split(raw, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", errors.New("invalid upstream file name")
		}
	}
	if utf8.RuneCountInString(raw) > 256 {
		return "", errors.New("upstream file name too long")
	}
	return raw, nil
}

func normalizeVariants(raw []string) ([]string, error) {
	if len(raw) > 12 {
		return nil, errors.New("too many wanted variants")
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, v := range raw {
		v, err := cleanText(v, 64, false)
		if err != nil {
			return nil, errors.New("invalid wanted variant")
		}
		if v == "" {
			return nil, errors.New("empty wanted variant")
		}
		if !variantRE.MatchString(v) {
			return nil, errors.New("invalid wanted variant")
		}
		key := strings.ToLower(v)
		if !seen[key] {
			seen[key] = true
			out = append(out, v)
		}
	}
	return out, nil
}

func mergeVariants(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := map[string]bool{}
	for _, list := range [][]string{a, b} {
		for _, v := range list {
			k := strings.ToLower(v)
			if !seen[k] {
				seen[k] = true
				out = append(out, v)
			}
		}
	}
	return out
}

func validateManifestRefs(refs []ManifestRef) ([]ManifestRef, error) {
	if len(refs) > 16 {
		return nil, errors.New("too many linked manifests")
	}
	out := make([]ManifestRef, 0, len(refs))
	seen := map[string]bool{}
	for _, ref := range refs {
		digest := strings.TrimSpace(ref.Manifest)
		if !manifestRE.MatchString(digest) {
			return nil, errors.New("linked manifest must be a man:<64 hex> digest")
		}
		if seen[digest] {
			continue
		}
		seen[digest] = true
		variants, err := normalizeVariants(ref.Variants)
		if err != nil {
			return nil, err
		}
		if len(variants) == 0 {
			variants = nil
		}
		out = append(out, ManifestRef{Manifest: digest, Variants: variants})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// normalizeCreate validates and normalizes a create input into a public
// open request (without ID/timestamps/votes).
func normalizeCreate(in CreateInput) (Request, error) {
	var req Request
	name, err := cleanText(in.ModelName, 200, false)
	if err != nil || name == "" {
		return req, errors.New("modelName is required (max 200 characters)")
	}
	req.ModelName = name
	switch strings.TrimSpace(in.Class) {
	case "", ClassChat:
		req.Class = ClassChat
	case ClassEmbedding:
		req.Class = ClassEmbedding
	default:
		return req, fmt.Errorf("class must be %q or %q", ClassChat, ClassEmbedding)
	}

	up := Upstream{
		Host:   strings.TrimSpace(in.Upstream.Host),
		Repo:   strings.TrimSpace(in.Upstream.Repo),
		Commit: strings.TrimSpace(in.Upstream.Commit),
		File:   strings.TrimSpace(in.Upstream.File),
		URL:    strings.TrimSpace(in.Upstream.URL),
	}
	var urlHost string
	if up.URL != "" {
		norm, host, err := normalizeHTTPSURL(up.URL)
		if err != nil {
			return req, fmt.Errorf("upstream.url: %w", err)
		}
		up.URL = norm
		urlHost = host
	}
	repo, err := normalizeRepo(up.Repo)
	if err != nil {
		return req, fmt.Errorf("upstream.repo: %w", err)
	}
	up.Repo = repo
	if up.Commit != "" {
		if !commitRE.MatchString(up.Commit) {
			return req, errors.New("upstream.commit is invalid")
		}
	}
	file, err := normalizeFileName(up.File)
	if err != nil {
		return req, fmt.Errorf("upstream.file: %w", err)
	}
	up.File = file
	if up.Host == "" {
		if urlHost != "" {
			up.Host = urlHost
		}
	}
	host, err := normalizeHost(up.Host)
	if err != nil {
		return req, fmt.Errorf("upstream.host: %w", err)
	}
	if urlHost != "" && urlHost != host {
		return req, errors.New("upstream.host must match upstream.url host")
	}
	up.Host = host
	if up.Repo == "" && up.URL == "" {
		return req, errors.New("upstream.repo or upstream.url is required")
	}
	req.Upstream = up

	spdx, err := cleanText(in.License.SPDX, 80, false)
	if err != nil || spdx == "" || !spdxRE.MatchString(spdx) {
		return req, errors.New("license.spdx is required and must be a valid SPDX identifier")
	}
	ev := strings.TrimSpace(in.License.EvidenceURL)
	if ev != "" {
		norm, _, err := normalizeHTTPSURL(ev)
		if err != nil {
			return req, fmt.Errorf("license.evidenceUrl: %w", err)
		}
		ev = norm
	}
	req.License = License{SPDX: spdx, EvidenceURL: ev}

	variants, err := normalizeVariants(in.WantedVariants)
	if err != nil {
		return req, err
	}
	req.WantedVariants = variants

	notes, err := cleanText(in.Notes, 2000, true)
	if err != nil || utf8.RuneCountInString(notes) > 2000 {
		return req, errors.New("notes exceeds 2000 characters")
	}
	req.Notes = notes
	req.Status = StatusOpen
	req.Manifests = nil
	return req, nil
}

// dedupeKey normalizes upstream identity, file, variants and license so
// equivalent requests merge into the canonical request (C3).
func dedupeKey(r Request) string {
	var upstreamKey string
	if r.Upstream.Repo != "" {
		repo := r.Upstream.Repo
		if strings.HasSuffix(strings.ToLower(repo), ".git") {
			repo = repo[:len(repo)-4]
		}
		upstreamKey = "repo:" + strings.ToLower(repo)
	} else if r.Upstream.URL != "" {
		u, err := url.Parse(r.Upstream.URL)
		if err == nil {
			u.Host = strings.ToLower(u.Hostname())
			u.RawQuery = ""
			u.Fragment = ""
			upstreamKey = "url:" + strings.ToLower(strings.TrimSuffix(u.String(), "/"))
		} else {
			upstreamKey = "url:" + strings.ToLower(r.Upstream.URL)
		}
	}
	// Wanted variants are merged into one canonical request per upstream
	// model/file/license; clearly different files or licenses remain distinct.
	return strings.Join([]string{
		strings.ToLower(r.Upstream.Host),
		upstreamKey,
		strings.ToLower(r.Upstream.File),
		strings.ToLower(r.License.SPDX),
	}, "|")
}

func validStatus(s string) bool { return validStatuses[s] }
