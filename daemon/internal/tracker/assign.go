package tracker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/clientaddr"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// ChainStageID is the route stage id of a donor that runs a range of layers.
const ChainStageID = "chain"

const (
	chainTTL    = 45 * time.Second // a chain listing without renewal
	busyTTL     = 15 * time.Minute // a donor serving a reply
	promiseTTL  = time.Hour        // an assigned run not announced yet
	askedTTL    = 35 * time.Minute // a donor that only waits for work
	assignRetry = 30 * time.Minute

	maxDonorRecords      = 10000
	reservedDonorRecords = 100 // of those, for verified maintainers
	maxAssignBytes       = 4 << 10
	assignMemoryStep     = 256 << 20
	maxAssignMemory      = 1 << 40
	// AssignDiskStep is what AssignRequest.DiskBytes is a multiple of.
	AssignDiskStep = 1 << 30
	maxAssignDisk  = 1 << 50
)

var assignRuntimeRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// AssignRequest is a donor's signed request for layers to hold.
type AssignRequest struct {
	DonorID     string `json:"donor_id"`
	MemoryBytes uint64 `json:"memory_bytes"` // multiple of 256 MiB
	// DiskBytes is the disk space the donor can give, a multiple of
	// AssignDiskStep. It is set only when a run could need more than that.
	DiskBytes uint64     `json:"disk_bytes,omitempty"`
	Resource  string     `json:"resource"` // "cpu" or "gpu"
	Runtime   string     `json:"runtime"`  // "" when this PC cannot run a stage
	Held      *AssignRun `json:"held,omitempty"`
	TS        int64      `json:"ts"`
	Sig       string     `json:"sig"`
}

// AssignRun is the layers [LayerStart, LayerEnd) of a model.
type AssignRun struct {
	Manifest   string `json:"manifest"`
	LayerStart uint32 `json:"layer_start"`
	LayerEnd   uint32 `json:"layer_end"`
}

// AssignResponse is returned by POST /v0/assign: a run, or the
// chainplan.Reason there is none.
type AssignResponse struct {
	Run          *AssignRun `json:"run,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	RetrySeconds int        `json:"retry_seconds"`
}

type assignPayload struct {
	DonorID     string     `json:"donor_id"`
	MemoryBytes uint64     `json:"memory_bytes"`
	DiskBytes   uint64     `json:"disk_bytes,omitempty"`
	Resource    string     `json:"resource"`
	Runtime     string     `json:"runtime"`
	Held        *AssignRun `json:"held,omitempty"`
	TS          int64      `json:"ts"`
}

func assignSigningBytes(req AssignRequest) ([]byte, error) {
	return manifest.CanonicalJSON(assignPayload{
		DonorID: req.DonorID, MemoryBytes: req.MemoryBytes, DiskBytes: req.DiskBytes, Resource: req.Resource,
		Runtime: req.Runtime, Held: req.Held, TS: req.TS,
	})
}

func validateAssign(req AssignRequest) error {
	if req.Resource != "cpu" && req.Resource != "gpu" {
		return errors.New("invalid assign resource")
	}
	if req.Runtime != "" && !assignRuntimeRE.MatchString(req.Runtime) {
		return errors.New("invalid assign runtime")
	}
	if req.MemoryBytes%assignMemoryStep != 0 || req.MemoryBytes > maxAssignMemory ||
		req.MemoryBytes == 0 && req.Runtime != "" {
		return errors.New("invalid assign memory")
	}
	if req.DiskBytes%AssignDiskStep != 0 || req.DiskBytes > maxAssignDisk {
		return errors.New("invalid assign disk")
	}
	if h := req.Held; h != nil && (!routeManRE.MatchString(h.Manifest) || h.LayerStart >= h.LayerEnd) {
		return errors.New("invalid assign held run")
	}
	return nil
}

// SignAssign fills DonorID/TS/Sig on an assignment request using the donor
// node key.
func SignAssign(req AssignRequest, priv ed25519.PrivateKey, now time.Time) (AssignRequest, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return AssignRequest{}, errors.New("missing donor signing key")
	}
	if err := validateAssign(req); err != nil {
		return AssignRequest{}, err
	}
	req.DonorID = identity.NodeID(priv.Public().(ed25519.PublicKey))
	req.TS = now.UTC().Unix()
	raw, err := assignSigningBytes(req)
	if err != nil {
		return AssignRequest{}, err
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	return req, nil
}

// VerifyAssign checks the bounds, timestamp window and donor node signature
// of an assignment request.
func VerifyAssign(req AssignRequest, now time.Time) error {
	if err := validateAssign(req); err != nil {
		return err
	}
	pub, err := identity.ParseNodeID(req.DonorID)
	if err != nil {
		return errors.New("invalid assign donor id")
	}
	if req.TS == 0 {
		return errors.New("missing assign timestamp")
	}
	skew := now.UTC().Sub(time.Unix(req.TS, 0))
	if skew > maxRouteAnnounceSkew || skew < -maxRouteAnnounceSkew {
		return errors.New("stale assign timestamp")
	}
	sig, err := base64.StdEncoding.DecodeString(req.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("bad assign signature encoding")
	}
	raw, err := assignSigningBytes(req)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, raw, sig) {
		return errors.New("bad assign signature")
	}
	return nil
}

// SetChainModels sets the models whose layers are assigned, in fill order.
func (t *Tracker) SetChainModels(ms []chainplan.Model) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.chainModels = slices.Clone(ms)
}

// enabledChainModels returns the chain models. The slice is never modified.
func (t *Tracker) enabledChainModels() []chainplan.Model {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.chainModels
}

var (
	errUnknownModel = errors.New("not a chain model")
	errBadRun       = errors.New("invalid layer run")
)

// chainRun converts layers from the network to a run of one of models. The
// range is checked before it is converted or used in arithmetic.
func chainRun(models []chainplan.Model, man string, start, end uint32) (chainplan.Run, error) {
	i := slices.IndexFunc(models, func(m chainplan.Model) bool { return m.Manifest == man })
	if i < 0 {
		return chainplan.Run{}, errUnknownModel
	}
	if err := models[i].ValidateRun(uint64(start), uint64(end)); err != nil {
		return chainplan.Run{}, errBadRun
	}
	return chainplan.Run{Manifest: man, Start: int(start), End: int(end)}, nil
}

// checkChainHint refuses a chain hint that does not name part of a chain model.
// Without models only the donor ID is checked.
func checkChainHint(models []chainplan.Model, h RouteHint) error {
	if h.Stage != ChainStageID {
		return nil
	}
	// Donors are held and excluded by ID, so a key may have only one.
	if !canonicalNodeID(h.DonorID) {
		return errors.New("invalid donor id")
	}
	if len(models) == 0 {
		return nil
	}
	_, err := chainRun(models, h.Manifest, h.LayerStart, h.LayerEnd)
	return err
}

// donorRun is a run a donor has had since at.
type donorRun struct {
	run chainplan.Run
	at  time.Time
}

func (r donorRun) live(ttl time.Duration, now time.Time) bool {
	return r.run != (chainplan.Run{}) && now.Sub(r.at) < ttl
}

// donorRecord is what the tracker remembers about a donor besides its
// listings.
type donorRecord struct {
	asked time.Time // last assignment request
	// promise is the last run assigned and not announced since. It stays here
	// after its hour while the donor keeps asking, so that being given the same
	// run again starts no new hour.
	promise        donorRun
	promiseEnded   bool     // the last answer was no run
	busy           donorRun // withdrawn to serve a reply
	busyMaintainer bool
	busyRelay      string
	// The last accepted chain announcement or withdrawal. Announcements are
	// public, so an older or repeated one may come from anyone.
	signedTS  int64
	signedSum [sha256.Size]byte
}

func (r *donorRecord) promised(now time.Time) bool {
	return !r.promiseEnded && r.promise.live(promiseTTL, now)
}

func (r *donorRecord) live(now time.Time) bool {
	return now.Sub(r.asked) <= askedTTL || r.promised(now) || r.busy.live(busyTTL, now) ||
		!signedTooOld(r.signedTS, now)
}

// signedTooOld reports whether the skew check refuses messages signed at ts or
// before. Until then the last one accepted must be remembered.
func signedTooOld(ts int64, now time.Time) bool {
	return now.Sub(time.Unix(ts, 0)) > maxRouteAnnounceSkew
}

// chainOrderLocked checks a verified chain announcement or withdrawal against
// the last one accepted from the donor. An exact repeat of that one is to be
// answered without any effect; ok is false for anything else not newer. now
// must be read under t.mu: a record may have been dropped since the skew check.
func (t *Tracker) chainOrderLocked(id string, ts int64, sum [sha256.Size]byte, now time.Time) (repeat, ok bool) {
	if signedTooOld(ts, now) {
		return false, false
	}
	r := t.donors[id]
	if r == nil || ts > r.signedTS {
		return false, true
	}
	repeat = ts == r.signedTS && sum == r.signedSum
	return repeat, repeat
}

type donorState int

const (
	donorHelping  donorState = iota // listed
	donorBusy                       // serving a reply
	donorFetching                   // promised a run
	donorWaiting                    // asked recently
)

// chainDonor is one donor's current state. A donor listed for several models
// appears once for each.
type chainDonor struct {
	id         string
	state      donorState
	run        chainplan.Run // held while helping or busy
	promise    chainplan.Run // assigned; a helping or busy donor may move to it
	maintainer bool
	relayURL   string // set while helping or busy
	held       bool   // chosen for a requester
	rttMs      uint64 // stated round trip to the relay while helping, or 0
	caps       string // capability class while helping
	chats      int    // served already while helping
	contextMax uint32 // greatest context stated while helping
}

// contextCovers reports whether the donor stated enough context for a request
// that needs contextTokens; 0 means the request has no minimum.
func (d chainDonor) contextCovers(contextTokens uint64) bool {
	return contextTokens == 0 || uint64(d.contextMax) >= contextTokens
}

// chainDonorsLocked drops what has expired and returns every live donor.
func (t *Tracker) chainDonorsLocked(now time.Time) []chainDonor {
	out := make([]chainDonor, 0, len(t.donors))
	listed := map[string]bool{}
	steady := t.steadyLocked()
	for _, m := range t.chainModels {
		t.pruneRoutesLocked(m.Manifest, now)
		for _, e := range t.routes[m.Manifest] {
			h := e.req.Hint
			if h.Stage != ChainStageID {
				continue
			}
			run, err := chainRun(t.chainModels, h.Manifest, h.LayerStart, h.LayerEnd)
			if err != nil {
				continue
			}
			d := chainDonor{id: h.DonorID, state: donorHelping, run: run, maintainer: e.maintainer, relayURL: h.RelayURL, held: t.heldLocked(h.DonorID, steady),
				rttMs: h.RTTMs, caps: h.CapsClass, chats: int(min(h.QueuePosition, 1<<10)), contextMax: h.ContextMax}
			if r := t.donors[h.DonorID]; r != nil && r.promised(now) {
				d.promise = r.promise.run
			}
			listed[h.DonorID] = true
			out = append(out, d)
		}
	}
	for id, r := range t.donors {
		if !r.live(now) {
			delete(t.donors, id)
			continue
		}
		if listed[id] {
			continue
		}
		d := chainDonor{id: id, state: donorWaiting}
		if r.promised(now) {
			d.state, d.promise = donorFetching, r.promise.run
		}
		if r.busy.live(busyTTL, now) {
			d.state, d.run, d.maintainer, d.relayURL = donorBusy, r.busy.run, r.busyMaintainer, r.busyRelay
		}
		if d.state == donorWaiting && now.Sub(r.asked) > askedTTL {
			continue
		}
		out = append(out, d)
	}
	return out
}

// admitDonorLocked reports whether the donor has a record or may get one, and
// says why not. A try to add one counts against the address, also when there is
// no room, because looking for room is slow. Dead records are dropped then.
func (t *Tracker) admitDonorLocked(id string, from clientaddr.Addr, maintainer bool, now time.Time) *refusal {
	if t.donors[id] != nil {
		return nil
	}
	if !from.Loopback && !t.newDonors.allow(from.Key, t.steadyLocked()) {
		return tooMany("60", "too many new donors from this address")
	}
	room := t.maxDonors
	if !maintainer {
		room -= t.reservedDonors
	}
	if len(t.donors) >= room {
		t.chainDonorsLocked(now)
	}
	if len(t.donors) >= room {
		return tooMany("60", "donor capacity reached")
	}
	return nil
}

// donorRecordLocked returns the record of an admitted donor.
func (t *Tracker) donorRecordLocked(id string) *donorRecord {
	r := t.donors[id]
	if r == nil {
		r = &donorRecord{}
		t.donors[id] = r
	}
	return r
}

// refusal is an error answer, written once no lock is held.
type refusal struct {
	status     int
	retryAfter string // seconds, or ""
	msg        string
}

func tooMany(retryAfter, msg string) *refusal {
	return &refusal{http.StatusTooManyRequests, retryAfter, msg}
}

func (r *refusal) write(w http.ResponseWriter) {
	if r.retryAfter != "" {
		w.Header().Set("Retry-After", r.retryAfter)
	}
	writeError(w, r.status, r.msg)
}

// chainAnnouncedLocked ends Busy, and the promise when it is the listed run.
// A promise of another run stays: the donor renews its old run until it moves.
func (t *Tracker) chainAnnouncedLocked(r *donorRecord, h RouteHint) {
	r.busy, r.busyMaintainer, r.busyRelay = donorRun{}, false, ""
	if run, err := chainRun(t.chainModels, h.Manifest, h.LayerStart, h.LayerEnd); err == nil && run == r.promise.run {
		r.promise = donorRun{}
	}
}

// chainWithdrawnLocked records a donor that serves a reply. was is its live
// listing, or nil when it had none.
func (t *Tracker) chainWithdrawnLocked(r *donorRecord, req RouteWithdrawRequest, was *storedRoute, now time.Time) {
	if !req.Serving {
		if r.busy.run.Manifest == req.Manifest {
			r.busy, r.busyMaintainer, r.busyRelay = donorRun{}, false, ""
		}
		return
	}
	if was == nil {
		return
	}
	h := was.req.Hint
	run, err := chainRun(t.chainModels, h.Manifest, h.LayerStart, h.LayerEnd)
	if err != nil {
		return
	}
	r.busy, r.busyMaintainer, r.busyRelay = donorRun{run, now}, was.maintainer, h.RelayURL
}

// holdsRunLocked reports whether the donor is listed with run or serving it.
func (t *Tracker) holdsRunLocked(id string, run chainplan.Run, now time.Time) bool {
	if r := t.donors[id]; r != nil && r.busy.live(busyTTL, now) && r.busy.run == run {
		return true
	}
	t.pruneRoutesLocked(run.Manifest, now)
	e, ok := t.routes[run.Manifest][routeKey(id, ChainStageID)]
	if !ok {
		return false
	}
	listed, err := chainRun(t.chainModels, run.Manifest, e.req.Hint.LayerStart, e.req.Hint.LayerEnd)
	return err == nil && listed == run
}

func (t *Tracker) handleAssign(w http.ResponseWriter, r *http.Request) {
	var req AssignRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAssignBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad assign JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad assign JSON")
		return
	}
	if err := VerifyAssign(req, t.now().UTC()); err != nil {
		writeError(w, http.StatusBadRequest, "invalid assign request")
		return
	}
	models := t.enabledChainModels()
	var held *chainplan.Run
	if h := req.Held; h != nil {
		run, err := chainRun(models, h.Manifest, h.LayerStart, h.LayerEnd)
		if errors.Is(err, errBadRun) {
			writeError(w, http.StatusBadRequest, "invalid assign request")
			return
		}
		// A run of a model that is not shared any more counts as none.
		if err == nil {
			held = &run
		}
	}

	resp, refused := t.assign(req, t.clientAddr(r), models, held)
	if refused != nil {
		refused.write(w)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// assign answers a verified request. held is the run the donor says it has, or
// nil.
func (t *Tracker) assign(req AssignRequest, from clientaddr.Addr, models []chainplan.Model, held *chainplan.Run) (AssignResponse, *refusal) {
	// One assignment at a time, so that the next one counts this promise.
	// Planning runs without t.mu.
	t.assignMu.Lock()
	defer t.assignMu.Unlock()
	now := t.now().UTC()
	donors, rec, refused := t.donorAsked(req, from, now)
	if refused != nil {
		return AssignResponse{}, refused
	}

	resp := AssignResponse{RetrySeconds: int(assignRetry / time.Second)}
	if req.Runtime == "" {
		resp.Reason = string(chainplan.Unsupported)
		return resp, nil
	}
	if len(models) == 0 {
		resp.Reason = string(chainplan.NoNeed)
		return resp, nil
	}

	covered, own := assignCoverage(donors, req.DonorID)
	if held == nil {
		held = own
	}
	run, reason := chainplan.Assign(models, covered, chainplan.Room{Memory: req.MemoryBytes, Disk: req.DiskBytes}, held)
	t.promise(rec, req.DonorID, run, reason, now)
	if reason != "" {
		resp.Reason = string(reason)
	} else {
		resp.Run = &AssignRun{Manifest: run.Manifest, LayerStart: uint32(run.Start), LayerEnd: uint32(run.End)}
	}
	return resp, nil
}

// donorAsked records an assignment request and returns every live donor as of
// before it, and the asking donor's record.
func (t *Tracker) donorAsked(req AssignRequest, from clientaddr.Addr, now time.Time) ([]chainDonor, *donorRecord, *refusal) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if refused := t.admitDonorLocked(req.DonorID, from, false, now); refused != nil {
		return nil, nil, refused
	}
	if len(t.buckets) > 1024 {
		t.pruneBucketsLocked(now)
	}
	if !t.allowAnnounceLocked(req.DonorID, now) {
		return nil, nil, tooMany("5", "assign rate limit exceeded")
	}
	donors := t.chainDonorsLocked(now)
	rec := t.donorRecordLocked(req.DonorID)
	if now.Sub(rec.asked) > askedTTL && !rec.promised(now) {
		rec.promise = donorRun{}
	}
	rec.asked = now
	if req.Runtime == "" {
		rec.promiseEnded = true
	}
	return donors, rec, nil
}

// promise records the outcome of an assignment.
func (t *Tracker) promise(rec *donorRecord, id string, run chainplan.Run, reason chainplan.Reason, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case reason != "":
		rec.promiseEnded = true
	case t.holdsRunLocked(id, run, now):
		rec.promise, rec.promiseEnded = donorRun{}, false
	case run == rec.promise.run:
		rec.promiseEnded = false // the hour it started with still counts
	default:
		rec.promise, rec.promiseEnded = donorRun{run, now}, false
	}
}

// assignCoverage lists the runs other donors hold or are promised, and the run
// the tracker last knew the asking donor to have, or nil. A donor told to move
// counts in both places, so that a gap draws one donor.
func assignCoverage(donors []chainDonor, asking string) (covered []chainplan.Coverage, own *chainplan.Run) {
	for _, d := range donors {
		if d.id == asking {
			switch {
			case own != nil:
			case d.run != (chainplan.Run{}):
				own = &d.run
			case d.promise != (chainplan.Run{}):
				own = &d.promise
			}
			continue
		}
		if d.run != (chainplan.Run{}) {
			covered = append(covered, chainplan.Coverage{Run: d.run, Volunteer: !d.maintainer})
		}
		if d.promise != (chainplan.Run{}) && d.promise != d.run {
			covered = append(covered, chainplan.Coverage{Run: d.promise, Volunteer: !d.maintainer})
		}
	}
	return covered, own
}

// Assign asks the tracker which layers this donor should hold.
func (c *Client) Assign(ctx context.Context, req AssignRequest) (AssignResponse, error) {
	var resp AssignResponse
	raw, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v0/assign", bytes.NewReader(raw))
	if err != nil {
		return resp, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	return resp, c.doJSON(hreq, &resp)
}
