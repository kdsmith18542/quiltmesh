package supervisor

import "errors"

// StageSandboxOptions configures the tighter OS sandbox for the separate
// qm-stage-exec helper process. Paths are read-only allowlists; the helper
// has no writable state directory and no network access.
type StageSandboxOptions struct {
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
}

// ErrStageSandboxUnavailable reports that tighter stage-helper confinement is
// not implemented or supported on this platform/kernel. Callers that request
// a sandbox must fail closed rather than running the helper unconfined.
var ErrStageSandboxUnavailable = errors.New("stage sandbox unavailable")
