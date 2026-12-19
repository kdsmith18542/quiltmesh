package privacy

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func stripSourceComments(raw string, ext string) string {
	var out strings.Builder
	inBlock := false
	for _, line := range strings.Split(raw, "\n") {
		trim := strings.TrimSpace(line)
		if inBlock {
			if idx := strings.Index(trim, "*/"); idx >= 0 {
				inBlock = false
				trim = strings.TrimSpace(trim[idx+2:])
			} else {
				continue
			}
		}
		if strings.HasPrefix(trim, "/*") {
			if idx := strings.Index(trim, "*/"); idx >= 0 {
				trim = strings.TrimSpace(trim[idx+2:])
			} else {
				inBlock = true
				continue
			}
		}
		if strings.HasPrefix(trim, "//") {
			continue
		}
		if ext == ".toml" && strings.HasPrefix(trim, "#") {
			continue
		}
		if trim != "" {
			out.WriteString(trim)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// TestP7TelemetryAbsenceSourceAudit is the P7 CI gate for the MVP's
// no-telemetry state: production source and dependency manifests must not
// introduce telemetry/analytics SDKs, collector hosts, or telemetry payload
// identifiers. When telemetry is implemented later, this test must be
// replaced by allowlist-schema, opt-in/opt-out and local-deletion tests per 08
// §11 P7.
func TestP7TelemetryAbsenceSourceAudit(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	forbidden := []string{
		"telemetry", "analytics",
		"google-analytics", "googletagmanager",
		"segment.io", "segment.com", "mixpanel", "posthog", "amplitude",
		"sentry", "datadoghq", "bugsnag", "newrelic", "hotjar", "fullstory",
		"install_id", "device_id",
	}
	roots := []string{
		filepath.Join(root, "daemon"),
		filepath.Join(root, "app", "src"),
		filepath.Join(root, "app", "src-tauri", "src"),
		filepath.Join(root, "sidecar", "src"),
	}
	exts := map[string]bool{".go": true, ".ts": true, ".tsx": true, ".rs": true}
	scanned := 0
	for _, dir := range roots {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				switch d.Name() {
				case "node_modules", "target", ".git":
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if !exts[ext] || strings.HasSuffix(path, "_test.go") ||
				strings.HasSuffix(path, ".test.ts") || strings.HasSuffix(path, ".test.tsx") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			text := strings.ToLower(stripSourceComments(string(raw), ext))
			rel, _ := filepath.Rel(root, path)
			for _, term := range forbidden {
				if strings.Contains(text, term) {
					t.Errorf("P7 telemetry absence: %s contains forbidden token %q", rel, term)
				}
			}
			scanned++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	manifestFiles := []string{
		filepath.Join(root, "app", "package.json"),
		filepath.Join(root, "app", "src-tauri", "Cargo.toml"),
		filepath.Join(root, "sidecar", "Cargo.toml"),
		filepath.Join(root, "app", "src-tauri", "tauri.conf.json"),
	}
	for _, path := range manifestFiles {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ToLower(stripSourceComments(string(raw), strings.ToLower(filepath.Ext(path))))
		rel, _ := filepath.Rel(root, path)
		for _, term := range forbidden {
			if strings.Contains(text, term) {
				t.Errorf("P7 telemetry absence: %s contains forbidden token %q", rel, term)
			}
		}
		scanned++
	}
	if scanned < 20 {
		t.Fatalf("P7 audit scanned only %d files; check repository root %s", scanned, root)
	}
}
