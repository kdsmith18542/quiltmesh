package supervisor

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// seatbeltPolicy describes the macOS Seatbelt (SBPL) sandbox for the daemon
// and its children. It is kept platform-neutral so the generated profile can
// be unit-tested on every host.
type seatbeltPolicy struct {
	StateDir       string
	ExecDirs       []string
	ReadOnlyDirs   []string
	ReadOnlyFiles  []string
	ReadWriteFiles []string
	LoopbackPorts  []uint16
	GPU            bool
}

func sbplString(s string) string {
	// SBPL uses C-style quoted strings; strconv.Quote matches that for the
	// ASCII paths used here and escapes backslashes/quotes safely.
	return strconv.Quote(strings.TrimSpace(s))
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func uniquePorts(in []uint16) []uint16 {
	seen := map[uint16]bool{}
	out := make([]uint16, 0, len(in))
	for _, p := range in {
		if p == 0 || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// BuildSeatbeltProfile renders the deny-by-default SBPL profile from the S5
// spike: only the daemon/executor binaries, the private state directory and
// system read paths are reachable; exec is limited to ExecDirs; network
// outbound to localhost is denied except for the listed ports (the governor
// IPC and configured local tracker/request services). Later rules override
// earlier ones, so the allow-list lines follow the deny line.
func BuildSeatbeltProfile(p seatbeltPolicy) string {
	var b strings.Builder
	w := func(format string, args ...any) {
		fmt.Fprintf(&b, format+"\n", args...)
	}
	w("(version 1)")
	w("(deny default)")
	w(`(import "system.sb")`)
	w("(allow process-fork)")
	for _, d := range uniqueStrings(p.ExecDirs) {
		w("(allow process-exec (subpath %s))", sbplString(d))
	}
	readDirs := append([]string{}, p.ExecDirs...)
	readDirs = append(readDirs, p.ReadOnlyDirs...)
	if p.StateDir != "" {
		readDirs = append(readDirs, p.StateDir)
	}
	for _, d := range uniqueStrings(readDirs) {
		w("(allow file-read* (subpath %s))", sbplString(d))
	}
	writeDirs := []string{}
	if p.StateDir != "" {
		writeDirs = append(writeDirs, p.StateDir)
	}
	for _, d := range uniqueStrings(writeDirs) {
		w("(allow file-write* (subpath %s))", sbplString(d))
	}
	if files := uniqueStrings(p.ReadOnlyFiles); len(files) > 0 {
		parts := make([]string, 0, len(files))
		for _, f := range files {
			parts = append(parts, "(literal "+sbplString(f)+")")
		}
		w("(allow file-read* %s)", strings.Join(parts, " "))
	}
	if files := uniqueStrings(p.ReadWriteFiles); len(files) > 0 {
		parts := make([]string, 0, len(files))
		for _, f := range files {
			l := "(literal " + sbplString(f) + ")"
			parts = append(parts, l)
		}
		w("(allow file-read* %s)", strings.Join(parts, " "))
		w("(allow file-write* %s)", strings.Join(parts, " "))
	}
	w("(allow file-read-metadata)")
	w(`(allow file-read* (subpath "/usr/lib") (subpath "/usr/share") (subpath "/System") (subpath "/Library/Apple") (subpath "/Library/Preferences/SystemConfiguration") (subpath "/private/etc") (subpath "/private/var/db/timezone") (literal "/dev/null") (literal "/dev/urandom") (literal "/dev/random") (literal "/dev/zero") (literal "/private/var/run/resolv.conf"))`)
	w(`(allow file-write-data (literal "/dev/null"))`)
	w("(allow sysctl-read)")
	w("(allow signal (target same-sandbox))")
	w("(allow process-info* (target same-sandbox))")
	machServices := []string{
		"com.apple.dnssd.service",
		"com.apple.SystemConfiguration.configd",
		"com.apple.SystemConfiguration.DNSConfiguration",
		"com.apple.trustd",
		"com.apple.trustd.agent",
	}
	if p.GPU {
		// Metal/Vulkan offload needs IOKit and the Metal compiler service.
		// GPU inference inside the profile is not yet validated on real Mac
		// hardware (11 §10 / S5).
		machServices = append(machServices, "com.apple.MTLCompilerService")
	}
	machParts := make([]string, 0, len(machServices))
	for _, s := range machServices {
		machParts = append(machParts, "(global-name "+sbplString(s)+")")
	}
	w("(allow mach-lookup %s)", strings.Join(machParts, " "))
	w("(allow system-socket)")
	w(`(allow network-bind (local ip "*:*"))`)
	w(`(allow network-inbound (local ip "*:*"))`)
	w(`(allow network-outbound (remote ip "*:*"))`)
	w(`(deny network-outbound (remote ip "localhost:*"))`)
	for _, port := range uniquePorts(p.LoopbackPorts) {
		w(`(allow network-outbound (remote ip "localhost:%d"))`, port)
	}
	w(`(allow network-outbound (literal "/private/var/run/mDNSResponder"))`)
	if p.GPU {
		w("(allow iokit-open)")
	}
	return b.String()
}
