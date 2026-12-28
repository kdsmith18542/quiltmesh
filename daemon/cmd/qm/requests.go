package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func anonymousBucket() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", failf(exitFailed, "could not make an anonymous bucket")
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("empty value")
	}
	*s = append(*s, strings.TrimSpace(v))
	return nil
}

type requestRecord struct {
	ID             string          `json:"id"`
	ModelName      string          `json:"modelName"`
	Class          string          `json:"class,omitempty"`
	Upstream       json.RawMessage `json:"upstream,omitempty"`
	License        json.RawMessage `json:"license,omitempty"`
	WantedVariants []string        `json:"wantedVariants,omitempty"`
	Notes          string          `json:"notes,omitempty"`
	Status         string          `json:"status,omitempty"`
	StatusNote     string          `json:"statusNote,omitempty"`
	Votes          int             `json:"votes"`
	CreatedAt      string          `json:"createdAt,omitempty"`
	UpdatedAt      string          `json:"updatedAt,omitempty"`
}

type requestList struct {
	Requests   []requestRecord `json:"requests"`
	NextCursor string          `json:"nextCursor,omitempty"`
}

func requestPath(id string) string {
	return "/api/requests/" + url.PathEscape(id)
}

func runRequestsList(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("requests list", flag.ContinueOnError)
	status := fs.String("status", "", "")
	q := fs.String("q", "", "")
	sortBy := fs.String("sort", "", "")
	limit := fs.Int("limit", 0, "")
	cursor := fs.String("cursor", "", "")
	pos, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 1 {
		return nil, failf(exitUsage, "requests list takes at most one status argument")
	}
	if len(pos) == 1 {
		if *status != "" {
			return nil, failf(exitUsage, "give the status as an argument or with --status, not both")
		}
		*status = pos[0]
	}
	if *limit < 0 {
		return nil, failf(exitUsage, "limit must be positive")
	}
	vals := url.Values{}
	if *status != "" {
		vals.Set("status", *status)
	}
	if *q != "" {
		vals.Set("q", *q)
	}
	if *sortBy != "" {
		if *sortBy != "votes" && *sortBy != "recent" {
			return nil, failf(exitUsage, "sort must be votes or recent")
		}
		vals.Set("sort", *sortBy)
	}
	if *limit > 0 {
		vals.Set("limit", strconv.Itoa(*limit))
	}
	if *cursor != "" {
		vals.Set("cursor", *cursor)
	}
	path := "/api/requests"
	if enc := vals.Encode(); enc != "" {
		path += "?" + enc
	}
	resp, err := inv.c.do(inv.ctx, false, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	var list requestList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, failf(exitUnavailable, "Quiltmesh's answer was not understood")
	}
	return &result{json.RawMessage(raw), func(w io.Writer) {
		if len(list.Requests) == 0 {
			fmt.Fprintln(w, "No requests found.")
			return
		}
		table(w, func(row func(...string)) {
			row("ID", "STATUS", "VOTES", "MODEL")
			for _, r := range list.Requests {
				row(r.ID, r.Status, strconv.Itoa(r.Votes), r.ModelName)
			}
		})
		if list.NextCursor != "" {
			fmt.Fprintf(w, "\nMore: --cursor %s\n", list.NextCursor)
		}
	}}, nil
}

func runRequestShow(inv *invocation) (*result, error) {
	resp, err := inv.c.do(inv.ctx, false, http.MethodGet, requestPath(inv.args[0]), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	var r requestRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, failf(exitUnavailable, "Quiltmesh's answer was not understood")
	}
	var upstream struct {
		Host   string `json:"host"`
		Repo   string `json:"repo"`
		Commit string `json:"commit"`
		File   string `json:"file"`
		URL    string `json:"url"`
	}
	var lic struct {
		SPDX        string `json:"spdx"`
		EvidenceURL string `json:"evidenceUrl"`
	}
	_ = json.Unmarshal(r.Upstream, &upstream)
	_ = json.Unmarshal(r.License, &lic)
	return &result{json.RawMessage(raw), func(w io.Writer) {
		fmt.Fprintf(w, "%s\n", printable(r.ModelName))
		table(w, func(row func(...string)) {
			row("ID", r.ID)
			row("Status", r.Status)
			if upstream.Host != "" {
				source := upstream.Host
				if upstream.Repo != "" {
					source += "/" + upstream.Repo
				}
				row("Upstream", source)
			}
			if lic.SPDX != "" {
				row("License", lic.SPDX)
			}
			if r.Class != "" {
				row("Class", r.Class)
			}
			row("Votes", strconv.Itoa(r.Votes))
			if len(r.WantedVariants) > 0 {
				row("Variants", strings.Join(r.WantedVariants, ", "))
			}
			if r.Notes != "" {
				row("Notes", r.Notes)
			}
			if r.StatusNote != "" {
				row("Review note", r.StatusNote)
			}
			if r.CreatedAt != "" {
				row("Created", r.CreatedAt)
			}
			if r.UpdatedAt != "" {
				row("Updated", r.UpdatedAt)
			}
		})
	}}, nil
}

func runRequestSubmit(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("requests submit", flag.ContinueOnError)
	model := fs.String("model", "", "")
	class := fs.String("class", "", "")
	host := fs.String("host", "", "")
	repo := fs.String("repo", "", "")
	commit := fs.String("commit", "", "")
	file := fs.String("file", "", "")
	rawURL := fs.String("url", "", "")
	license := fs.String("license", "", "")
	licenseURL := fs.String("license-url", "", "")
	notes := fs.String("notes", "", "")
	var variants stringList
	fs.Var(&variants, "variant", "")
	pos, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if len(pos) != 0 {
		return nil, failf(exitUsage, "requests submit takes flags only")
	}
	if strings.TrimSpace(*model) == "" || strings.TrimSpace(*host) == "" || strings.TrimSpace(*license) == "" {
		return nil, failf(exitUsage, "requests submit needs --model, --host and --license")
	}
	if *class != "" && *class != "chat" && *class != "embedding" {
		return nil, failf(exitUsage, "class must be chat or embedding")
	}
	bucket, err := anonymousBucket()
	if err != nil {
		return nil, err
	}
	upstream := map[string]string{"host": *host}
	for k, v := range map[string]string{"repo": *repo, "commit": *commit, "file": *file, "url": *rawURL} {
		if v != "" {
			upstream[k] = v
		}
	}
	lic := map[string]string{"spdx": *license}
	if *licenseURL != "" {
		lic["evidenceUrl"] = *licenseURL
	}
	wanted := make([]string, len(variants))
	copy(wanted, variants)
	body := map[string]any{
		"bucket": bucket, "modelName": *model, "class": *class,
		"upstream": upstream, "license": lic,
		"wantedVariants": wanted, "notes": *notes,
	}
	resp, err := inv.c.do(inv.ctx, false, http.MethodPost, "/api/requests", body, nil)
	if err != nil {
		return nil, err
	}
	status := resp.StatusCode
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	var r requestRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, failf(exitUnavailable, "Quiltmesh's answer was not understood")
	}
	merged := status == http.StatusOK
	data := map[string]any{"request": json.RawMessage(raw), "merged": merged}
	return &result{data, func(w io.Writer) {
		if merged {
			fmt.Fprintf(w, "Merged with existing request %s (%s)\n", r.ID, r.Status)
		} else {
			fmt.Fprintf(w, "Submitted request %s (%s)\n", r.ID, r.Status)
		}
	}}, nil
}

func runRequestVote(inv *invocation) (*result, error) {
	bucket, err := anonymousBucket()
	if err != nil {
		return nil, err
	}
	resp, err := inv.c.do(inv.ctx, false, http.MethodPost, requestPath(inv.args[0])+"/vote", map[string]string{"bucket": bucket}, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	var out struct {
		ID    string `json:"id"`
		Votes int    `json:"votes"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, failf(exitUnavailable, "Quiltmesh's answer was not understood")
	}
	return &result{json.RawMessage(raw), func(w io.Writer) {
		fmt.Fprintf(w, "Voted for %s (%d votes)\n", out.ID, out.Votes)
	}}, nil
}

func runRequestReport(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("requests report", flag.ContinueOnError)
	reason := fs.String("reason", "", "")
	note := fs.String("note", "", "")
	contact := fs.String("contact", "", "")
	pos, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if len(pos) != 1 {
		return nil, failf(exitUsage, "requests report needs a request id and --reason")
	}
	if strings.TrimSpace(*reason) == "" {
		return nil, failf(exitUsage, "requests report needs --reason")
	}
	bucket, err := anonymousBucket()
	if err != nil {
		return nil, err
	}
	body := map[string]string{"bucket": bucket, "reason": *reason}
	if *note != "" {
		body["note"] = *note
	}
	if *contact != "" {
		body["contact"] = *contact
	}
	resp, err := inv.c.do(inv.ctx, false, http.MethodPost, requestPath(pos[0])+"/report", body, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	if !json.Valid(raw) {
		raw = []byte(`{"ok":true}`)
	}
	return &result{json.RawMessage(raw), func(w io.Writer) {
		fmt.Fprintf(w, "Reported %s\n", pos[0])
	}}, nil
}
