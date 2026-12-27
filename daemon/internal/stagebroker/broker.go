// Package stagebroker lets a sandboxed daemon obtain confined qm-stage-exec
// helpers from its unconfined supervisor. macOS Seatbelt cannot nest and an
// AppContainer process cannot start a process in a different, tighter
// container, so a supervised daemon cannot confine the stage helper itself.
// Instead the governor runs this broker: the daemon sends a spawn request
// naming the ONNX Runtime and verified stage files, the broker validates
// them against what the daemon may read, launches the fixed qm-stage-exec
// binary with supervisor.StartStageHelper and hands the helper's stdio back
// (SCM_RIGHTS on macOS, DuplicateHandle into the daemon on Windows).
//
// The broker never runs any other executable, never grants the helper a
// path the daemon itself could not read, and kills every helper when the
// daemon's connection closes.
package stagebroker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// EnvVar names the broker endpoint inherited by the supervised daemon.
const EnvVar = "QUILTMESH_STAGE_BROKER"

const maxFrame = 1 << 20

// ErrUnavailable is returned by the client once the broker connection is
// gone; callers fail closed.
var ErrUnavailable = errors.New("stagebroker: broker unavailable")

// wireMsg is one length-prefixed JSON frame.
type wireMsg struct {
	Type          string   `json:"type"` // spawn | kill | spawned | exit
	ID            uint64   `json:"id"`
	Kind          string   `json:"kind,omitempty"` // empty = ONNX helper, "chain" = Skippy stage
	OnnxRuntime   string   `json:"onnxRuntime,omitempty"`
	ReadOnlyDirs  []string `json:"readOnlyDirs,omitempty"`
	ReadOnlyFiles []string `json:"readOnlyFiles,omitempty"`
	Args          []string `json:"args,omitempty"`
	Dir           string   `json:"dir,omitempty"`
	Env           []string `json:"env,omitempty"`
	GPU           bool     `json:"gpu,omitempty"`
	OK            bool     `json:"ok,omitempty"`
	Error         string   `json:"error,omitempty"`
	PID           int      `json:"pid,omitempty"`
	ExitCode      int      `json:"exitCode,omitempty"`
	// Files is how many stdio files accompany a spawned response (1 = one
	// bidirectional socket, 2 = stdin write end + stdout read end).
	Files int `json:"files,omitempty"`
	// Handles carries the duplicated handle values on Windows.
	Handles []uint64 `json:"handles,omitempty"`
}

// transport moves frames plus attached files between daemon and broker.
type transport interface {
	send(msg *wireMsg, files []*os.File) error
	recv() (*wireMsg, []*os.File, error)
	close() error
}

func encodeFrame(msg *wireMsg) ([]byte, error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxFrame {
		return nil, fmt.Errorf("stagebroker: frame too large")
	}
	out := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(out, uint32(len(raw)))
	copy(out[4:], raw)
	return out, nil
}

func decodeFrameBody(n uint32, r io.Reader) (*wireMsg, error) {
	if n == 0 || n > maxFrame {
		return nil, fmt.Errorf("stagebroker: bad frame length")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	var msg wireMsg
	if err := json.Unmarshal(body, &msg); err != nil {
		return nil, fmt.Errorf("stagebroker: bad frame: %w", err)
	}
	return &msg, nil
}
