package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// The project catalogue is one JSON file in a DSSE envelope signed by one of
// the pinned catalogue keys with the hybrid Ed25519 + ML-DSA-65 scheme. It
// carries the same entries as the built-in list, plus a serial, a date and the
// lowest app version that can read it. It never expires.
const (
	CataloguePayloadType = "application/vnd.quiltmesh.catalogue+json; v=0"
	CatalogueSchema      = 0
	// MaxCatalogueBytes bounds both the saved file and the fetched body.
	MaxCatalogueBytes = 8 << 20
	// CatalogueFile is the saved catalogue's name inside the state directory.
	CatalogueFile = "catalog.json"
	// CatalogueRetiredFile keeps previously verified entries omitted from a
	// newer saved list, so they remain visible, usable and deletable.
	CatalogueRetiredFile = "catalog-retired.json"
	// DefaultCatalogueURL is the project mirror that serves the signed file.
	DefaultCatalogueURL = "https://catalog.quiltmesh.com/catalog.json"
	// BuiltinSerial is the serial of the embedded preview catalogue. Bump it
	// when a built-in change should win over an older saved signed list.
	BuiltinSerial uint64 = 1
)

var (
	ErrCatalogueInvalid        = errors.New("catalogue: invalid catalogue")
	ErrCatalogueTooLarge       = errors.New("catalogue: file too large")
	ErrCatalogueUntrustedKey   = errors.New("catalogue: signer is not a pinned catalogue key")
	ErrCatalogueUnknownKey     = errors.New("catalogue: envelope has an unknown signature key")
	ErrCatalogueSerialOlder    = errors.New("catalogue: serial is older than the newest seen")
	ErrCatalogueSerialConflict = errors.New("catalogue: same serial with different content")
	ErrCatalogueNeedsNewerApp  = errors.New("catalogue: list needs a newer app version")
	ErrCatalogueIDConflict     = errors.New("catalogue: model id reuses a different manifest")
	ErrCatalogueDisabled       = errors.New("catalogue: no pinned catalogue keys")
)

var catalogueVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// Catalogue is the signed payload. Entries use the same fields as the built-in
// list, including the retired mark.
type Catalogue struct {
	V          int       `json:"v"`
	Serial     uint64    `json:"serial"`
	Date       time.Time `json:"date"`
	MinVersion string    `json:"minVersion"`
	Entries    []Entry   `json:"entries"`
}

// VerifyCatalogueOptions are the checks applied to a signed catalogue.
type VerifyCatalogueOptions struct {
	// Keys are the pinned hybrid public keys (in use and offline spare).
	Keys []provenance.SignerKeys
	// AppVersion is this daemon's version, compared with MinVersion.
	AppVersion string
	// MinSerial is the newest serial already seen; older serials are refused.
	MinSerial uint64
	// Previous is the catalogue currently in use, if any. An entry that keeps
	// its id must keep the same manifest (files); a changed model gets a new id.
	Previous []Entry
}

func compareCatalogueVersions(a, b string) (int, error) {
	pa, err := parseCatalogueVersion(a)
	if err != nil {
		return 0, err
	}
	pb, err := parseCatalogueVersion(b)
	if err != nil {
		return 0, err
	}
	for i := range pa {
		if pa[i] < pb[i] {
			return -1, nil
		}
		if pa[i] > pb[i] {
			return 1, nil
		}
	}
	return 0, nil
}

func parseCatalogueVersion(v string) ([3]int, error) {
	var out [3]int
	if !catalogueVersionRE.MatchString(v) {
		return out, fmt.Errorf("invalid version %q", v)
	}
	parts := strings.Split(v, ".")
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, fmt.Errorf("invalid version %q", v)
		}
		out[i] = n
	}
	return out, nil
}

func validateCatalogueHeader(c *Catalogue) error {
	if c == nil || c.V != CatalogueSchema || c.Serial == 0 || c.Date.IsZero() ||
		!catalogueVersionRE.MatchString(c.MinVersion) {
		return ErrCatalogueInvalid
	}
	return nil
}

func validateCatalogueEntries(c *Catalogue) error {
	if c.Entries == nil || len(c.Entries) > 10000 {
		return ErrCatalogueInvalid
	}
	seen := make(map[string]bool, len(c.Entries))
	for i := range c.Entries {
		e := &c.Entries[i]
		if strings.TrimSpace(e.ID) == "" || seen[e.ID] {
			return fmt.Errorf("%w: bad or duplicate id %q", ErrCatalogueInvalid, e.ID)
		}
		seen[e.ID] = true
		if err := manifest.Validate(&e.Manifest); err != nil {
			return fmt.Errorf("%w: entry %s: %v", ErrCatalogueInvalid, e.ID, err)
		}
	}
	return nil
}

func validateCatalogue(c *Catalogue) error {
	if err := validateCatalogueHeader(c); err != nil {
		return err
	}
	return validateCatalogueEntries(c)
}

// SignCatalogue canonicalizes and signs one catalogue payload with the hybrid
// key. Signing happens by hand with the project key, never in CI.
func SignCatalogue(signer *provenance.Signer, c *Catalogue) (*provenance.Envelope, error) {
	if err := validateCatalogue(c); err != nil {
		return nil, err
	}
	payload, err := manifest.CanonicalJSON(c)
	if err != nil {
		return nil, err
	}
	return signer.Sign(CataloguePayloadType, payload)
}

// VerifyCatalogueBytes checks the 8 MB limit, parses the envelope and calls
// VerifyCatalogue.
func VerifyCatalogueBytes(raw []byte, opts VerifyCatalogueOptions) (*Catalogue, error) {
	if len(raw) > MaxCatalogueBytes {
		return nil, ErrCatalogueTooLarge
	}
	var env provenance.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse catalogue envelope: %w", err)
	}
	return VerifyCatalogue(&env, opts)
}

// VerifyCatalogue checks the purpose label, hybrid signature and pinned key,
// canonical payload, schema, serial, minimum app version and every entry.
func VerifyCatalogue(env *provenance.Envelope, opts VerifyCatalogueOptions) (*Catalogue, error) {
	if len(opts.Keys) == 0 {
		return nil, ErrCatalogueDisabled
	}
	seenKeys := map[provenance.SignerKeys]bool{}
	knownEd := map[string]bool{}
	knownML := map[string]bool{}
	for _, k := range opts.Keys {
		if err := provenance.ValidateSignerKeys(k); err != nil {
			return nil, fmt.Errorf("catalogue key: %w", err)
		}
		if seenKeys[k] {
			continue
		}
		seenKeys[k] = true
		knownEd[k.Ed25519] = true
		knownML[k.MLDSA65] = true
	}
	verified, err := provenance.VerifyEnvelope(env, CataloguePayloadType)
	if err != nil {
		return nil, fmt.Errorf("catalogue signature: %w", err)
	}
	for id := range verified.Ed25519 {
		if !knownEd[id] {
			return nil, ErrCatalogueUnknownKey
		}
	}
	for id := range verified.MLDSA65 {
		if !knownML[id] {
			return nil, ErrCatalogueUnknownKey
		}
	}
	if !verified.HasAnySigner(opts.Keys) {
		return nil, ErrCatalogueUntrustedKey
	}
	var c Catalogue
	if err := json.Unmarshal(verified.Payload, &c); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCatalogueInvalid, err)
	}
	canonical, err := manifest.CanonicalJSON(&c)
	if err != nil || !bytes.Equal(canonical, verified.Payload) {
		return nil, provenance.ErrCanonicalMismatch
	}
	if err := validateCatalogueHeader(&c); err != nil {
		return nil, err
	}
	if c.Serial < opts.MinSerial {
		return nil, ErrCatalogueSerialOlder
	}
	appVersion := strings.TrimSpace(opts.AppVersion)
	if appVersion == "" {
		return nil, fmt.Errorf("catalogue: missing app version")
	}
	needed, err := compareCatalogueVersions(appVersion, c.MinVersion)
	if err != nil {
		return nil, err
	}
	if needed < 0 {
		return nil, ErrCatalogueNeedsNewerApp
	}
	if err := validateCatalogueEntries(&c); err != nil {
		return nil, err
	}
	if len(opts.Previous) > 0 {
		prevFiles := make(map[string]string, len(opts.Previous))
		for i := range opts.Previous {
			p := &opts.Previous[i]
			d, err := manifest.Digest(&p.Manifest)
			if err != nil {
				return nil, fmt.Errorf("%w: previous entry %s: %v", ErrCatalogueInvalid, p.ID, err)
			}
			prevFiles[p.ID] = d
		}
		for i := range c.Entries {
			e := &c.Entries[i]
			if old, ok := prevFiles[e.ID]; ok {
				d, err := manifest.Digest(&e.Manifest)
				if err != nil {
					return nil, fmt.Errorf("%w: entry %s: %v", ErrCatalogueInvalid, e.ID, err)
				}
				if d != old {
					return nil, fmt.Errorf("%w: %s", ErrCatalogueIDConflict, e.ID)
				}
			}
		}
	}
	return &c, nil
}

// CataloguePath returns the saved signed catalogue path for a state dir.
func CataloguePath(stateDir string) string {
	return filepath.Join(stateDir, CatalogueFile)
}

// RetiredCataloguePath returns the local carry-over file for entries omitted
// from a newer signed list.
func RetiredCataloguePath(stateDir string) string {
	return filepath.Join(stateDir, CatalogueRetiredFile)
}

type retiredCatalogue struct {
	V       int     `json:"v"`
	Entries []Entry `json:"entries"`
}

func loadRetiredEntries(path string) []Entry {
	raw, err := readCatalogueFile(path)
	if err != nil {
		return nil
	}
	var rc retiredCatalogue
	if json.Unmarshal(raw, &rc) != nil || rc.V != 0 || len(rc.Entries) > 10000 {
		return nil
	}
	seen := map[string]bool{}
	var out []Entry
	for _, e := range rc.Entries {
		if strings.TrimSpace(e.ID) == "" || seen[e.ID] || manifest.Validate(&e.Manifest) != nil {
			continue
		}
		seen[e.ID] = true
		e.Retired = true
		out = append(out, e)
	}
	return out
}

func saveRetiredEntries(path string, entries []Entry) error {
	if len(entries) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(retiredCatalogue{V: 0, Entries: entries})
	if err != nil {
		return err
	}
	return securefile.Write(path, raw)
}

func mergeRetired(entries, retired []Entry) []Entry {
	if len(retired) == 0 {
		return entries
	}
	out := cloneEntries(entries)
	present := make(map[string]bool, len(out))
	for _, e := range out {
		present[e.ID] = true
	}
	for _, e := range retired {
		if present[e.ID] {
			continue
		}
		present[e.ID] = true
		e.Retired = true
		out = append(out, e)
	}
	return out
}

func readCatalogueFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrCatalogueInvalid
	}
	if info.Size() > MaxCatalogueBytes {
		return nil, ErrCatalogueTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxCatalogueBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxCatalogueBytes {
		return nil, ErrCatalogueTooLarge
	}
	return raw, nil
}

// SaveCatalogue writes a verified envelope atomically and synced, owner-only.
func SaveCatalogue(path string, raw []byte) error {
	if len(raw) > MaxCatalogueBytes {
		return ErrCatalogueTooLarge
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return securefile.Write(path, raw)
}

func cloneEntries(in []Entry) []Entry {
	return append([]Entry(nil), in...)
}

// ChooseCatalogue picks the signed list when its serial is higher than the
// built-in serial, otherwise the built-in list. Entries missing from the
// chosen list are kept with Retired set so downloaded files stay visible and
// deletable; a catalogue never deletes files.
func ChooseCatalogue(builtin []Entry, builtinSerial uint64, signed *Catalogue) ([]Entry, uint64) {
	chosen, loser := builtin, []Entry(nil)
	serial := builtinSerial
	if signed != nil {
		if signed.Serial > builtinSerial {
			chosen, serial, loser = signed.Entries, signed.Serial, builtin
		} else {
			loser = signed.Entries
		}
	}
	out := cloneEntries(chosen)
	present := make(map[string]bool, len(out))
	for _, e := range out {
		present[e.ID] = true
	}
	for _, e := range loser {
		if present[e.ID] {
			continue
		}
		present[e.ID] = true
		e.Retired = true
		out = append(out, e)
	}
	return out, serial
}

// LoadStartupCatalogue chooses between the built-in list and the saved signed
// catalogue. A missing, damaged, too large or untrusted file falls back to the
// built-in list. With no pinned keys nothing is read.
func LoadStartupCatalogue(builtin []Entry, builtinSerial uint64, stateDir string, keys []provenance.SignerKeys, appVersion string) ([]Entry, uint64) {
	if len(keys) == 0 || stateDir == "" {
		return cloneEntries(builtin), builtinSerial
	}
	chosen, serial := cloneEntries(builtin), builtinSerial
	if raw, err := readCatalogueFile(CataloguePath(stateDir)); err == nil {
		if c, verr := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{
			Keys:       keys,
			AppVersion: appVersion,
			Previous:   builtin,
		}); verr == nil {
			chosen, serial = ChooseCatalogue(builtin, builtinSerial, c)
		}
	}
	chosen = mergeRetired(chosen, loadRetiredEntries(RetiredCataloguePath(stateDir)))
	return chosen, serial
}

type startupCatalogueConfig struct {
	stateDir   string
	keys       []provenance.SignerKeys
	appVersion string
}

var startupCatalogue startupCatalogueConfig

// ActivateSavedCatalogue makes Load choose between the built-in list and the
// saved signed catalogue in stateDir at process start. Call before Load.
func ActivateSavedCatalogue(stateDir string, keys []provenance.SignerKeys, appVersion string) {
	startupCatalogue = startupCatalogueConfig{
		stateDir:   stateDir,
		keys:       append([]provenance.SignerKeys(nil), keys...),
		appVersion: appVersion,
	}
}

// RefreshConfig configures one signed catalogue fetch from the project mirror.
type RefreshConfig struct {
	URL           string
	Path          string
	Keys          []provenance.SignerKeys
	AppVersion    string
	Client        *http.Client
	Builtin       []Entry
	BuiltinSerial uint64
}

// RefreshResult reports what a catalogue refresh did.
type RefreshResult struct {
	Updated bool   `json:"updated"`
	Serial  uint64 `json:"serial"`
	Entries int    `json:"entries"`
}

func fetchCatalogueBytes(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("catalogue: invalid URL")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalogue fetch: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > MaxCatalogueBytes {
		return nil, ErrCatalogueTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxCatalogueBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxCatalogueBytes {
		return nil, ErrCatalogueTooLarge
	}
	return raw, nil
}

// RefreshCatalogue fetches the signed catalogue over HTTPS, verifies it against
// the pinned keys and newest serial, and saves it atomically for the next
// start. Any failure leaves the existing saved file untouched. No cookies,
// body or model information are sent (only a GET of the fixed URL).
func RefreshCatalogue(ctx context.Context, cfg RefreshConfig) (RefreshResult, error) {
	if len(cfg.Keys) == 0 {
		return RefreshResult{}, ErrCatalogueDisabled
	}
	if cfg.URL == "" {
		cfg.URL = DefaultCatalogueURL
	}
	if cfg.Path == "" {
		return RefreshResult{}, fmt.Errorf("catalogue: missing save path")
	}
	builtin := cfg.Builtin
	builtinSerial := cfg.BuiltinSerial
	if builtin == nil {
		var err error
		builtin, err = loadBuiltin()
		if err != nil {
			return RefreshResult{}, err
		}
		if builtinSerial == 0 {
			builtinSerial = BuiltinSerial
		}
	}
	current := cloneEntries(builtin)
	currentSerial := builtinSerial
	var currentPayload []byte
	if rawSaved, err := readCatalogueFile(cfg.Path); err == nil {
		if saved, verr := VerifyCatalogueBytes(rawSaved, VerifyCatalogueOptions{
			Keys:       cfg.Keys,
			AppVersion: cfg.AppVersion,
			Previous:   builtin,
		}); verr == nil && saved.Serial > builtinSerial {
			current, currentSerial = ChooseCatalogue(builtin, builtinSerial, saved)
			currentPayload, _ = manifest.CanonicalJSON(saved)
		}
	}
	raw, err := fetchCatalogueBytes(ctx, cfg.Client, cfg.URL)
	if err != nil {
		return RefreshResult{}, err
	}
	fetched, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{
		Keys:       cfg.Keys,
		AppVersion: cfg.AppVersion,
		MinSerial:  currentSerial,
		Previous:   current,
	})
	if err != nil {
		return RefreshResult{}, err
	}
	if fetched.Serial == currentSerial {
		payload, _ := manifest.CanonicalJSON(fetched)
		if currentPayload != nil && bytes.Equal(payload, currentPayload) {
			return RefreshResult{Updated: false, Serial: fetched.Serial, Entries: len(fetched.Entries)}, nil
		}
		return RefreshResult{}, ErrCatalogueSerialConflict
	}
	// Keep entries omitted from the new list as retired so their local files
	// stay visible, usable and deletable.
	stateDir := filepath.Dir(cfg.Path)
	retiredPath := RetiredCataloguePath(stateDir)
	fetchedIDs := make(map[string]bool, len(fetched.Entries))
	for _, e := range fetched.Entries {
		fetchedIDs[e.ID] = true
	}
	retired := loadRetiredEntries(retiredPath)
	seenRetired := make(map[string]bool, len(retired))
	for _, e := range retired {
		seenRetired[e.ID] = true
	}
	for _, e := range current {
		if fetchedIDs[e.ID] || seenRetired[e.ID] {
			continue
		}
		seenRetired[e.ID] = true
		e.Retired = true
		retired = append(retired, e)
	}
	if err := saveRetiredEntries(retiredPath, retired); err != nil {
		return RefreshResult{}, err
	}
	if err := SaveCatalogue(cfg.Path, raw); err != nil {
		return RefreshResult{}, err
	}
	return RefreshResult{Updated: true, Serial: fetched.Serial, Entries: len(fetched.Entries)}, nil
}
