package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func runShareStatus(inv *invocation) (*result, error) {
	var s store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/settings", nil, &s); err != nil {
		return nil, err
	}
	var st status
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/status", nil, &st); err != nil {
		return nil, err
	}
	data := map[string]any{"settings": s, "mode": st.Mode, "help": st.Help}
	return &result{data, func(w io.Writer) {
		shareText(w, s, describeHelp(st.Help))
	}}, nil
}

func shareText(w io.Writer, s store.DonationSettings, helping string) {
	table(w, func(row func(...string)) {
		row("Shared mode", onOff(s.SharedMode))
		if helping != "" {
			row("Helping", helping)
		}
		row("Share of this computer", fmt.Sprintf("%d%%", s.SharePct))
		var resources []string
		if s.CPU {
			resources = append(resources, "processor")
		}
		if s.GPU {
			resources = append(resources, "graphics card")
		}
		if s.StorageCache {
			resources = append(resources, "disk cache")
		}
		if s.Seeding {
			resources = append(resources, "downloads")
		}
		if len(resources) == 0 {
			resources = append(resources, "none")
		}
		row("Resources", strings.Join(resources, ", "))
		row("Internet limit", fmt.Sprintf("%d%% up, %d%% down", s.UploadCapPct, s.DownCapPct))
		if s.UploadCapBytes > 0 {
			row("Upload a month", monthlyLimit(s.UploadCapBytes))
		}
		row("Only when idle", onOff(s.IdleOnly))
		row("Paused", onOff(s.Paused))
	})
}

func parseOnOff(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, failf(exitUsage, "%s must be on or off", name)
}

type shareFlags struct {
	sharePct  int
	seeding   string
	cache     string
	cpu       string
	gpu       string
	uploadPct int
	downPct   int
	uploadGB  int
	diskGB    int
	idleOnly  string
	paused    string
}

func addShareFlags(fs *flag.FlagSet, f *shareFlags) {
	fs.IntVar(&f.sharePct, "share", 0, "share of this computer, 0-100")
	fs.StringVar(&f.seeding, "seeding", "", "on or off: share downloaded models")
	fs.StringVar(&f.cache, "cache", "", "on or off: keep model pieces")
	fs.StringVar(&f.cpu, "cpu", "", "on or off: share the processor")
	fs.StringVar(&f.gpu, "gpu", "", "on or off: share the graphics card")
	fs.IntVar(&f.uploadPct, "upload-pct", 0, "upload limit percent, 0-100")
	fs.IntVar(&f.downPct, "down-pct", 0, "download limit percent, 0-100")
	fs.IntVar(&f.uploadGB, "upload-gb", 0, "monthly upload limit in GB")
	fs.IntVar(&f.diskGB, "disk-gb", 0, "disk cache limit in GB")
	fs.StringVar(&f.idleOnly, "idle-only", "", "on or off: only share when idle")
	fs.StringVar(&f.paused, "paused", "", "on or off: pause helping")
}

func (f *shareFlags) apply(fs *flag.FlagSet, next *store.DonationSettings) error {
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	if set["share"] {
		if f.sharePct < 0 || f.sharePct > 100 {
			return failf(exitUsage, "share must be between 0 and 100")
		}
		next.SharePct = f.sharePct
		// Mirror the app's slider: moving it turns CPU and GPU sharing on/off.
		next.CPU = f.sharePct > 0
		next.GPU = f.sharePct > 0
	}
	for name, raw := range map[string]string{
		"seeding": f.seeding, "cache": f.cache, "cpu": f.cpu, "gpu": f.gpu,
		"idle-only": f.idleOnly, "paused": f.paused,
	} {
		if !set[name] {
			continue
		}
		v, err := parseOnOff(name, raw)
		if err != nil {
			return err
		}
		switch name {
		case "seeding":
			next.Seeding = v
		case "cache":
			next.StorageCache = v
		case "cpu":
			next.CPU = v
		case "gpu":
			next.GPU = v
		case "idle-only":
			next.IdleOnly = v
		case "paused":
			next.Paused = v
		}
	}
	for name, pct := range map[string]int{"upload-pct": f.uploadPct, "down-pct": f.downPct} {
		if !set[name] {
			continue
		}
		if pct < 0 || pct > 100 {
			return failf(exitUsage, "%s must be between 0 and 100", name)
		}
		if name == "upload-pct" {
			next.UploadCapPct = pct
		} else {
			next.DownCapPct = pct
		}
	}
	if set["upload-gb"] {
		if f.uploadGB < 0 {
			return failf(exitUsage, "upload-gb must not be negative")
		}
		bytes := uint64(f.uploadGB) << 30
		if bytes > governor.MaxMonthlyUploadBytes || bytes < uint64(f.uploadGB)<<20 {
			bytes = governor.MaxMonthlyUploadBytes
		}
		next.UploadCapBytes = bytes
	}
	if set["disk-gb"] {
		if f.diskGB < 0 || f.diskGB > 50 {
			return failf(exitUsage, "disk-gb must be between 0 and 50")
		}
		next.DiskCapGb = f.diskGB
	}
	return nil
}

func runShareOn(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("share on", flag.ContinueOnError)
	var f shareFlags
	addShareFlags(fs, &f)
	pos, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if len(pos) != 0 {
		return nil, failf(exitUsage, "share on takes flags only")
	}
	var cur store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/settings", nil, &cur); err != nil {
		return nil, err
	}
	next := cur
	next.SharedMode = true
	if err := f.apply(fs, &next); err != nil {
		return nil, err
	}
	var curEnv governor.Envelope
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/governor", nil, &curEnv); err != nil {
		return nil, err
	}
	var st status
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/status", nil, &st); err != nil {
		return nil, err
	}
	desired := envelopeForSettings(curEnv, next, st.Device)
	_, uiErr := governor.ApplyUIUpdate(curEnv, desired)
	needApproval := errors.Is(uiErr, governor.ErrNativeApprovalRequired)
	if uiErr != nil && !needApproval {
		return nil, failf(exitUsage, "sharing settings were rejected: %v", uiErr)
	}
	if needApproval {
		if err := confirmNativeApproval(inv, desired); err != nil {
			return nil, err
		}
		token, err := readNativeApprovalToken()
		if err != nil {
			return nil, err
		}
		var updated governor.Envelope
		if err := inv.c.doNative(inv.ctx, http.MethodPut, "/api/governor/native", desired, &updated, token); err != nil {
			return nil, err
		}
		var saved store.DonationSettings
		if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/settings", nil, &saved); err != nil {
			return nil, err
		}
		return shareResult(saved), nil
	}
	var saved store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodPut, "/api/settings", next, &saved); err != nil {
		return nil, err
	}
	return shareResult(saved), nil
}

func shareResult(saved store.DonationSettings) *result {
	return &result{map[string]any{"settings": saved}, func(w io.Writer) {
		if saved.SharedMode {
			fmt.Fprintln(w, "Shared mode is on.")
		} else {
			fmt.Fprintln(w, "Shared mode is off.")
		}
		shareText(w, saved, "")
	}}
}

func envelopeForSettings(cur governor.Envelope, next store.DonationSettings, dev device) governor.Envelope {
	out := cur.Clone()
	out.V = cur.V
	out.SharedMode = next.SharedMode
	out.ShareDownloads = next.Seeding
	out.Resources.Network.Enabled = next.Seeding
	out.Resources.Network.UpPct = float64(next.UploadCapPct)
	out.Resources.Network.DownPct = float64(next.DownCapPct)
	if next.UploadCapBytes > 0 {
		out.Resources.UploadBytesMonth = next.UploadCapBytes
	}
	out.Resources.Disk.Enabled = next.SharedMode && next.StorageCache
	if next.DiskCapGb > 0 {
		out.Resources.Disk.MaxBytes = uint64(next.DiskCapGb) << 30
	} else {
		out.Resources.Disk.MaxBytes = 1
	}
	out.Resources.CPU.Enabled = next.SharedMode && next.CPU
	out.Resources.GPU.Enabled = next.SharedMode && next.GPU
	out.Resources.RAM.Enabled = next.SharedMode && (next.CPU || next.GPU)
	if !out.Operator {
		share := next.SharePct
		if share < 0 {
			share = 0
		}
		if share > 100 {
			share = 100
		}
		out.SharePct = float64(share)
		out.Resources.CPU.DutyPct = float64(share)
		out.Resources.GPU.DutyPct = float64(share)
		ram := uint64(float64(dev.RAMTotalBytes) * float64(share) / 100)
		vram := uint64(dev.VRAMGb * float64(uint64(1)<<30) * float64(share) / 100)
		if ram > out.Resources.RAM.MaxBytes {
			out.Resources.RAM.MaxBytes = ram
		}
		if vram > out.Resources.GPU.VRAMBytes {
			out.Resources.GPU.VRAMBytes = vram
		}
	}
	out.Guards.IdleOnly = next.IdleOnly
	if !out.Operator {
		out.Guards.ForegroundEvict = next.IdleOnly
	}
	return out.Normalized()
}

func confirmNativeApproval(inv *invocation, env governor.Envelope) error {
	if !stdinTerminal() {
		return failf(exitApproval, "approval required: run this command in an interactive terminal")
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return failf(exitFailed, "could not show the envelope")
	}
	fmt.Fprintln(inv.stderr, "Shared mode lets other people use parts of this computer.")
	fmt.Fprintln(inv.stderr, "The PCs that help with a Shared chat can read it, and peers can see this computer's IP address.")
	fmt.Fprintln(inv.stderr, "Approve this exact sharing envelope:")
	fmt.Fprintln(inv.stderr, string(raw))
	fmt.Fprint(inv.stderr, "Type yes to approve: ")
	line, _ := bufio.NewReader(inv.stdin).ReadString('\n')
	if !strings.EqualFold(strings.TrimSpace(line), "yes") {
		return failf(exitApproval, "not approved; nothing was changed")
	}
	return nil
}

func nativeApprovalPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE")); p != "" {
		return p, nil
	}
	dir := strings.TrimSpace(os.Getenv("QUILTMESH_GOVERNOR_STATE_DIR"))
	if dir == "" {
		cfg, err := os.UserConfigDir()
		if err != nil {
			return "", failf(exitApproval, "cannot locate the governor state directory")
		}
		dir = filepath.Join(cfg, "quiltmesh-governor")
	}
	return filepath.Join(dir, "native-approval.token"), nil
}

func readNativeApprovalToken() (string, error) {
	path, err := nativeApprovalPath()
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", failf(exitApproval, "native approval token unavailable: %v", err)
	}
	if !st.Mode().IsRegular() || !securefile.Private(path, st) {
		return "", failf(exitApproval, "native approval token file is readable by others")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", failf(exitApproval, "could not read the native approval token")
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", failf(exitApproval, "native approval token file is empty")
	}
	return tok, nil
}

func runShareOff(inv *invocation) (*result, error) {
	var cur store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/settings", nil, &cur); err != nil {
		return nil, err
	}
	next := cur
	next.SharedMode = false
	next.Seeding = false
	next.Paused = false
	var saved store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodPut, "/api/settings", next, &saved); err != nil {
		return nil, err
	}
	return shareResult(saved), nil
}

func runSettingsSet(inv *invocation) (*result, error) {
	fs := flag.NewFlagSet("settings set", flag.ContinueOnError)
	var f shareFlags
	addShareFlags(fs, &f)
	pos, err := parseFlags(fs, inv.args)
	if err != nil {
		return nil, err
	}
	if len(pos) != 0 {
		return nil, failf(exitUsage, "settings set takes flags only")
	}
	any := false
	fs.Visit(func(*flag.Flag) { any = true })
	if !any {
		return nil, failf(exitUsage, "settings set needs at least one setting")
	}
	var cur store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodGet, "/api/settings", nil, &cur); err != nil {
		return nil, err
	}
	next := cur
	if err := f.apply(fs, &next); err != nil {
		return nil, err
	}
	var saved store.DonationSettings
	if err := inv.c.doJSON(inv.ctx, http.MethodPut, "/api/settings", next, &saved); err != nil {
		return nil, err
	}
	return &result{saved, func(w io.Writer) {
		table(w, func(row func(...string)) {
			row("Shared mode", onOff(saved.SharedMode))
			row("Share downloaded models", onOff(saved.Seeding))
			row("Share the processor", onOff(saved.CPU))
			row("Share the graphics card", onOff(saved.GPU))
			row("Share of this computer", fmt.Sprintf("%d%%", saved.SharePct))
			row("Keep model pieces", onOff(saved.StorageCache))
			row("Disk limit", fmt.Sprintf("%d GB", saved.DiskCapGb))
			row("Internet limit", fmt.Sprintf("%d%% up, %d%% down", saved.UploadCapPct, saved.DownCapPct))
			if saved.UploadCapBytes > 0 {
				row("Upload a month", monthlyLimit(saved.UploadCapBytes))
			}
			row("Only when idle", onOff(saved.IdleOnly))
			row("Paused", onOff(saved.Paused))
		})
	}}, nil
}

func runCacheRemove(inv *invocation) (*result, error) {
	var out struct {
		Removed bool `json:"removed"`
	}
	if err := inv.c.doJSON(inv.ctx, http.MethodDelete, "/api/cache/"+url.PathEscape(inv.args[0]), nil, &out); err != nil {
		return nil, err
	}
	return &result{out, func(w io.Writer) {
		if out.Removed {
			fmt.Fprintf(w, "Removed piece %s\n", inv.args[0])
		} else {
			fmt.Fprintf(w, "No piece %s was kept\n", inv.args[0])
		}
	}}, nil
}
