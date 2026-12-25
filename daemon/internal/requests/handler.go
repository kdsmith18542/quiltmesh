package requests

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/clientaddr"
)

const (
	defaultMaxBodyBytes = 64 << 10
	defaultPageLimit    = 50
	maxPageLimit        = 100
)

type Config struct {
	Store      *Store
	AdminToken string
	Now        func() time.Time
	// HMACKey is optional; production uses a per-process random key.
	HMACKey      []byte
	MaxBodyBytes int64
	// TrustProxy takes client addresses from X-Forwarded-For; only behind a
	// proxy that sets it.
	TrustProxy bool
}

type Server struct {
	store      *Store
	adminToken string
	now        func() time.Time
	limiter    *anonymousLimiter
	maxBody    int64
	trustProxy bool
}

func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("requests: missing store")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	lim, err := newLimiter(cfg.HMACKey)
	if err != nil {
		return nil, err
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}
	return &Server{
		store:      cfg.Store,
		adminToken: cfg.AdminToken,
		now:        now,
		limiter:    lim,
		maxBody:    maxBody,
		trustProxy: cfg.TrustProxy,
	}, nil
}

// ForgetPastDays drops rate-limit counts from days that have ended. Writes do
// this too; call it regularly so that a quiet server forgets as well.
func (s *Server) ForgetPastDays() { s.limiter.forgetPastDays(s.now()) }

func (s *Server) clientFor(r *http.Request, bucket string) (client, error) {
	return s.limiter.clientFor(bucket, clientaddr.FromRequest(r, s.trustProxy).Key)
}

type voteInput struct {
	Bucket string `json:"bucket"`
}

type reportInput struct {
	Bucket  string `json:"bucket"`
	Reason  string `json:"reason"`
	Note    string `json:"note,omitempty"`
	Contact string `json:"contact,omitempty"`
}

type answerReportInput = AnswerReportInput

type errorResponse struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		writeError(w, http.StatusUnsupportedMediaType, "content type must be application/json")
		return false
	}
	media, _, err := mime.ParseMediaType(ct)
	if err != nil || media != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "content type must be application/json")
		return false
	}
	return true
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, max int64, dst any) error {
	body := http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errTooLarge
		}
		return errors.New("invalid JSON body")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errTooLarge
		}
		return errors.New("invalid JSON body")
	}
	return nil
}

var errTooLarge = errors.New("request body too large")

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /v0/stats", s.handleStats)
	mux.HandleFunc("GET /v0/requests", s.handleList)
	mux.HandleFunc("POST /v0/requests", s.handleCreate)
	mux.HandleFunc("GET /v0/requests/{id}", s.handleGet)
	mux.HandleFunc("POST /v0/requests/{id}/vote", s.handleVote)
	mux.HandleFunc("POST /v0/requests/{id}/report", s.handleReport)
	mux.HandleFunc("POST /v0/answers/report", s.handleAnswerReport)
	mux.HandleFunc("PATCH /v0/requests/{id}", s.handlePatch)
	mux.HandleFunc("GET /v0/admin/reports", s.handleAdminReports)
	mux.HandleFunc("POST /v0/admin/tombstone", s.handleAdminTombstone)
	if s.adminToken != "" {
		mux.HandleFunc("GET /admin", s.handleConsoleHTML)
		mux.HandleFunc("GET /admin/console.js", s.handleConsoleJS)
		mux.HandleFunc("GET /admin/console.css", s.handleConsoleCSS)
	}
	return mux
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	all := s.store.List()
	byStatus := map[string]int{}
	for _, req := range all {
		byStatus[req.Status]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requests": len(all),
		"byStatus": byStatus,
		"reports":  len(s.store.Reports()),
	})
}

type listResponse struct {
	Requests   []Request `json:"requests"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

func encodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeCursor(raw string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, errors.New("invalid cursor")
	}
	n, err := strconv.Atoi(string(b))
	if err != nil || n < 0 {
		return 0, errors.New("invalid cursor")
	}
	return n, nil
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !validStatus(status) {
		writeError(w, http.StatusBadRequest, "invalid status filter")
		return
	}
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))
	if len(search) > 200 {
		writeError(w, http.StatusBadRequest, "search query too long")
		return
	}
	limit := defaultPageLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxPageLimit {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = n
	}
	sortBy := q.Get("sort")
	if sortBy != "" && sortBy != "votes" && sortBy != "recent" {
		writeError(w, http.StatusBadRequest, "sort must be votes or recent")
		return
	}
	offset := 0
	if raw := q.Get("cursor"); raw != "" {
		n, err := decodeCursor(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		offset = n
	}
	all := s.store.List()
	filtered := make([]Request, 0, len(all))
	for _, req := range all {
		if status != "" && req.Status != status {
			continue
		}
		if search != "" {
			hay := strings.ToLower(strings.Join([]string{
				req.ModelName, req.Upstream.Host, req.Upstream.Repo, req.Upstream.File,
				req.Upstream.URL, req.License.SPDX,
			}, " "))
			if !strings.Contains(hay, search) {
				continue
			}
		}
		filtered = append(filtered, req)
	}
	if sortBy == "votes" {
		sort.SliceStable(filtered, func(i, j int) bool {
			if filtered[i].Votes != filtered[j].Votes {
				return filtered[i].Votes > filtered[j].Votes
			}
			if !filtered[i].CreatedAt.Equal(filtered[j].CreatedAt) {
				return filtered[i].CreatedAt.After(filtered[j].CreatedAt)
			}
			return filtered[i].ID < filtered[j].ID
		})
	} else {
		sort.SliceStable(filtered, func(i, j int) bool {
			if !filtered[i].UpdatedAt.Equal(filtered[j].UpdatedAt) {
				return filtered[i].UpdatedAt.After(filtered[j].UpdatedAt)
			}
			return filtered[i].ID > filtered[j].ID
		})
	}
	if offset > len(filtered) {
		offset = len(filtered)
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	page := filtered[offset:end]
	if page == nil {
		page = []Request{}
	}
	resp := listResponse{Requests: page}
	if end < len(filtered) {
		resp.NextCursor = encodeCursor(end)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	req, ok := s.store.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "request not found")
		return
	}
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var in CreateInput
	if err := decodeJSONBody(w, r, s.maxBody, &in); err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Validate all fields before consuming a rate bucket or writing state.
	if _, err := normalizeCreate(in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	from, err := s.clientFor(r, in.Bucket)
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing or invalid anonymous bucket")
		return
	}
	now := s.now().UTC()
	if !s.limiter.allowCreate(from, now) {
		writeError(w, http.StatusTooManyRequests, "anonymous request rate limit exceeded")
		return
	}
	req, created, err := s.store.Create(in, now)
	if err != nil {
		if errors.Is(err, ErrFull) {
			writeError(w, http.StatusServiceUnavailable, "the board is full; please try again later")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not save request")
		return
	}
	if created {
		writeJSON(w, http.StatusCreated, req)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) handleVote(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.store.Get(id); !ok {
		writeError(w, http.StatusNotFound, "request not found")
		return
	}
	var in voteInput
	if err := decodeJSONBody(w, r, s.maxBody, &in); err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	from, err := s.clientFor(r, in.Bucket)
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing or invalid anonymous bucket")
		return
	}
	now := s.now().UTC()
	allowed, already := s.limiter.claimVote(from, id, now)
	if already {
		writeError(w, http.StatusConflict, "already voted with this anonymous bucket")
		return
	}
	if !allowed {
		writeError(w, http.StatusTooManyRequests, "anonymous vote rate limit exceeded")
		return
	}
	votes, err := s.store.AddVote(id)
	if err != nil {
		s.limiter.releaseVote(from, id)
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "request not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not save vote")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "votes": votes})
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.store.Get(id); !ok {
		writeError(w, http.StatusNotFound, "request not found")
		return
	}
	var in reportInput
	if err := decodeJSONBody(w, r, s.maxBody, &in); err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	reason, err := cleanText(in.Reason, 200, false)
	if err != nil || reason == "" {
		writeError(w, http.StatusBadRequest, "reason is required (max 200 characters)")
		return
	}
	note, err := cleanText(in.Note, 1000, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "note exceeds 1000 characters")
		return
	}
	contact, err := cleanText(in.Contact, 200, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "contact exceeds 200 characters")
		return
	}
	from, err := s.clientFor(r, in.Bucket)
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing or invalid anonymous bucket")
		return
	}
	now := s.now().UTC()
	if !s.limiter.allowReport(from, now) {
		writeError(w, http.StatusTooManyRequests, "anonymous report rate limit exceeded")
		return
	}
	if _, err := s.store.AddReport(id, reason, note, contact, now); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "request not found")
			return
		}
		if errors.Is(err, ErrFull) {
			writeError(w, http.StatusServiceUnavailable, "the board is full; please try again later")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not save report")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func (s *Server) handleAnswerReport(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var in answerReportInput
	if err := decodeJSONBody(w, r, s.maxBody, &in); err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	model := strings.TrimSpace(in.Model)
	if model == "" || !modelIDRE.MatchString(model) {
		writeError(w, http.StatusBadRequest, "model is required (max 100 characters)")
		return
	}
	reason, err := cleanText(in.Reason, 200, false)
	if err != nil || reason == "" {
		writeError(w, http.StatusBadRequest, "reason is required (max 200 characters)")
		return
	}
	note, err := cleanText(in.Note, 1000, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "note exceeds 1000 characters")
		return
	}
	contact, err := cleanText(in.Contact, 200, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "contact exceeds 200 characters")
		return
	}
	from, err := s.clientFor(r, in.Bucket)
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing or invalid anonymous bucket")
		return
	}
	now := s.now().UTC()
	if !s.limiter.allowReport(from, now) {
		writeError(w, http.StatusTooManyRequests, "anonymous report rate limit exceeded")
		return
	}
	if _, err := s.store.AddAnswerReport(model, reason, note, contact, now); err != nil {
		if errors.Is(err, ErrFull) {
			writeError(w, http.StatusServiceUnavailable, "the board is full; please try again later")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not save report")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func (s *Server) authorizedAdmin(r *http.Request) (ok bool, enabled bool) {
	if s.adminToken == "" {
		return false, false
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return false, true
	}
	tok := strings.TrimPrefix(auth, "Bearer ")
	return subtle.ConstantTimeCompare([]byte(tok), []byte(s.adminToken)) == 1, true
}

func (s *Server) handlePatch(w http.ResponseWriter, r *http.Request) {
	ok, enabled := s.authorizedAdmin(r)
	if !enabled {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var p AdminPatch
	if err := decodeJSONBody(w, r, s.maxBody, &p); err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.Status == nil && p.StatusNote == nil && p.DuplicateOf == nil && p.Manifests == nil {
		writeError(w, http.StatusBadRequest, "no fields to update")
		return
	}
	req, err := s.store.Patch(r.PathValue("id"), p, s.now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, "request not found")
		case errors.Is(err, ErrAcceptedNeedsManifest):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) handleAdminReports(w http.ResponseWriter, r *http.Request) {
	ok, enabled := s.authorizedAdmin(r)
	if !enabled {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	reports := s.store.Reports()
	if reports == nil {
		reports = []Report{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": reports})
}

func (s *Server) handleAdminTombstone(w http.ResponseWriter, r *http.Request) {
	ok, enabled := s.authorizedAdmin(r)
	if !enabled {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var in struct {
		Manifest string `json:"manifest"`
		Note     string `json:"note,omitempty"`
	}
	if err := decodeJSONBody(w, r, s.maxBody, &in); err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := s.store.TombstoneManifest(in.Manifest, in.Note, s.now())
	if err != nil {
		if errors.Is(err, ErrManifestNotLinked) {
			writeError(w, http.StatusNotFound, "no accepted request links that manifest")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": updated})
}

func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
