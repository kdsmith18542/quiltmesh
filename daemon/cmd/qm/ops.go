package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relayconfig"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/update"
)

const maxOpsConfigBytes = 256 << 10

var opsServiceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@_.-]{0,127}$`)

type opsTrustConfig struct {
	OperatorRoots     string   `json:"operatorRoots,omitempty"`
	RoleCertificate   string   `json:"roleCertificate,omitempty"`
	Revocations       []string `json:"revocations,omitempty"`
	RelayConfig       string   `json:"relayConfig,omitempty"`
	UpdateRoots       string   `json:"updateRoots,omitempty"`
	TransparencyRoots string   `json:"transparencyRoots,omitempty"`
}

type opsConfig struct {
	V          int             `json:"v"`
	TrackerURL string          `json:"trackerUrl,omitempty"`
	HealthURLs []string        `json:"healthUrls,omitempty"`
	Services   []string        `json:"services,omitempty"`
	Trust      *opsTrustConfig `json:"trust,omitempty"`
}

func validOpsURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		return host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
	}
	return false
}

func validateOpsConfig(c *opsConfig) error {
	if c == nil || c.V != 0 {
		return errors.New("unsupported operator config version")
	}
	if c.TrackerURL != "" && !validOpsURL(c.TrackerURL) {
		return errors.New("trackerUrl must be HTTPS (or loopback HTTP)")
	}
	revocationCount := 0
	if c.Trust != nil {
		revocationCount = len(c.Trust.Revocations)
	}
	if len(c.HealthURLs) > 32 || len(c.Services) > 32 || revocationCount > 32 {
		return errors.New("operator config has too many entries")
	}
	for _, raw := range c.HealthURLs {
		if !validOpsURL(raw) {
			return errors.New("healthUrls entries must be HTTPS (or loopback HTTP)")
		}
	}
	for _, unit := range c.Services {
		if !opsServiceRE.MatchString(unit) {
			return fmt.Errorf("invalid service name %q", unit)
		}
	}
	t := c.Trust
	if t != nil {
		for _, path := range append([]string{t.OperatorRoots, t.RoleCertificate, t.RelayConfig, t.UpdateRoots, t.TransparencyRoots}, t.Revocations...) {
			if strings.ContainsRune(path, 0) || strings.HasPrefix(path, "-") {
				return errors.New("invalid trust file path")
			}
		}
	}
	return nil
}

func loadOpsConfig(path string) (*opsConfig, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("operator config path is empty")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read operator config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("operator config must be a regular file")
	}
	if !securefile.Private(path, info) {
		return nil, errors.New("operator config must be readable by its owner only (0600)")
	}
	if info.Size() > maxOpsConfigBytes {
		return nil, errors.New("operator config is too large")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read operator config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg opsConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.New("invalid operator config JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after operator config")
	}
	if err := validateOpsConfig(&cfg); err != nil {
		return nil, err
	}
	if cfg.TrackerURL == "" && len(cfg.HealthURLs) == 0 && len(cfg.Services) == 0 && cfg.Trust == nil {
		return nil, errors.New("operator config has nothing configured")
	}
	return &cfg, nil
}

func parseOpsConfigFlag(inv *invocation, name string) (string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	cfg := fs.String("config", "", "0600 operator config JSON file")
	pos, err := parseFlags(fs, inv.args)
	if err != nil {
		return "", err
	}
	if len(pos) != 0 {
		return "", failf(exitUsage, "%s takes no arguments", name)
	}
	path := strings.TrimSpace(*cfg)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("QUILTMESH_OPS_CONFIG"))
	}
	if path == "" {
		return "", failf(exitUsage, "%s needs --config FILE (or QUILTMESH_OPS_CONFIG)", name)
	}
	if strings.ContainsRune(path, 0) || strings.HasPrefix(path, "-") {
		return "", failf(exitUsage, "invalid operator config path")
	}
	return path, nil
}

type opsSandbox struct {
	Platform string `json:"platform"`
	Mode     string `json:"mode"`
	Layers   []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Reason string `json:"reason,omitempty"`
	} `json:"layers"`
}

type opsStatusData struct {
	Version       string                 `json:"version"`
	Mode          string                 `json:"mode"`
	Sandbox       json.RawMessage        `json:"sandbox,omitempty"`
	Sharing       store.DonationSettings `json:"sharing"`
	Help          *help                  `json:"help,omitempty"`
	Capacity      *capacity              `json:"capacity,omitempty"`
	CapacityError string                 `json:"capacityError,omitempty"`
}

func runOpsNodeStatus(inv *invocation) (*result, error) {
	cfgPath, err := parseOpsConfigFlag(inv, "ops node status")
	if err != nil {
		return nil, err
	}
	if _, err := loadOpsConfig(cfgPath); err != nil {
		return nil, failf(exitUsage, "%v", err)
	}
	var raw struct {
		Version string                 `json:"version"`
		Mode    string                 `json:"mode"`
		Sandbox json.RawMessage        `json:"sandbox"`
		Sharing store.DonationSettings `json:"sharing"`
		Help    *help                  `json:"help"`
	}
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/status", nil, &raw); err != nil {
		return nil, err
	}
	data := opsStatusData{Version: raw.Version, Mode: raw.Mode, Sandbox: raw.Sandbox, Sharing: raw.Sharing, Help: raw.Help}
	if inv.c != nil {
		var cap capacity
		err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/shared/capacity", nil, &cap)
		if err != nil {
			if !isNotFound(err) {
				data.CapacityError = err.Error()
			}
		} else {
			known, _ := chainplan.Models()
			for i := range cap.Models {
				m := &cap.Models[i]
				m.ID = ""
				for _, k := range known {
					if k.Manifest == m.Manifest {
						m.ID = k.ID
						break
					}
				}
			}
			data.Capacity = &cap
		}
	}
	return &result{data, func(w io.Writer) {
		table(w, func(row func(...string)) {
			row("Daemon", fmt.Sprintf("%s (%s)", data.Version, data.Mode))
			if len(data.Sandbox) > 0 {
				var sb opsSandbox
				if json.Unmarshal(data.Sandbox, &sb) == nil {
					if sb.Platform != "" || sb.Mode != "" {
						row("Sandbox", strings.TrimSpace(sb.Platform+" "+sb.Mode))
					}
					for _, layer := range sb.Layers {
						detail := layer.Status
						if layer.Reason != "" {
							detail += " (" + layer.Reason + ")"
						}
						row("Layer", layer.Name+": "+detail)
					}
				}
			}
			row("Shared mode", onOff(data.Sharing.SharedMode))
			row("Share of this computer", fmt.Sprintf("%d%%", data.Sharing.SharePct))
			if text := describeHelp(data.Help); text != "" {
				row("Helping", text)
			}
		})
		if data.Capacity != nil {
			fmt.Fprintln(w)
			capacityText(w, *data.Capacity)
		} else if data.CapacityError != "" {
			fmt.Fprintf(w, "\nCapacity unavailable: %s\n", data.CapacityError)
		}
	}}, nil
}

func capacityText(w io.Writer, got capacity) {
	table(w, func(row func(...string)) {
		row("MODEL", "LAYERS", "STATE")
		for _, m := range got.Models {
			id := m.ID
			if id == "" {
				id = "unknown model"
			}
			row(id, fmt.Sprintf("%d of %d", m.Covered, m.Layers), describeCapacity(m))
		}
	})
	d := got.Donors
	fmt.Fprintf(w, "\nDonors: %d helping, %d busy, %d getting a piece, %d waiting\n", d.Helping, d.Busy, d.Fetching, d.Waiting)
}

var localServiceActive = func(ctx context.Context, unit string) (bool, string) {
	out, err := exec.CommandContext(ctx, "systemctl", "is-active", unit).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			text = err.Error()
		}
		return false, text
	}
	return text == "active", text
}

func runOpsNodeHealth(inv *invocation) (*result, error) {
	cfgPath, err := parseOpsConfigFlag(inv, "ops node health")
	if err != nil {
		return nil, err
	}
	cfg, err := loadOpsConfig(cfgPath)
	if err != nil {
		return nil, failf(exitUsage, "%v", err)
	}
	if len(cfg.HealthURLs) == 0 && len(cfg.Services) == 0 {
		return nil, failf(exitUsage, "operator config has no healthUrls or services")
	}
	hc := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var checks []check
	code := 0
	add := func(name string, ok bool, detail string) {
		checks = append(checks, check{name, ok, detail})
		if !ok && code == 0 {
			code = exitFailed
		}
	}
	for _, raw := range cfg.HealthURLs {
		req, err := http.NewRequestWithContext(inv.ctx, http.MethodGet, raw, nil)
		if err != nil {
			add(raw, false, "invalid URL")
			continue
		}
		resp, err := hc.Do(req)
		if err != nil {
			add(raw, false, opErr(err))
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			add(raw, true, fmt.Sprintf("HTTP %d", resp.StatusCode))
		} else {
			add(raw, false, fmt.Sprintf("HTTP %d", resp.StatusCode))
		}
	}
	for _, unit := range cfg.Services {
		ok, detail := localServiceActive(inv.ctx, unit)
		add(unit, ok, detail)
	}
	inv.code = code
	return &result{map[string]any{"checks": checks}, func(w io.Writer) {
		table(w, func(row func(...string)) {
			for _, c := range checks {
				mark := "ok"
				if !c.OK {
					mark = "PROBLEM"
				}
				row(mark, c.Name, c.Detail)
			}
		})
	}}, nil
}

// opErr strips local details from network errors while keeping a useful short
// reason for the operator.
func opErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

func runOpsCapacity(inv *invocation) (*result, error) {
	cfgPath, err := parseOpsConfigFlag(inv, "ops capacity")
	if err != nil {
		return nil, err
	}
	cfg, err := loadOpsConfig(cfgPath)
	if err != nil {
		return nil, failf(exitUsage, "%v", err)
	}
	if cfg.TrackerURL == "" {
		return nil, failf(exitUsage, "operator config has no trackerUrl")
	}
	client := tracker.NewClient(cfg.TrackerURL, &http.Client{Timeout: 10 * time.Second})
	raw, err := client.Capacity(inv.ctx)
	if err != nil {
		return nil, failf(exitFailed, "tracker capacity unavailable: %v", opErr(err))
	}
	var got capacity
	b, _ := json.Marshal(raw)
	_ = json.Unmarshal(b, &got)
	known, _ := chainplan.Models()
	for i := range got.Models {
		m := &got.Models[i]
		m.ID = ""
		for _, k := range known {
			if k.Manifest == m.Manifest {
				m.ID = k.ID
				break
			}
		}
	}
	return &result{got, func(w io.Writer) { capacityText(w, got) }}, nil
}

func runOpsTrustVerify(inv *invocation) (*result, error) {
	cfgPath, err := parseOpsConfigFlag(inv, "ops trust verify")
	if err != nil {
		return nil, err
	}
	cfg, err := loadOpsConfig(cfgPath)
	if err != nil {
		return nil, failf(exitUsage, "%v", err)
	}
	checks, code := opsTrustChecks(cfg, time.Now())
	if len(checks) == 0 {
		return nil, failf(exitUsage, "operator config has no trust files")
	}
	inv.code = code
	return &result{map[string]any{"checks": checks}, func(w io.Writer) {
		table(w, func(row func(...string)) {
			for _, c := range checks {
				mark := "ok"
				if !c.OK {
					mark = "PROBLEM"
				}
				row(mark, c.Name, c.Detail)
			}
		})
	}}, nil
}

func opsTrustChecks(cfg *opsConfig, now time.Time) ([]check, int) {
	var checks []check
	code := 0
	add := func(name string, ok bool, detail string) {
		checks = append(checks, check{name, ok, detail})
		if !ok && code == 0 {
			code = exitFailed
		}
	}
	t := cfg.Trust
	if t == nil {
		return checks, code
	}
	hasAny := t.OperatorRoots != "" || t.RoleCertificate != "" || len(t.Revocations) > 0 ||
		t.RelayConfig != "" || t.UpdateRoots != "" || t.TransparencyRoots != ""
	if !hasAny {
		return checks, code
	}
	var roots []rolecert.Root
	rootsOK := false
	if t.OperatorRoots != "" {
		loaded, err := rolecert.LoadRootsFile(t.OperatorRoots)
		if err != nil {
			add("operator roots", false, err.Error())
		} else {
			roots = loaded
			rootsOK = true
			add("operator roots", true, fmt.Sprintf("%d root(s)", len(roots)))
		}
	} else if t.RoleCertificate != "" || len(t.Revocations) > 0 || t.RelayConfig != "" {
		add("operator roots", false, "operatorRoots is required")
	}
	var revs []*provenance.Envelope
	revsOK := true
	if len(t.Revocations) > 0 {
		if !rootsOK {
			add("revocations", false, "operator roots unavailable")
			revsOK = false
		} else {
			for _, path := range t.Revocations {
				raw, err := os.ReadFile(path)
				if err != nil {
					add("revocations", false, err.Error())
					revsOK = false
					break
				}
				env, err := rolecert.DecodeEnvelope(raw)
				if err != nil {
					add("revocations", false, err.Error())
					revsOK = false
					break
				}
				revs = append(revs, env)
			}
			if revsOK {
				if _, err := rolecert.VerifyRevocations(revs, roots, now); err != nil {
					add("revocations", false, err.Error())
					revsOK = false
				} else {
					add("revocations", true, fmt.Sprintf("%d list(s)", len(revs)))
				}
			}
		}
	}
	if t.RoleCertificate != "" {
		if !rootsOK {
			add("role certificate", false, "operator roots unavailable")
		} else if !revsOK {
			add("role certificate", false, "revocations unavailable")
		} else {
			raw, err := os.ReadFile(t.RoleCertificate)
			if err != nil {
				add("role certificate", false, err.Error())
			} else if env, err := rolecert.DecodeEnvelope(raw); err != nil {
				add("role certificate", false, err.Error())
			} else if vc, err := rolecert.VerifyCertificateWithRevocations(env, roots, revs, now); err != nil {
				add("role certificate", false, err.Error())
			} else {
				add("role certificate", true, fmt.Sprintf("%s, serial %s", vc.Certificate.Role, vc.Certificate.Serial))
			}
		}
	}
	if t.RelayConfig != "" {
		if !rootsOK {
			add("relay config", false, "operator roots unavailable")
		} else {
			v, err := relayconfig.LoadVerifier(t.RelayConfig, t.OperatorRoots)
			if err != nil {
				add("relay config", false, err.Error())
			} else if relays, err := v.Verify(now); err != nil {
				add("relay config", false, err.Error())
			} else {
				add("relay config", true, fmt.Sprintf("%d relay(s)", len(relays)))
			}
		}
	}
	if t.UpdateRoots != "" {
		if keys, err := update.LoadKeysFile(t.UpdateRoots); err != nil {
			add("update roots", false, err.Error())
		} else {
			add("update roots", true, fmt.Sprintf("%d key(s)", len(keys)))
		}
	}
	if t.TransparencyRoots != "" {
		if roots, err := transparency.LoadRootsFile(t.TransparencyRoots); err != nil {
			add("transparency roots", false, err.Error())
		} else {
			add("transparency roots", true, fmt.Sprintf("%d log(s)", len(roots)))
		}
	}
	return checks, code
}

func runOpsConfigValidate(inv *invocation) (*result, error) {
	cfgPath, err := parseOpsConfigFlag(inv, "ops config validate")
	if err != nil {
		return nil, err
	}
	cfg, err := loadOpsConfig(cfgPath)
	if err != nil {
		return nil, failf(exitUsage, "%v", err)
	}
	checks := []check{{Name: "operator config", OK: true, Detail: "valid 0600 JSON"}}
	code := 0
	if cfg.Trust != nil {
		trustChecks, trustCode := opsTrustChecks(&opsConfig{V: cfg.V, Trust: &opsTrustConfig{
			OperatorRoots: cfg.Trust.OperatorRoots, RoleCertificate: cfg.Trust.RoleCertificate,
			Revocations: cfg.Trust.Revocations, RelayConfig: cfg.Trust.RelayConfig,
			UpdateRoots: cfg.Trust.UpdateRoots, TransparencyRoots: cfg.Trust.TransparencyRoots,
		}}, time.Now())
		checks = append(checks, trustChecks...)
		if trustCode != 0 {
			code = exitFailed
		}
	}
	if cfg.Trust == nil {
		// Validate referenced files only; no network and no state changes.
		checks = append(checks, check{Name: "trust files", OK: true, Detail: "none configured"})
	}
	inv.code = code
	return &result{map[string]any{"checks": checks}, func(w io.Writer) {
		table(w, func(row func(...string)) {
			for _, c := range checks {
				mark := "ok"
				if !c.OK {
					mark = "PROBLEM"
				}
				row(mark, c.Name, c.Detail)
			}
		})
	}}, nil
}
