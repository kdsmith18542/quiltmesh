// qm-requests-admin is a maintainer CLI for the metadata-only request board:
// reports queue, review patches and tombstone-to-request automation. It uses a
// separate 0600 admin bearer token file and never prints the token.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/requests"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const maxResponseBytes = 4 << 20

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "qm-requests-admin:", err)
		os.Exit(1)
	}
}

type adminCLI struct {
	base  string
	token string
	http  *http.Client
}

func readAdminToken(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("admin token file is required")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || !securefile.Private(path, st) {
		return "", fmt.Errorf("admin token file must be a private 0600 regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("admin token file is empty")
	}
	return tok, nil
}

func validateBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("invalid requests URL")
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if !(strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())) {
			return "", errors.New("plain http is only allowed for loopback development URLs")
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

func newAdminCLI(baseURL, tokenPath string) (*adminCLI, error) {
	token, err := readAdminToken(tokenPath)
	if err != nil {
		return nil, err
	}
	base, err := validateBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	return &adminCLI{base: base, token: token, http: &http.Client{Timeout: 15 * time.Second}}, nil
}

func (c *adminCLI) do(method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, errors.New("response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, errors.New(e.Error)
	}
	return raw, nil
}

func pretty(raw []byte) (string, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return "", errors.New("invalid server response JSON")
	}
	return out.String() + "\n", nil
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: qm-requests-admin <reports|patch|tombstone> [flags]")
	}
	switch args[0] {
	case "reports":
		return runReports(args[1:], stdout)
	case "patch":
		return runPatch(args[1:], stdout)
	case "tombstone":
		return runTombstone(args[1:], stdout)
	default:
		return errors.New("usage: qm-requests-admin <reports|patch|tombstone> [flags]")
	}
}

func addCommonFlags(fs *flag.FlagSet) (baseURL, tokenPath *string) {
	fs.SetOutput(io.Discard)
	baseURL = fs.String("url", "https://requests.quiltmesh.com", "qm-requests base URL")
	tokenPath = fs.String("admin-token-file", os.Getenv("QUILTMESH_REQUESTS_ADMIN_TOKEN_FILE"), "0600 file with admin bearer token")
	return
}

func runReports(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("reports", flag.ContinueOnError)
	baseURL, tokenPath := addCommonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cli, err := newAdminCLI(*baseURL, *tokenPath)
	if err != nil {
		return err
	}
	raw, err := cli.do(http.MethodGet, "/v0/admin/reports", nil)
	if err != nil {
		return err
	}
	text, err := pretty(raw)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, text)
	return err
}

func runPatch(args []string, stdout io.Writer) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("patch: request id is required before flags")
	}
	id := args[0]
	if len(id) == 0 || len(id) > 64 {
		return errors.New("patch: invalid request id")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return errors.New("patch: invalid request id")
		}
	}
	fs := flag.NewFlagSet("patch", flag.ContinueOnError)
	baseURL, tokenPath := addCommonFlags(fs)
	status := fs.String("status", "", "new request status")
	statusNote := fs.String("status-note", "", "public reviewer status note")
	duplicateOf := fs.String("duplicate-of", "", "canonical request id for duplicate status")
	var manifests []string
	fs.Func("manifest", "linked manifest digest man:<hex> (repeatable)", func(v string) error {
		if strings.TrimSpace(v) != "" {
			manifests = append(manifests, strings.TrimSpace(v))
		}
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	body := map[string]any{}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["status"] {
		body["status"] = *status
	}
	if set["status-note"] {
		body["statusNote"] = *statusNote
	}
	if set["duplicate-of"] {
		body["duplicateOf"] = *duplicateOf
	}
	if set["manifest"] {
		refs := make([]requests.ManifestRef, 0, len(manifests))
		for _, m := range manifests {
			refs = append(refs, requests.ManifestRef{Manifest: m})
		}
		body["manifests"] = refs
	}
	if len(body) == 0 {
		return errors.New("patch: no fields to update")
	}
	cli, err := newAdminCLI(*baseURL, *tokenPath)
	if err != nil {
		return err
	}
	raw, err := cli.do(http.MethodPatch, "/v0/requests/"+url.PathEscape(id), body)
	if err != nil {
		return err
	}
	text, err := pretty(raw)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, text)
	return err
}

func runTombstone(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("tombstone", flag.ContinueOnError)
	baseURL, tokenPath := addCommonFlags(fs)
	manifest := fs.String("manifest", "", "tombstoned manifest digest man:<hex>")
	note := fs.String("note", "", "optional public status note")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*manifest) == "" {
		return errors.New("tombstone: -manifest is required")
	}
	body := map[string]any{"manifest": strings.TrimSpace(*manifest)}
	if *note != "" {
		body["note"] = *note
	}
	cli, err := newAdminCLI(*baseURL, *tokenPath)
	if err != nil {
		return err
	}
	raw, err := cli.do(http.MethodPost, "/v0/admin/tombstone", body)
	if err != nil {
		return err
	}
	text, err := pretty(raw)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, text)
	return err
}
