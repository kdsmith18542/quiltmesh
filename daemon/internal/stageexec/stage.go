package stageexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	DefaultTimeout        = 30 * time.Second
	MaxTimeout            = 10 * time.Minute
	MaxStageTensorBytes   = sharedproto.MaxStageTensorBytes
	MaxStageOutputBytes   = sharedproto.MaxStageTensorBytes
	MaxStageInputBytes    = sharedproto.MaxStageTensorBytes
	DefaultExecutorBinary = "qm-stage-exec"
)

var (
	ErrInvalidConfig    = errors.New("stageexec: invalid config")
	ErrUnsupportedStage = errors.New("stageexec: unsupported stage shape")
	ErrInvalidFile      = errors.New("stageexec: invalid or tampered stage file")
	ErrInvalidInput     = errors.New("stageexec: invalid input tensor")
	ErrInvalidOutput    = errors.New("stageexec: invalid output tensor")
	ErrOutputTooLarge   = errors.New("stageexec: output tensor exceeds limit")
	ErrTimeout          = errors.New("stageexec: executor timed out")
	ErrExecutor         = errors.New("stageexec: executor failed")
)

// Config configures the separate ONNX stage executor process boundary.
type Config struct {
	// ExecutorPath is the qm-stage-exec binary path. Empty resolves the
	// binary from PATH.
	ExecutorPath string
	// OnnxRuntimePath optionally pins the ONNX Runtime shared library loaded
	// by qm-stage-exec. Empty uses the helper's default library lookup.
	OnnxRuntimePath string
	// Timeout bounds one stage execution (default 30s, max 10m).
	Timeout time.Duration
	// MaxOutputBytes bounds one stage output tensor (default 16 MiB,
	// matching sharedproto.MaxStageTensorBytes; protocol frames remain ≤1 MiB).
	MaxOutputBytes uint64
}

// File is one verified manifest file backing a stage graph or weight file.
type File struct {
	Name   string
	Path   string
	Size   uint64
	SHA256 string
}

type verifiedFile struct {
	file    File
	size    int64
	modTime time.Time
}

// Stage is one validated signed pipeline stage bound to its descriptor,
// verified graph/weight files and executor configuration.
type Stage struct {
	cfg       Config
	manifest  string
	id        string
	files     []verifiedFile
	graph     File
	weights   []File
	input     pipeline.TensorSpec
	output    pipeline.TensorSpec
	ops       []string
	echoInput sharedproto.TensorSpec

	mu sync.Mutex
}

// ResolveExecutorPath resolves an explicit path or looks up qm-stage-exec in
// PATH. It does not execute anything.
func ResolveExecutorPath(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		configured = strings.TrimSpace(os.Getenv("QUILTMESH_STAGE_EXECUTOR"))
	}
	if configured == "" {
		configured = DefaultExecutorBinary
	}
	path, err := exec.LookPath(configured)
	if err != nil {
		return "", ErrInvalidConfig
	}
	return path, nil
}

func validManifestRef(ref string) bool {
	if len(ref) != 68 || !strings.HasPrefix(ref, "man:") {
		return false
	}
	for _, c := range ref[4:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validSHA256Hex(ref string) bool {
	if len(ref) != 64 {
		return false
	}
	for _, c := range ref {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func hashVerifiedFile(path string, wantSize uint64, wantSHA string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < 0 || uint64(info.Size()) != wantSize {
		return nil, ErrInvalidFile
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrInvalidFile
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, int64(wantSize)+1))
	if err != nil || n != int64(wantSize) {
		return nil, ErrInvalidFile
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		return nil, ErrInvalidFile
	}
	return info, nil
}

// New validates the stage descriptor, verifies all referenced graph/weight
// files and the ONNX graph's op/external-data policy, and returns a runnable
// stage executor. cfg.ExecutorPath is resolved when empty.
func New(cfg Config, manifestRef string, st pipeline.Stage, files map[string]File) (*Stage, error) {
	if !validManifestRef(manifestRef) || len(st.Inputs) != 1 || len(st.Outputs) != 1 {
		return nil, ErrInvalidConfig
	}
	if st.ID == "" || st.GraphFile == "" {
		return nil, ErrInvalidConfig
	}
	if st.Compression != "" && st.Compression != "none" {
		return nil, fmt.Errorf("%w: compressed stage graph/weights not implemented", ErrUnsupportedStage)
	}
	if err := pipeline.ValidateTensor(st.Inputs[0]); err != nil {
		return nil, ErrInvalidConfig
	}
	if err := pipeline.ValidateTensor(st.Outputs[0]); err != nil {
		return nil, ErrInvalidConfig
	}
	resolved, err := ResolveExecutorPath(cfg.ExecutorPath)
	if err != nil {
		return nil, err
	}
	cfg.ExecutorPath = resolved
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Timeout < 0 || cfg.Timeout > MaxTimeout {
		return nil, ErrInvalidConfig
	}
	if cfg.MaxOutputBytes == 0 {
		cfg.MaxOutputBytes = MaxStageOutputBytes
	}
	if cfg.MaxOutputBytes > MaxStageOutputBytes {
		return nil, ErrInvalidConfig
	}
	names := append([]string{st.GraphFile}, st.WeightFiles...)
	if len(names) == 0 || len(names) > 257 {
		return nil, ErrInvalidConfig
	}
	seen := map[string]bool{}
	graphFile, ok := files[st.GraphFile]
	if !ok || !validSHA256Hex(graphFile.SHA256) || graphFile.Path == "" || graphFile.Size == 0 || graphFile.Size > onnx.MaxGraphBytes {
		return nil, ErrInvalidConfig
	}
	graphDir, err := filepath.Abs(filepath.Dir(graphFile.Path))
	if err != nil {
		return nil, ErrInvalidConfig
	}
	verified := make([]verifiedFile, 0, len(names))
	var weights []File
	for _, name := range names {
		if seen[name] {
			return nil, ErrInvalidConfig
		}
		seen[name] = true
		f, ok := files[name]
		if !ok || !validSHA256Hex(f.SHA256) || f.Path == "" || f.Size == 0 ||
			(f.Name != "" && f.Name != name) {
			return nil, ErrInvalidConfig
		}
		f.Name = name
		dir, err := filepath.Abs(filepath.Dir(f.Path))
		if err != nil || dir != graphDir {
			return nil, ErrInvalidConfig
		}
		info, err := hashVerifiedFile(f.Path, f.Size, f.SHA256)
		if err != nil {
			return nil, err
		}
		verified = append(verified, verifiedFile{file: f, size: info.Size(), modTime: info.ModTime()})
		if name == st.GraphFile {
			graphFile = f
		} else {
			weights = append(weights, f)
		}
	}
	graphBytes, err := os.ReadFile(graphFile.Path)
	if err != nil || len(graphBytes) == 0 || len(graphBytes) > onnx.MaxGraphBytes {
		return nil, ErrInvalidFile
	}
	info, err := onnx.ValidateModel(graphBytes, onnx.ValidateOptions{
		AllowedOps:         st.Ops,
		AllowedWeightFiles: st.WeightFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFile, err)
	}
	if len(info.Inputs) != 1 || len(info.Outputs) != 1 ||
		!matchGraphTensor(st.Inputs[0], info.Inputs[0]) || !matchGraphTensor(st.Outputs[0], info.Outputs[0]) {
		return nil, fmt.Errorf("%w: graph input/output does not match signed stage descriptor", ErrInvalidConfig)
	}
	// The descriptor may not hide or omit external weights referenced by the
	// graph: every external weight must be a verified stage weight file.
	if len(info.ExternalWeights) > 0 || len(st.WeightFiles) > 0 {
		allowed := map[string]bool{}
		for _, w := range st.WeightFiles {
			allowed[w] = true
		}
		for _, w := range info.ExternalWeights {
			if !allowed[w] {
				return nil, ErrInvalidFile
			}
		}
	}
	echo := sharedproto.TensorSpec{Name: st.Inputs[0].Name, DType: st.Inputs[0].DType}
	for _, d := range st.Inputs[0].Shape {
		if d.Sequence {
			echo.Shape = append(echo.Shape, 1)
		} else {
			echo.Shape = append(echo.Shape, d.Fixed)
		}
	}
	if _, err := sharedproto.ValidateTensorSpec(echo); err != nil {
		return nil, ErrInvalidConfig
	}
	return &Stage{
		cfg: cfg, manifest: manifestRef, id: st.ID, files: verified,
		graph: graphFile, weights: weights, input: st.Inputs[0], output: st.Outputs[0],
		ops: append([]string(nil), st.Ops...), echoInput: echo,
	}, nil
}

func matchGraphTensor(pattern pipeline.TensorSpec, actual onnx.TensorType) bool {
	if pattern.Name != actual.Name || pattern.DType != actual.DType || len(pattern.Shape) != len(actual.Shape) {
		return false
	}
	for i, dim := range pattern.Shape {
		if dim.Sequence {
			continue
		}
		if actual.Shape[i].Dynamic || actual.Shape[i].Fixed != dim.Fixed {
			return false
		}
	}
	return true
}

func matchConcreteTensor(pattern pipeline.TensorSpec, actual sharedproto.TensorSpec) bool {
	if pattern.Name != actual.Name || pattern.DType != actual.DType || len(pattern.Shape) != len(actual.Shape) {
		return false
	}
	for i, dim := range pattern.Shape {
		if dim.Sequence {
			if actual.Shape[i] == 0 {
				return false
			}
			continue
		}
		if actual.Shape[i] != dim.Fixed {
			return false
		}
	}
	return true
}

// Manifest returns the manifest digest bound to the stage.
func (s *Stage) Manifest() string {
	if s == nil {
		return ""
	}
	return s.manifest
}

// ID returns the stage identifier.
func (s *Stage) ID() string {
	if s == nil {
		return ""
	}
	return s.id
}

// EchoInput returns the valid concrete tensor-spec echo used in stage_accept.
// Actual per-request inputs are validated against the descriptor pattern.
func (s *Stage) EchoInput() sharedproto.TensorSpec {
	if s == nil {
		return sharedproto.TensorSpec{}
	}
	out := s.echoInput
	out.Shape = append([]uint64(nil), s.echoInput.Shape...)
	return out
}

// ValidateInput checks a concrete input tensor spec against the signed
// descriptor pattern and protocol bounds.
func (s *Stage) ValidateInput(spec sharedproto.TensorSpec) error {
	if s == nil || !matchConcreteTensor(s.input, spec) {
		return ErrInvalidInput
	}
	if _, err := sharedproto.ValidateTensorSpec(spec); err != nil {
		return ErrInvalidInput
	}
	return nil
}

func (s *Stage) recheckFiles() error {
	if s == nil {
		return ErrInvalidConfig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.files {
		vf := &s.files[i]
		info, err := os.Lstat(vf.file.Path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 ||
			info.Size() != vf.size || uint64(info.Size()) != vf.file.Size {
			return ErrInvalidFile
		}
		if info.ModTime().Equal(vf.modTime) {
			continue
		}
		checked, err := hashVerifiedFile(vf.file.Path, vf.file.Size, vf.file.SHA256)
		if err != nil {
			return ErrInvalidFile
		}
		vf.modTime = checked.ModTime()
		vf.size = checked.Size()
	}
	return nil
}

// ExecuteStage runs one stage via the qm-stage-exec process boundary. It
// verifies tensor specs/bounds before spawning and validates the returned
// output spec/data against the signed descriptor before returning.
func (s *Stage) ExecuteStage(ctx context.Context, leaseID string, input sharedproto.TensorSpec, inputData []byte) (sharedproto.TensorSpec, []byte, error) {
	if s == nil || ctx == nil || leaseID == "" {
		return sharedproto.TensorSpec{}, nil, ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return sharedproto.TensorSpec{}, nil, err
	}
	if err := s.ValidateInput(input); err != nil {
		return sharedproto.TensorSpec{}, nil, err
	}
	if err := sharedproto.ValidateStageTensorData(input, inputData); err != nil || uint64(len(inputData)) > MaxStageInputBytes {
		return sharedproto.TensorSpec{}, nil, ErrInvalidInput
	}
	if err := s.recheckFiles(); err != nil {
		return sharedproto.TensorSpec{}, nil, err
	}
	req := HelperRequest{
		Schema: ProtocolSchema, GraphPath: s.graph.Path,
		Input:              TensorDesc{Name: input.Name, DType: input.DType, Shape: append([]uint64(nil), input.Shape...)},
		OutputName:         s.output.Name,
		AllowedOps:         append([]string(nil), s.ops...),
		AllowedWeightFiles: make([]string, 0, len(s.weights)),
		DataBytes:          uint64(len(inputData)),
		MaxOutputBytes:     s.cfg.MaxOutputBytes,
	}
	for _, w := range s.weights {
		req.AllowedWeightFiles = append(req.AllowedWeightFiles, w.Name)
	}
	if err := ValidateHelperRequest(&req); err != nil {
		return sharedproto.TensorSpec{}, nil, ErrInvalidConfig
	}
	var payload bytes.Buffer
	if err := WriteHeader(&payload, &req); err != nil {
		return sharedproto.TensorSpec{}, nil, ErrProtocol
	}
	if _, err := payload.Write(inputData); err != nil {
		return sharedproto.TensorSpec{}, nil, ErrProtocol
	}
	defer zeroBytes(payload.Bytes())
	args := []string(nil)
	if s.cfg.OnnxRuntimePath != "" {
		args = append(args, "-onnxruntime", s.cfg.OnnxRuntimePath)
	}
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, s.cfg.ExecutorPath, args...)
	cmd.Stdin = bytes.NewReader(payload.Bytes())
	outLimit := MaxHeaderBytes + int(s.cfg.MaxOutputBytes) + 1
	out := &boundedBuffer{limit: outLimit}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	runErr := cmd.Run()
	if out.overflow {
		return sharedproto.TensorSpec{}, nil, ErrOutputTooLarge
	}
	if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return sharedproto.TensorSpec{}, nil, ErrTimeout
	}
	if ctx.Err() != nil {
		return sharedproto.TensorSpec{}, nil, ctx.Err()
	}
	raw := out.buf.Bytes()
	defer zeroBytes(raw)
	reader := bytes.NewReader(raw)
	var resp HelperResponse
	headerErr := ReadHeader(reader, &resp)
	if headerErr == nil {
		if resp.Schema != ProtocolSchema {
			return sharedproto.TensorSpec{}, nil, ErrProtocol
		}
		if resp.DataBytes > s.cfg.MaxOutputBytes {
			return sharedproto.TensorSpec{}, nil, ErrOutputTooLarge
		}
		if !resp.OK {
			if resp.Output != nil || resp.DataBytes != 0 || resp.ErrorCode == "" || len(resp.ErrorCode) > 64 {
				return sharedproto.TensorSpec{}, nil, ErrProtocol
			}
			return sharedproto.TensorSpec{}, nil, fmt.Errorf("%w: %s", ErrHelperRejected, resp.ErrorCode)
		}
		if runErr != nil {
			return sharedproto.TensorSpec{}, nil, ErrExecutor
		}
		if resp.Output == nil || resp.ErrorCode != "" || uint64(reader.Len()) != resp.DataBytes || resp.DataBytes == 0 {
			return sharedproto.TensorSpec{}, nil, ErrProtocol
		}
		if resp.Output.Name != s.output.Name {
			return sharedproto.TensorSpec{}, nil, ErrInvalidOutput
		}
		outData := make([]byte, int(resp.DataBytes))
		if _, err := io.ReadFull(reader, outData); err != nil {
			return sharedproto.TensorSpec{}, nil, ErrProtocol
		}
		actual := sharedproto.TensorSpec{Name: resp.Output.Name, DType: resp.Output.DType, Shape: append([]uint64(nil), resp.Output.Shape...)}
		if _, err := sharedproto.ValidateTensorSpec(actual); err != nil {
			return sharedproto.TensorSpec{}, nil, ErrInvalidOutput
		}
		if !matchConcreteTensor(s.output, actual) {
			return sharedproto.TensorSpec{}, nil, ErrInvalidOutput
		}
		if err := sharedproto.ValidateStageTensorData(actual, outData); err != nil {
			return sharedproto.TensorSpec{}, nil, ErrInvalidOutput
		}
		return actual, outData, nil
	}
	if runErr != nil {
		if errors.Is(runErr, exec.ErrNotFound) {
			return sharedproto.TensorSpec{}, nil, ErrInvalidConfig
		}
		return sharedproto.TensorSpec{}, nil, ErrExecutor
	}
	return sharedproto.TensorSpec{}, nil, ErrProtocol
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

type boundedBuffer struct {
	limit    int
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.overflow = true
		return 0, ErrOutputTooLarge
	}
	return b.buf.Write(p)
}
