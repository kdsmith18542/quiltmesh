package supervisor

import (
	"fmt"
	"strings"
)

// stageSeatbeltPolicy is the macOS Seatbelt policy for one qm-stage-exec
// helper. Kept platform-neutral so the profile is unit-tested everywhere.
type stageSeatbeltPolicy struct {
	// Executors are the helper binary path variants (raw and resolved); the
	// only process-exec target, executed once by sandbox-exec itself.
	Executors     []string
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
	GPU           bool
}

// stageSystemReadDirs are read-only system software trees the dynamic
// loader, Go runtime and ONNX Runtime (including Homebrew builds and their
// dependency dylibs) need. They hold no user data.
var stageSystemReadDirs = []string{
	"/usr/lib",
	"/usr/share/icu",
	"/System",
	"/Library/Apple",
	"/private/var/db/timezone",
	"/opt/homebrew/Cellar",
	"/opt/homebrew/opt",
	"/opt/homebrew/lib",
	"/usr/local/Cellar",
	"/usr/local/opt",
	"/usr/local/lib",
}

// BuildStageSeatbeltProfile renders the deny-by-default SBPL profile for the
// stage helper. Unlike the daemon profile it grants no state directory, no
// write access (other than /dev/null), no process-fork, no exec beyond the
// helper binary and no network operations of any kind: SBPL denies every
// network-bind/inbound/outbound operation that is not explicitly allowed.
func BuildStageSeatbeltProfile(p stageSeatbeltPolicy) string {
	var b strings.Builder
	w := func(format string, args ...any) {
		fmt.Fprintf(&b, format+"\n", args...)
	}
	w("(version 1)")
	w("(deny default)")
	w(`(import "system.sb")`)
	if exes := uniqueStrings(p.Executors); len(exes) > 0 {
		parts := make([]string, 0, len(exes))
		for _, e := range exes {
			parts = append(parts, "(literal "+sbplString(e)+")")
		}
		w("(allow process-exec %s)", strings.Join(parts, " "))
		w("(allow file-read* %s)", strings.Join(parts, " "))
	}
	for _, d := range uniqueStrings(p.ReadOnlyDirs) {
		w("(allow file-read* (subpath %s))", sbplString(d))
	}
	if files := uniqueStrings(p.ReadOnlyFiles); len(files) > 0 {
		parts := make([]string, 0, len(files))
		for _, f := range files {
			parts = append(parts, "(literal "+sbplString(f)+")")
		}
		w("(allow file-read* %s)", strings.Join(parts, " "))
	}
	sys := make([]string, 0, len(stageSystemReadDirs))
	for _, d := range stageSystemReadDirs {
		sys = append(sys, "(subpath "+sbplString(d)+")")
	}
	w("(allow file-read* %s)", strings.Join(sys, " "))
	w(`(allow file-read* (literal "/dev/null") (literal "/dev/urandom") (literal "/dev/random") (literal "/dev/zero") (literal "/private/etc/localtime"))`)
	w("(allow file-read-metadata)")
	w(`(allow file-write-data (literal "/dev/null"))`)
	w("(allow sysctl-read)")
	w("(allow signal (target self))")
	w("(allow process-info* (target self))")
	if p.GPU {
		// CoreML/Metal need IOKit user clients plus the Metal compiler and
		// Neural Engine services. Still read-only and network-free.
		w("(allow iokit-open)")
		w(`(allow mach-lookup (global-name "com.apple.MTLCompilerService") (global-name "com.apple.appleneuralengine") (global-name "com.apple.CoreServices.coreservicesd"))`)
	}
	return b.String()
}
