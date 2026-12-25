//go:build linux

package supervisor

import (
	"encoding/base64"
	"encoding/json"
)

// ConfinedCommand returns the argv that runs cfg.Command under the inner
// sandbox only: cfg's files and ports, narrowing whatever already confines the
// caller. The child stays in the caller's cgroup. cfg.InnerBinary (by default
// the running executable) must dispatch "sandbox-exec" to ExecInner.
func ConfinedCommand(cfg Config) ([]string, error) {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(innerConfig{
		StateDir:           cfg.DaemonStateDir,
		BindPort:           cfg.BindPort,
		ExtraBindPorts:     cfg.ExtraBindPorts,
		ConnectPorts:       cfg.ConnectPorts,
		ExtraReadOnly:      cfg.ExtraReadOnly,
		ExtraROFiles:       cfg.ExtraROFiles,
		GPU:                cfg.GPU,
		StreamSocketsOnly:  cfg.StreamSocketsOnly,
		RequireConfinement: cfg.RequireConfinement,
		CgroupReason:       "inherits the caller's cgroup",
	})
	if err != nil {
		return nil, err
	}
	argv := []string{cfg.InnerBinary, "sandbox-exec", "-config", base64.RawStdEncoding.EncodeToString(raw), "--"}
	return append(argv, cfg.Command...), nil
}
