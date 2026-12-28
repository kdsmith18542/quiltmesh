// Package store holds the minimal persistent daemon state for the MVP:
// local model records and donation settings. It writes a small JSON state
// file atomically under the private state directory. The SQLite tile/metadata
// index from the architecture can replace this behind the same API later.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// LocalFile is one verified upstream file of a locally downloaded model.
type LocalFile struct {
	Path   string `json:"path"`
	Size   uint64 `json:"size"`
	SHA256 string `json:"sha256"`
}

type LocalModel struct {
	ID           string      `json:"id"`
	Path         string      `json:"path"` // primary file (first file for multi-file models)
	Size         uint64      `json:"size"` // total bytes across files
	SHA256       string      `json:"sha256"`
	Tiler        string      `json:"tiler"`
	DownloadedAt time.Time   `json:"downloaded_at"`
	Files        []LocalFile `json:"files,omitempty"`
}

type DonationSettings struct {
	// SharedMode is the explicit opt-in master switch. When false
	// (the default), the machine is in Local inference: no donation,
	// no peer transfer/tracker/listener/port mapping.
	SharedMode   bool `json:"sharedMode"`
	Seeding      bool `json:"seeding"`
	StorageCache bool `json:"storageCache"`
	CPU          bool `json:"cpu"`
	GPU          bool `json:"gpu"`
	// SharePct is the donation slider: the share (0-100) of CPU time, GPU
	// time, RAM and VRAM this PC gives in Shared mode (06 #60).
	SharePct     int `json:"sharePct"`
	UploadCapPct int `json:"uploadCapPct"`
	DownCapPct   int `json:"downCapPct"`
	// UploadCapBytes is the monthly upload limit; 0 in an update keeps the
	// current one.
	UploadCapBytes uint64 `json:"uploadCapBytes,omitempty"`
	DiskCapGb      int    `json:"diskCapGb"`
	IdleOnly       bool   `json:"idleOnly"`
	Paused         bool   `json:"paused"`
}

func DefaultDonation() DonationSettings {
	return DonationSettings{
		SharedMode:     false,
		Seeding:        false,
		StorageCache:   false,
		CPU:            false,
		GPU:            false,
		UploadCapPct:   10,
		DownCapPct:     50,
		UploadCapBytes: MonthlyUploadLimitBytes,
		DiskCapGb:      50,
		IdleOnly:       true,
		Paused:         false,
	}
}

// MonthlyUploadLimitBytes is the default monthly upload limit. The daemon
// enforces the limit before starting or continuing seeding.
const MonthlyUploadLimitBytes = governor.DefaultMonthlyUploadBytes

// UploadUsage is the seeding upload counter for one UTC calendar month.
type UploadUsage struct {
	Month string `json:"month"` // YYYY-MM (UTC)
	Bytes uint64 `json:"bytes"`
}

type stateFile struct {
	Version  int                   `json:"version"`
	Models   map[string]LocalModel `json:"models"`
	Donation DonationSettings      `json:"donation"`
	// Governor is the authoritative persisted Shared-mode envelope (11 §2).
	// DonationSettings remains a legacy view/projection for existing APIs/UI
	// plus the local Paused overlay.
	Governor *governor.Envelope `json:"governor,omitempty"`
	Upload   UploadUsage        `json:"upload"`
	// Progressive records full-model downloads that started on a smaller
	// draft model (Phase 1 draft-first start), keyed by the full model ID,
	// so they resume after a restart without user action.
	Progressive map[string]ProgressivePlan `json:"progressive,omitempty"`
}

// ProgressivePlan is one pending draft-first download.
type ProgressivePlan struct {
	DraftID string `json:"draftId"`
	// Paused is set when the user paused the full download; a paused plan
	// is not resumed automatically.
	Paused bool `json:"paused,omitempty"`
}

type Store struct {
	mu    sync.Mutex
	path  string
	state stateFile
	// recovered is set when state.json was damaged and had to be replaced.
	recovered bool
	// uploadSaved is when AddUploadBytes last wrote the file, and uploadDirty
	// is set while newer bytes are only in memory.
	uploadSaved time.Time
	uploadDirty bool
}

// uploadSaveEvery limits how often the upload counter alone is written. The
// sidecar reports twice a second while it seeds.
const uploadSaveEvery = 10 * time.Second

// Recovered reports whether Open found state.json damaged. The store then
// holds the downloaded models of the last backup, sharing off and paused.
func (s *Store) Recovered() bool { return s.recovered }

// Open loads or creates state in dir (expected to be a private 0700 dir). A
// damaged file is kept as state.json.damaged and does not stop the daemon.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	donation := DefaultDonation()
	env := EnvelopeFromDonation(donation, MonthlyUploadLimitBytes)
	s := &Store{
		path: filepath.Join(dir, "state.json"),
		state: stateFile{
			Version:  1,
			Models:   map[string]LocalModel{},
			Donation: donation,
			Governor: &env,
		},
	}
	damaged, err := securefile.SetAsideIfDamaged(s.path)
	if err != nil {
		return nil, err
	}
	if damaged {
		s.recoverModels()
		return s, s.saveLocked()
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	// Keep prepopulated defaults for missing legacy fields, but make absence
	// of the governor envelope detectable for migration.
	s.state.Governor = nil
	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	if s.state.Models == nil {
		s.state.Models = map[string]LocalModel{}
	}
	if s.state.Version == 0 {
		s.state.Version = 1
	}
	paused := s.state.Donation.Paused
	if s.state.Governor == nil {
		// Migrate old state files that only had legacy donation settings.
		derived := EnvelopeFromDonation(s.state.Donation, MonthlyUploadLimitBytes)
		s.state.Governor = &derived
	} else {
		env := s.state.Governor.Normalized()
		if err := env.Validate(); err != nil {
			return nil, fmt.Errorf("read state governor envelope: %w", err)
		}
		s.state.Governor = &env
	}
	s.state.Donation = DonationFromEnvelope(*s.state.Governor, paused)
	if _, err := os.Stat(s.backupPath()); errors.Is(err, os.ErrNotExist) && len(s.state.Models) > 0 {
		// The file is from a version without a backup. Next time will do too.
		_ = s.saveModelsLocked()
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	if err := securefile.Write(s.path, raw); err != nil {
		return err
	}
	s.uploadDirty = false
	return nil
}

func (s *Store) backupPath() string { return s.path + ".bak" }

// saveModelsLocked saves the state and a second copy of it, from which
// recoverModels takes the model list.
func (s *Store) saveModelsLocked() error {
	if err := s.saveLocked(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	return securefile.Write(s.backupPath(), raw)
}

// recoverModels takes the downloaded models, unfinished downloads and upload
// counter from the backup, if it is readable. Sharing settings are not taken:
// they may be older than a choice to share less. Sharing is paused, because
// whether it was is lost and the governor may still have it on.
func (s *Store) recoverModels() {
	s.recovered = true
	s.state.Donation.Paused = true
	raw, err := os.ReadFile(s.backupPath())
	if err != nil {
		return
	}
	var old stateFile
	if json.Unmarshal(raw, &old) != nil {
		return
	}
	if old.Models != nil {
		s.state.Models = old.Models
	}
	s.state.Progressive = old.Progressive
	s.state.Upload = old.Upload
}

// EnvelopeFromDonation derives the governor envelope for a legacy donation
// settings record (used for migration and compatibility paths). Paused is a
// local overlay on top of approved resource toggles, not part of the envelope.
func EnvelopeFromDonation(settings DonationSettings, uploadCapBytes uint64) governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode = settings.SharedMode
	env.Resources.Network.UpPct = float64(clampPct(settings.UploadCapPct))
	env.Resources.Network.DownPct = float64(clampPct(settings.DownCapPct))
	env.Resources.Network.Enabled = settings.Seeding
	env.ShareDownloads = settings.Seeding
	env.Guards.IdleOnly = settings.IdleOnly
	env.Guards.IdleThresholdSec = 300
	env.Resources.CPU.Enabled = settings.SharedMode && settings.CPU
	env.Resources.GPU.Enabled = settings.SharedMode && settings.GPU
	env.Resources.RAM.Enabled = settings.SharedMode && (settings.CPU || settings.GPU)
	env.Resources.Disk.Enabled = settings.SharedMode && settings.StorageCache
	applyShare(&env, settings.SharePct)
	if settings.DiskCapGb > 0 {
		gb := uint64(settings.DiskCapGb)
		if gb > governor.MaxDiskBytes>>30 {
			gb = governor.MaxDiskBytes >> 30
		}
		env.Resources.Disk.MaxBytes = gb << 30
	}
	if uploadCapBytes == 0 {
		uploadCapBytes = settings.UploadCapBytes
	}
	if uploadCapBytes > 0 && uploadCapBytes <= governor.MaxMonthlyUploadBytes {
		env.Resources.UploadBytesMonth = uploadCapBytes
	}
	return env.Normalized()
}

// clampPct keeps a percentage of the connection within 0-100.
func clampPct(pct int) int {
	return max(0, min(pct, int(governor.MaxNetworkPct)))
}

// applyShare sets the donation slider value and the CPU/GPU duty that
// follows it, clamped to 0-100.
func applyShare(env *governor.Envelope, pct int) {
	if pct < 0 {
		pct = 0
	}
	if pct > int(governor.MaxSharePct) {
		pct = int(governor.MaxSharePct)
	}
	env.SharePct = float64(pct)
	env.Resources.CPU.DutyPct = float64(pct)
	env.Resources.GPU.DutyPct = float64(pct)
}

// DonationFromEnvelope projects the authoritative envelope into the legacy
// settings view used by existing UI/API code. It floors percentages so the
// displayed cap never exceeds the real envelope.
func DonationFromEnvelope(env governor.Envelope, paused bool) DonationSettings {
	shared := env.SharedMode
	pct := clampPct(int(math.Floor(env.Resources.Network.UpPct)))
	downPct := clampPct(int(math.Floor(env.Resources.Network.DownPct)))
	diskGb := int(env.Resources.Disk.MaxBytes >> 30)
	maxDiskGb := int(governor.MaxDiskBytes >> 30)
	if env.Operator {
		maxDiskGb = int(governor.MaxOperatorDiskBytes >> 30)
	}
	if diskGb > maxDiskGb {
		diskGb = maxDiskGb
	}
	seeding := env.Resources.Network.Enabled
	storage := shared && env.Resources.Disk.Enabled
	cpu := shared && env.Resources.CPU.Enabled
	gpu := shared && env.Resources.GPU.Enabled
	pausedOut := paused && (seeding || storage || cpu || gpu)
	return DonationSettings{
		SharedMode:     shared,
		Seeding:        seeding,
		StorageCache:   storage,
		CPU:            cpu,
		GPU:            gpu,
		SharePct:       int(math.Floor(env.SharePct)),
		UploadCapPct:   pct,
		DownCapPct:     downPct,
		UploadCapBytes: env.Resources.UploadBytesMonth,
		DiskCapGb:      diskGb,
		IdleOnly:       env.Guards.IdleOnly,
		Paused:         pausedOut,
	}
}

// GovernorEnvelope returns a deep copy of the persisted authoritative envelope.
func (s *Store) GovernorEnvelope() governor.Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Governor == nil {
		env := governor.DefaultEnvelope()
		return env
	}
	return s.state.Governor.Clone()
}

func (s *Store) saveEnvelopeLocked(env governor.Envelope) error {
	prevEnv := s.state.Governor
	prevDonation := s.state.Donation
	paused := prevDonation.Paused
	next := env.Clone()
	s.state.Governor = &next
	s.state.Donation = DonationFromEnvelope(next, paused)
	if err := s.saveLocked(); err != nil {
		s.state.Governor = prevEnv
		s.state.Donation = prevDonation
		return err
	}
	return nil
}

// UpdateGovernorEnvelopeUI applies a lower-only UI update to the persisted
// envelope. Enabling Shared work/resources, raising caps or weakening guards
// returns governor.ErrNativeApprovalRequired and persists nothing.
func (s *Store) UpdateGovernorEnvelopeUI(next governor.Envelope) (governor.Envelope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := governor.DefaultEnvelope()
	if s.state.Governor != nil {
		cur = s.state.Governor.Clone()
	}
	out, err := governor.ApplyUIUpdate(cur, next)
	if err != nil {
		return cur, err
	}
	if err := s.saveEnvelopeLocked(out); err != nil {
		return cur, err
	}
	return out.Clone(), nil
}

// UpdateGovernorEnvelopeNative applies an update after the native approval
// gate has been satisfied. Callers must never expose this without the
// native approval check (API native endpoint / governor dialog path).
func (s *Store) UpdateGovernorEnvelopeNative(next governor.Envelope) (governor.Envelope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := governor.DefaultEnvelope()
	if s.state.Governor != nil {
		cur = s.state.Governor.Clone()
	}
	out, err := governor.ApplyNativeUpdate(cur, next)
	if err != nil {
		return cur, err
	}
	if err := s.saveEnvelopeLocked(out); err != nil {
		return cur, err
	}
	return out.Clone(), nil
}

func (s *Store) LocalModel(id string) (LocalModel, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.state.Models[id]
	return m, ok
}

func (s *Store) LocalModels() []LocalModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]LocalModel, 0, len(s.state.Models))
	for _, m := range s.state.Models {
		out = append(out, m)
	}
	return out
}

func (s *Store) MarkDownloaded(m LocalModel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Models[m.ID] = m
	return s.saveModelsLocked()
}

func (s *Store) RemoveLocal(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state.Models, id)
	return s.saveModelsLocked()
}

// SetProgressive records or updates a pending draft-first download.
func (s *Store) SetProgressive(fullID string, p ProgressivePlan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Progressive == nil {
		s.state.Progressive = map[string]ProgressivePlan{}
	}
	s.state.Progressive[fullID] = p
	return s.saveLocked()
}

// ClearProgressive forgets a draft-first download (completed, cancelled or
// deleted).
func (s *Store) ClearProgressive(fullID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Progressive[fullID]; !ok {
		return nil
	}
	delete(s.state.Progressive, fullID)
	return s.saveLocked()
}

// Progressive returns the pending draft-first plan for fullID.
func (s *Store) Progressive(fullID string) (ProgressivePlan, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.state.Progressive[fullID]
	return p, ok
}

// ProgressivePlans returns a copy of every pending draft-first plan.
func (s *Store) ProgressivePlans() map[string]ProgressivePlan {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]ProgressivePlan, len(s.state.Progressive))
	for k, v := range s.state.Progressive {
		out[k] = v
	}
	return out
}

// MonthKey returns the UTC calendar-month key used for upload quota resets.
func MonthKey(t time.Time) string { return t.UTC().Format("2006-01") }

// UploadUsage returns the current UTC month's seeding upload counter.
func (s *Store) UploadUsage(now time.Time) (string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	month := MonthKey(now)
	if s.state.Upload.Month != month {
		return month, 0
	}
	return month, s.state.Upload.Bytes
}

// AddUploadBytes records uploaded seeding bytes in the current UTC month and
// persists the counter at most every uploadSaveEvery; Flush writes the rest.
// A new month starts from zero.
func (s *Store) AddUploadBytes(n uint64, now time.Time) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	month := MonthKey(now)
	newMonth := s.state.Upload.Month != month
	if newMonth {
		s.state.Upload = UploadUsage{Month: month}
	}
	if n > ^uint64(0)-s.state.Upload.Bytes {
		s.state.Upload.Bytes = ^uint64(0)
	} else {
		s.state.Upload.Bytes += n
	}
	s.uploadDirty = true
	if since := now.Sub(s.uploadSaved); !newMonth && since >= 0 && since < uploadSaveEvery {
		return s.state.Upload.Bytes, nil
	}
	s.uploadSaved = now
	return s.state.Upload.Bytes, s.saveLocked()
}

// Flush writes upload bytes that are only in memory. Call it before exiting.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.uploadDirty {
		return nil
	}
	return s.saveLocked()
}

func (s *Store) Donation() DonationSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Donation
}

var ErrCapRaise = errors.New("caps can only be lowered through this API")

// EnvelopeForDonationUpdate translates a legacy settings update into a
// lower-only envelope update. It performs no persistence so both the
// embedded store path and the external watchdog-backed API path share the
// exact same limits/validation.
func EnvelopeForDonationUpdate(curEnv governor.Envelope, next DonationSettings) (governor.Envelope, error) {
	if next.UploadCapPct != clampPct(next.UploadCapPct) || next.DownCapPct != clampPct(next.DownCapPct) ||
		next.UploadCapBytes > governor.MaxMonthlyUploadBytes || next.DiskCapGb < 0 || next.DiskCapGb > 50 ||
		next.SharePct < 0 || next.SharePct > int(governor.MaxSharePct) {
		return governor.Envelope{}, ErrCapRaise
	}
	req := curEnv.Clone()
	req.V = governor.EnvelopeVersion
	req.SharedMode = next.SharedMode
	// Leaving Shared mode stops all serving; sharing downloads in Local mode
	// is switched on again separately (06 #47).
	seeding := next.Seeding && !(curEnv.SharedMode && !next.SharedMode)
	req.Resources.Network.Enabled = seeding
	req.ShareDownloads = seeding
	req.Resources.Network.UpPct = float64(next.UploadCapPct)
	req.Resources.Network.DownPct = float64(next.DownCapPct)
	if next.UploadCapBytes > 0 {
		req.Resources.UploadBytesMonth = next.UploadCapBytes
	}
	req.Resources.Disk.Enabled = next.SharedMode && next.StorageCache
	if next.DiskCapGb > 0 {
		req.Resources.Disk.MaxBytes = uint64(next.DiskCapGb) << 30
	} else {
		req.Resources.Disk.MaxBytes = 1
	}
	req.Resources.CPU.Enabled = next.SharedMode && next.CPU
	req.Resources.GPU.Enabled = next.SharedMode && next.GPU
	req.Resources.RAM.Enabled = next.SharedMode && (next.CPU || next.GPU)
	if !curEnv.Operator {
		applyShare(&req, next.SharePct)
	}
	req.Guards.IdleOnly = next.IdleOnly
	if next.IdleOnly && !curEnv.Operator {
		// "Always" also lifts the pause on input; going back restores it.
		req.Guards.ForegroundEvict = true
	}
	out, err := governor.ApplyUIUpdate(curEnv, req)
	if err != nil {
		if errors.Is(err, governor.ErrNativeApprovalRequired) {
			return governor.Envelope{}, fmt.Errorf("%w: %w", ErrCapRaise, err)
		}
		return governor.Envelope{}, fmt.Errorf("%w: %v", ErrCapRaise, err)
	}
	return out, nil
}

// MirrorGovernorEnvelope updates the daemon's local mirror/projection of an
// authoritative envelope after the governor watchdog accepted it. The caller
// must only use this after watchdog/store validation; hard ceilings are still
// checked so a malformed response cannot corrupt the local state file.
func (s *Store) MirrorGovernorEnvelope(env governor.Envelope, paused bool) error {
	if err := env.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prevEnv := s.state.Governor
	prevDonation := s.state.Donation
	nextEnv := env.Normalized()
	s.state.Governor = &nextEnv
	s.state.Donation = DonationFromEnvelope(nextEnv, paused)
	if err := s.saveLocked(); err != nil {
		s.state.Governor = prevEnv
		s.state.Donation = prevDonation
		return err
	}
	return nil
}

// UpdateDonation applies the legacy settings view through the lower-only UI
// envelope path. It can lower caps, disable resources, leave Shared mode and
// toggle the local Paused overlay; enabling Shared work/resources or raising
// caps returns an error wrapping ErrCapRaise and
// governor.ErrNativeApprovalRequired (the native path must be used instead).
func (s *Store) UpdateDonation(next DonationSettings) (DonationSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	curDonation := s.state.Donation
	curEnv := governor.DefaultEnvelope()
	if s.state.Governor != nil {
		curEnv = s.state.Governor.Clone()
	}
	out, err := EnvelopeForDonationUpdate(curEnv, next)
	if err != nil {
		return curDonation, err
	}
	paused := false
	if out.Active() {
		paused = next.Paused
	}
	prevEnv := s.state.Governor
	prevDonation := s.state.Donation
	nextEnv := out.Clone()
	s.state.Governor = &nextEnv
	s.state.Donation = DonationFromEnvelope(nextEnv, paused)
	if err := s.saveLocked(); err != nil {
		s.state.Governor = prevEnv
		s.state.Donation = prevDonation
		return curDonation, err
	}
	return s.state.Donation, nil
}
