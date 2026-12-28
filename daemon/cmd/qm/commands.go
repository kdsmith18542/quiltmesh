package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

// The structs below are both the parts of the daemon's answers that qm uses and
// its --json output, so that a new daemon field is not printed unseen.

type help struct {
	State        string     `json:"state"`
	Model        string     `json:"model,omitempty"`
	LayerStart   int        `json:"layerStart,omitempty"`
	LayerEnd     int        `json:"layerEnd,omitempty"`
	Bytes        uint64     `json:"bytes,omitempty"`
	FetchedBytes uint64     `json:"fetchedBytes,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	SeenAt       *time.Time `json:"seenAt,omitempty"`
}

type device struct {
	OS                string  `json:"os"`
	Arch              string  `json:"arch"`
	CPUCores          int     `json:"cpuCores"`
	RAMTotalBytes     uint64  `json:"ramTotalBytes"`
	RAMAvailableBytes uint64  `json:"ramAvailableBytes"`
	DiskFreeBytes     uint64  `json:"diskFreeBytes"`
	DiskTotalBytes    uint64  `json:"diskTotalBytes"`
	GPU               string  `json:"gpu"`
	VRAMGb            float64 `json:"vramGb"`
}

type status struct {
	Version         string  `json:"version"`
	Mode            string  `json:"mode"`
	Device          device  `json:"device"`
	Help            *help   `json:"help,omitempty"`
	ActiveDownloads int     `json:"activeDownloads"`
	Downloaded      int     `json:"downloaded"`
	UploadMonth     string  `json:"uploadMonth"`
	UploadBytes     float64 `json:"uploadBytes"`
	UploadCapBytes  float64 `json:"uploadCapBytes"`
}

func runStatus(ctx context.Context, c *client, _ []string) (*result, error) {
	var s status
	if err := c.get(ctx, "/api/status", &s); err != nil {
		return nil, err
	}
	return &result{s, func(w io.Writer) {
		mode := "Local: models run on this computer only"
		if s.Mode == "shared" {
			mode = "Shared"
		}
		table(w, func(row func(...string)) {
			row("Mode", mode)
			if text := describeHelp(s.Help); text != "" {
				row("Helping", text)
			}
			row("Downloads", fmt.Sprintf("%d active, %s on this computer", s.ActiveDownloads, count(s.Downloaded, "model")))
			row("Uploaded", fmt.Sprintf("%s of %s in %s", size(s.UploadBytes), monthlyLimit(uint64(s.UploadCapBytes)), s.UploadMonth))
			row("Memory", fmt.Sprintf("%s free of %s", size(float64(s.Device.RAMAvailableBytes)), size(float64(s.Device.RAMTotalBytes))))
			row("Disk", size(float64(s.Device.DiskFreeBytes))+" free")
			gpu := s.Device.GPU
			if s.Device.VRAMGb > 0 {
				gpu += fmt.Sprintf(", %.1f GB", s.Device.VRAMGb)
			}
			row("Graphics card", gpu)
			row("Daemon", s.Version)
		})
	}}, nil
}

// describeHelp says what a donor is doing, "" when it is not one.
func describeHelp(h *help) string {
	if h == nil {
		return ""
	}
	model := h.Model
	if model == "" {
		model = "a model"
	}
	switch h.State {
	case "off", "":
		return ""
	case "waiting":
		switch h.Reason {
		case "tracker":
			return "waiting: can't reach the tracker"
		case "refused":
			return "waiting: this computer can't use the model piece it was offered"
		case "load_failed":
			return "waiting: the model piece didn't load; it will try again"
		}
		return "waiting for work"
	case "fetching":
		if h.Bytes > 0 {
			return fmt.Sprintf("getting a piece of %s, %.0f%%", model, 100*min(1, float64(h.FetchedBytes)/float64(h.Bytes)))
		}
		return "getting a piece of " + model
	case "helping":
		text := "with " + model
		if h.LayerEnd > 0 {
			text += fmt.Sprintf(", layers %d–%d", h.LayerStart, h.LayerEnd)
		}
		if h.Reason == "gpu_failed" {
			text += ", on the processor: the graphics card couldn't load it"
		}
		return text
	case "unseen":
		return "the network can't see this computer yet"
	case "paused":
		switch h.Reason {
		case "battery":
			return "paused on battery"
		case "metered":
			return "paused on a metered connection"
		}
		return "paused while the computer is in use"
	case "too_small":
		return "the chosen share is too small for a model piece"
	case "no_disk":
		return "not enough free disk for a model piece"
	case "unsupported":
		return "not available on this system"
	}
	return h.State
}

type capacityModel struct {
	ID       string `json:"id,omitempty"` // empty for a model this version does not know
	Manifest string `json:"manifest"`
	Layers   int    `json:"layers"`
	Covered  int    `json:"covered"`
	Free     bool   `json:"free"`
	Waiting  int    `json:"waiting"`
	Needed   int    `json:"needed"`
}

type capacity struct {
	Models []capacityModel `json:"models"`
	Donors struct {
		Helping  int `json:"helping"`
		Busy     int `json:"busy"`
		Fetching int `json:"fetching"`
		Waiting  int `json:"waiting"`
	} `json:"donors"`
}

func runCapacity(ctx context.Context, c *client, _ []string) (*result, error) {
	var got capacity
	if err := c.get(ctx, "/api/shared/capacity", &got); isNotFound(err) {
		return nil, failf(exitFailed, "Shared mode isn't available from this daemon")
	} else if err != nil {
		return nil, err
	}
	known, err := chainplan.Models()
	if err != nil {
		return nil, err
	}
	for i := range got.Models {
		m := &got.Models[i]
		m.ID = ""
		if j := slices.IndexFunc(known, func(k chainplan.Model) bool { return k.Manifest == m.Manifest }); j >= 0 {
			m.ID = known[j].ID
		}
	}
	return &result{got, func(w io.Writer) {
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
	}}, nil
}

func describeCapacity(m capacityModel) string {
	switch {
	case m.Needed > 0 || m.Covered < m.Layers:
		return "needs " + count(max(1, m.Needed), "more donor")
	case m.Free:
		return "ready"
	case m.Waiting > 0:
		return fmt.Sprintf("busy, %d waiting", m.Waiting)
	}
	return "busy"
}

type job struct {
	ModelID    string  `json:"modelId"`
	Status     string  `json:"status"`
	Progress   float64 `json:"progress"`
	BytesDone  uint64  `json:"bytesDone"`
	TotalBytes uint64  `json:"totalBytes"`
	SpeedMbps  float64 `json:"speedMbps"`
	Error      string  `json:"error,omitempty"`
}

type model struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Family      string   `json:"family"`
	Variant     string   `json:"variant"`
	Description string   `json:"description"`
	SizeBytes   uint64   `json:"sizeBytes"`
	VRAMGb      float64  `json:"vramGb"`
	RAMGb       float64  `json:"ramGb"`
	Context     string   `json:"context"`
	License     string   `json:"license"`
	Source      string   `json:"source"`
	Trust       string   `json:"trust"`
	Tags        []string `json:"tags"`
	Class       string   `json:"class,omitempty"`
	Downloaded  bool     `json:"downloaded"`
	SharedReady bool     `json:"sharedReady"`
	Job         *job     `json:"job,omitempty"`
}

func (m model) state() string {
	switch {
	case m.Downloaded:
		return "on this computer"
	case m.Job != nil && m.Job.Status != "done":
		return describeJob(*m.Job)
	case m.SharedReady:
		return "can run in Shared mode"
	}
	return ""
}

func runModels(ctx context.Context, c *client, _ []string) (*result, error) {
	return listModels(ctx, c, "")
}

func runModelsSearch(ctx context.Context, c *client, args []string) (*result, error) {
	return listModels(ctx, c, args[0])
}

func listModels(ctx context.Context, c *client, query string) (*result, error) {
	models := []model{}
	if err := c.get(ctx, "/api/catalog", &models); err != nil {
		return nil, err
	}
	query = strings.ToLower(query)
	models = slices.DeleteFunc(models, func(m model) bool {
		text := strings.Join(append([]string{m.ID, m.Name, m.Family, m.Variant}, m.Tags...), "\n")
		return !strings.Contains(strings.ToLower(text), query)
	})
	return &result{map[string]any{"models": models}, func(w io.Writer) {
		if len(models) == 0 {
			fmt.Fprintln(w, "No models found.")
			return
		}
		table(w, func(row func(...string)) {
			row("ID", "NAME", "SIZE", "STATE")
			for _, m := range models {
				row(m.ID, m.Name, size(float64(m.SizeBytes)), m.state())
			}
		})
	}}, nil
}

func runModelShow(ctx context.Context, c *client, args []string) (*result, error) {
	var m model
	if err := c.get(ctx, "/api/models/"+url.PathEscape(args[0]), &m); isNotFound(err) {
		return nil, failf(exitFailed, "no model has the ID %q; \"qm models\" lists them", args[0])
	} else if err != nil {
		return nil, err
	}
	return &result{m, func(w io.Writer) {
		fmt.Fprintf(w, "%s\n%s\n\n", printable(m.Name), printable(m.Description))
		table(w, func(row func(...string)) {
			row("ID", m.ID)
			row("Variant", m.Variant)
			row("Download", size(float64(m.SizeBytes)))
			row("Memory", fmt.Sprintf("%g GB, or %g GB on the graphics card", m.RAMGb, m.VRAMGb))
			row("Context", m.Context)
			row("License", m.License)
			row("Source", m.Source)
			row("Trust", m.Trust)
			if state := m.state(); state != "" {
				row("State", state)
			}
		})
	}}, nil
}

type localModel struct {
	ID           string    `json:"id"`
	Size         uint64    `json:"size"`
	DownloadedAt time.Time `json:"downloaded_at"`
}

func runDownloads(ctx context.Context, c *client, _ []string) (*result, error) {
	var got struct {
		Jobs    []job        `json:"jobs"`
		Library []localModel `json:"library"`
	}
	if err := c.get(ctx, "/api/downloads", &got); err != nil {
		return nil, err
	}
	// A finished download is in the library.
	got.Jobs = slices.DeleteFunc(got.Jobs, func(j job) bool { return j.Status == "done" })
	return &result{map[string]any{"jobs": orEmpty(got.Jobs), "library": orEmpty(got.Library)}, func(w io.Writer) {
		if len(got.Jobs)+len(got.Library) == 0 {
			fmt.Fprintln(w, "No downloads and no models on this computer.")
			return
		}
		table(w, func(row func(...string)) {
			row("ID", "SIZE", "STATE")
			for _, j := range got.Jobs {
				row(j.ModelID, size(float64(j.TotalBytes)), describeJob(j))
			}
			for _, m := range got.Library {
				row(m.ID, size(float64(m.Size)), "on this computer")
			}
		})
	}}, nil
}

func describeJob(j job) string {
	switch j.Status {
	case "error":
		return "failed: " + j.Error
	case "downloading":
		return fmt.Sprintf("downloading, %.0f%% at %.0f Mbit/s", j.Progress, j.SpeedMbps)
	case "paused":
		return fmt.Sprintf("paused at %.0f%%", j.Progress)
	}
	return j.Status
}

type settings struct {
	SharedMode     bool   `json:"sharedMode"`
	Seeding        bool   `json:"seeding"`
	StorageCache   bool   `json:"storageCache"`
	CPU            bool   `json:"cpu"`
	GPU            bool   `json:"gpu"`
	SharePct       int    `json:"sharePct"`
	UploadCapPct   int    `json:"uploadCapPct"`
	DownCapPct     int    `json:"downCapPct"`
	UploadCapBytes uint64 `json:"uploadCapBytes,omitempty"`
	DiskCapGb      int    `json:"diskCapGb"`
	IdleOnly       bool   `json:"idleOnly"`
	Paused         bool   `json:"paused"`
}

func runSettings(ctx context.Context, c *client, _ []string) (*result, error) {
	var s settings
	if err := c.get(ctx, "/api/settings", &s); err != nil {
		return nil, err
	}
	return &result{s, func(w io.Writer) {
		table(w, func(row func(...string)) {
			row("Shared mode", onOff(s.SharedMode))
			row("Share downloaded models", onOff(s.Seeding))
			row("Share the processor", onOff(s.CPU))
			row("Share the graphics card", onOff(s.GPU))
			row("Share of this computer", fmt.Sprintf("%d%%", s.SharePct))
			row("Keep model pieces", onOff(s.StorageCache))
			row("Disk limit", fmt.Sprintf("%d GB", s.DiskCapGb))
			row("Internet limit", fmt.Sprintf("%d%% up, %d%% down", s.UploadCapPct, s.DownCapPct))
			if s.UploadCapBytes > 0 {
				row("Upload a month", monthlyLimit(s.UploadCapBytes))
			}
			row("Only when idle", onOff(s.IdleOnly))
			row("Paused", onOff(s.Paused))
		})
	}}, nil
}

type cacheEntry struct {
	ID       string    `json:"id"`
	Manifest string    `json:"manifest,omitempty"`
	Size     uint64    `json:"size"`
	LastUsed time.Time `json:"lastUsed"`
}

func runCache(ctx context.Context, c *client, _ []string) (*result, error) {
	var got struct {
		Entries []cacheEntry `json:"entries"`
		Stats   struct {
			CacheBytes uint64 `json:"cacheBytes"`
			MaxBytes   uint64 `json:"maxBytes"`
		} `json:"stats"`
	}
	if err := c.get(ctx, "/api/cache", &got); isNotFound(err) {
		return nil, failf(exitFailed, "this daemon keeps no model pieces")
	} else if err != nil {
		return nil, err
	}
	got.Entries = orEmpty(got.Entries)
	return &result{got, func(w io.Writer) {
		if len(got.Entries) > 0 {
			table(w, func(row func(...string)) {
				row("ID", "SIZE", "LAST USED")
				for _, e := range got.Entries {
					row(e.ID, size(float64(e.Size)), e.LastUsed.Local().Format("2006-01-02 15:04"))
				}
			})
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%s, %s of %s\n", count(len(got.Entries), "piece"), size(float64(got.Stats.CacheBytes)), size(float64(got.Stats.MaxBytes)))
	}}, nil
}

func runVersion(ctx context.Context, c *client, _ []string) (*result, error) {
	var s struct {
		Version string `json:"version"`
	}
	if err := c.get(ctx, "/api/status", &s); err != nil {
		return nil, err
	}
	return &result{s, func(w io.Writer) { fmt.Fprintf(w, "Quiltmesh daemon %s\n", printable(s.Version)) }}, nil
}

// table prints rows in aligned columns.
func table(w io.Writer, fill func(row func(...string))) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fill(func(cells ...string) {
		for i := range cells {
			cells[i] = printable(cells[i])
		}
		// A trailing empty cell would leave spaces at the end of the line.
		for len(cells) > 1 && cells[len(cells)-1] == "" {
			cells = cells[:len(cells)-1]
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	})
	_ = tw.Flush()
}

// monthlyLimit names an upload limit; the highest one a user can set stands for
// having none.
func monthlyLimit(bytes uint64) string {
	if bytes >= governor.MaxMonthlyUploadBytes {
		return "no limit"
	}
	return size(float64(bytes))
}

func size(bytes float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for ; bytes >= 1000 && i < len(units)-1; i++ {
		bytes /= 1000
	}
	if i == 0 {
		return fmt.Sprintf("%.0f B", bytes)
	}
	return fmt.Sprintf("%.1f %s", bytes, units[i])
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
