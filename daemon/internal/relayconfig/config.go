// Package relayconfig validates relay operator configuration and role
// certificates from 13-relay-operator-runbook.md / 12 §2.1: pinned-root
// relay-only role certificates with revocations, distinct per-node keys,
// strict config fields/retention/privacy policy metadata, and split-trust
// fail-closed checks (relay operators must be independent of compute/donor
// operators and at least two independent relays are required for unlinkability).
package relayconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

const (
	SchemaVersion  = 0
	MaxRelays      = 16
	MaxRevocations = 8
	MaxRunners     = 7 // runbook starting retention target <=7 days
	maxConfigBytes = 1 << 20
)

var (
	ErrInvalidConfig = errors.New("relayconfig: invalid config")
	ErrInvalidRelay  = errors.New("relayconfig: invalid relay entry")
	ErrRoleCert      = errors.New("relayconfig: relay role certificate rejected")
	ErrDuplicate     = errors.New("relayconfig: duplicate relay id/url/node key")
	ErrSplitTrust    = errors.New("relayconfig: relay/compute split-trust or independence failed")
)

var (
	idRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	nameRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/-]{0,63}$`)
	operatorRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

type RelayEntry struct {
	ID             string                 `json:"id"`
	Name           string                 `json:"name"`
	Operator       string                 `json:"operator"`
	URL            string                 `json:"url"`
	RoleCert       *provenance.Envelope   `json:"role_cert"`
	Revocations    []*provenance.Envelope `json:"revocations,omitempty"`
	RetentionDays  int                    `json:"retention_days"`
	PrivacyNoteURL string                 `json:"privacy_note_url"`
	Contact        string                 `json:"contact"`
}

type Config struct {
	Schema int          `json:"schema"`
	Relays []RelayEntry `json:"relays"`
}

type VerifiedRelay struct {
	Entry       RelayEntry
	Certificate *rolecert.VerifiedCertificate
	NodeKeyID   string
}

func safeContact(s string) bool {
	if len(s) == 0 || len(s) > 200 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func validHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return false
	}
	return true
}

func validRelayURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "wss") || u.Host == "" || u.User != nil {
		return false
	}
	return true
}

func validateEntryFields(e RelayEntry) error {
	if !idRE.MatchString(e.ID) || !nameRE.MatchString(e.Name) || !operatorRE.MatchString(e.Operator) ||
		!validRelayURL(e.URL) || e.RoleCert == nil || len(e.Revocations) > MaxRevocations ||
		e.RetentionDays < 1 || e.RetentionDays > MaxRunners || !validHTTPS(e.PrivacyNoteURL) || !safeContact(e.Contact) {
		return ErrInvalidRelay
	}
	for _, rev := range e.Revocations {
		if rev == nil {
			return ErrInvalidRelay
		}
	}
	return nil
}

// ParseConfig strict-decodes relay config JSON; unknown fields, trailing data,
// missing required metadata and oversized files fail closed.
func ParseConfig(raw []byte) (*Config, error) {
	if len(raw) == 0 || len(raw) > maxConfigBytes {
		return nil, ErrInvalidConfig
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, ErrInvalidConfig
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidConfig
	}
	if c.Schema != SchemaVersion || len(c.Relays) == 0 || len(c.Relays) > MaxRelays {
		return nil, ErrInvalidConfig
	}
	return &c, nil
}

// LoadConfigFile reads a relay config JSON file.
func LoadConfigFile(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(raw)
}

// ValidateConfig verifies every relay role certificate/revocation against
// pinned operator roots and rejects duplicate IDs/URLs/node keys. Relay role
// certificates must be role=relay, privacy_class=relay-only and include a
// relay/setup capability.
func ValidateConfig(c *Config, roots []rolecert.Root, now time.Time) ([]VerifiedRelay, error) {
	if c == nil || c.Schema != SchemaVersion || len(c.Relays) == 0 || len(c.Relays) > MaxRelays || len(roots) == 0 {
		return nil, ErrInvalidConfig
	}
	if now.IsZero() {
		now = time.Now()
	}
	ids := map[string]bool{}
	urls := map[string]bool{}
	nodeKeys := map[string]bool{}
	out := make([]VerifiedRelay, 0, len(c.Relays))
	for _, entry := range c.Relays {
		if err := validateEntryFields(entry); err != nil {
			return nil, err
		}
		if ids[entry.ID] || urls[strings.ToLower(strings.TrimSuffix(entry.URL, "/"))] {
			return nil, ErrDuplicate
		}
		ids[entry.ID] = true
		urls[strings.ToLower(strings.TrimSuffix(entry.URL, "/"))] = true
		cert, err := rolecert.VerifyCertificateWithRevocations(entry.RoleCert, roots, entry.Revocations, now)
		if err != nil {
			return nil, ErrRoleCert
		}
		if cert.Certificate.Role != rolecert.RoleRelay || cert.Certificate.PrivacyClass != rolecert.PrivacyRelayOnly {
			return nil, ErrRoleCert
		}
		capable := false
		for _, cap := range cert.Certificate.Capabilities {
			if cap == "setup" || cap == "inference" || cap == "relay" {
				capable = true
				break
			}
		}
		if !capable {
			return nil, ErrRoleCert
		}
		nodeKeyID := cert.NodeKeyID()
		if nodeKeys[nodeKeyID] {
			return nil, ErrDuplicate
		}
		nodeKeys[nodeKeyID] = true
		out = append(out, VerifiedRelay{Entry: entry, Certificate: cert, NodeKeyID: nodeKeyID})
	}
	return out, nil
}

// ValidateUnlinkableSplitTrust enforces runbook/08 §5 split-trust: at least two
// independent relays with at least two distinct operators, and no relay
// operator also listed as a compute/donor operator.
func ValidateUnlinkableSplitTrust(relays []VerifiedRelay, computeOperators []string) error {
	if len(relays) < 2 {
		return ErrSplitTrust
	}
	operators := map[string]bool{}
	compute := map[string]bool{}
	for _, op := range computeOperators {
		if !operatorRE.MatchString(op) {
			return ErrSplitTrust
		}
		compute[op] = true
	}
	for _, r := range relays {
		operators[r.Entry.Operator] = true
		if compute[r.Entry.Operator] {
			return ErrSplitTrust
		}
	}
	if len(operators) < 2 {
		return ErrSplitTrust
	}
	return nil
}

// canonicalRelayURL normalizes relay URLs for config matching. wss is treated
// as the TLS web-transport equivalent of https; scheme/host case, default port
// 443 and trailing path slashes are normalized. Userinfo/query/fragment are
// rejected so one config entry cannot be abused to match another endpoint.
func canonicalRelayURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "wss") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", ErrInvalidRelay
	}
	u.Scheme = "https"
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", ErrInvalidRelay
	}
	port := u.Port()
	if port != "" && port != "443" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	u.Host = host
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "/" {
		u.Path = ""
	}
	return u.String(), nil
}

// Verifier wraps a parsed relay config and pinned roots for request-time
// revalidation of relay role certificates, revocations and expiry.
type Verifier struct {
	cfg   *Config
	roots []rolecert.Root
}

// NewVerifier validates the static config shape/pinned roots and returns a
// verifier whose AllowsURL/Verify methods fail closed on invalid, expired,
// revoked or untrusted certificates.
func NewVerifier(c *Config, roots []rolecert.Root) (*Verifier, error) {
	if c == nil || c.Schema != SchemaVersion || len(c.Relays) == 0 || len(c.Relays) > MaxRelays || len(roots) == 0 {
		return nil, ErrInvalidConfig
	}
	if _, err := rolecert.NewRouteVerifier(roots, nil, nil); err != nil {
		return nil, ErrInvalidConfig
	}
	ids := map[string]bool{}
	urls := map[string]bool{}
	for _, entry := range c.Relays {
		if err := validateEntryFields(entry); err != nil {
			return nil, err
		}
		canon, err := canonicalRelayURL(entry.URL)
		if err != nil {
			return nil, err
		}
		if ids[entry.ID] || urls[canon] {
			return nil, ErrDuplicate
		}
		ids[entry.ID] = true
		urls[canon] = true
	}
	cp := *c
	cp.Relays = append([]RelayEntry(nil), c.Relays...)
	return &Verifier{cfg: &cp, roots: append([]rolecert.Root(nil), roots...)}, nil
}

// LoadVerifier loads a strict relay config file and pinned operator roots.
func LoadVerifier(configPath, rootsPath string) (*Verifier, error) {
	cfg, err := LoadConfigFile(configPath)
	if err != nil {
		return nil, err
	}
	roots, err := rolecert.LoadRootsFile(rootsPath)
	if err != nil {
		return nil, err
	}
	return NewVerifier(cfg, roots)
}

// Verify revalidates all relay certificates/revocations at now.
func (v *Verifier) Verify(now time.Time) ([]VerifiedRelay, error) {
	if v == nil || v.cfg == nil {
		return nil, ErrInvalidConfig
	}
	return ValidateConfig(v.cfg, v.roots, now)
}

// AllowsURL reports whether rawURL matches a configured relay whose role
// certificate and revocations are valid at now. Any invalid config/cert fails
// closed for that relay.
func (v *Verifier) AllowsURL(rawURL string, now time.Time) bool {
	if v == nil || v.cfg == nil {
		return false
	}
	target, err := canonicalRelayURL(rawURL)
	if err != nil {
		return false
	}
	for _, entry := range v.cfg.Relays {
		canon, err := canonicalRelayURL(entry.URL)
		if err != nil || canon != target {
			continue
		}
		_, err = ValidateConfig(&Config{Schema: v.cfg.Schema, Relays: []RelayEntry{entry}}, v.roots, now)
		return err == nil
	}
	return false
}
