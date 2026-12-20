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
	inputs    []pipeline.TensorSpec
	outputs   []pipeline.TensorSpec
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
	if !validManifestRef(manifestRef) || len(st.Inputs) == 0 || len(st.Outputs) == 0 ||
		len(st.Inputs) > sharedproto.MaxStageTensors || len(st.Outputs) > sharedproto.MaxStageTensors {
		return nil, ErrInvalidConfig
	}
	if st.ID == "" || st.GraphFile == "" {
		return nil, ErrInvalidConfig
	}
	if st.Compression != "" && st.Compression != "none" {
		return nil, fmt.Errorf("%w: compressed stage graph/weights not implemented", ErrUnsupportedStage)
	}
	allNames := map[string]bool{}
	for _, ts := range append(append([]pipeline.TensorSpec(nil), st.Inputs...), st.Outputs...) {
		if err := pipeline.ValidateTensor(ts); err != nil || allNames[ts.Name] {
			return nil, ErrInvalidConfig
		}
		allNames[ts.Name] = true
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
	if !matchGraphTensors(st.Inputs, info.Inputs) || !matchGraphTensors(st.Outputs, info.Outputs) {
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
		graph: graphFile, weights: weights,
		inputs:  append([]pipeline.TensorSpec(nil), st.Inputs...),
		outputs: append([]pipeline.TensorSpec(nil), st.Outputs...),
		ops:     append([]string(nil), st.Ops...), echoInput: echo,
	}, nil
}

func matchGraphTensors(patterns []pipeline.TensorSpec, actuals []onnx.TensorType) bool {
	if len(patterns) != len(actuals) {
		return false
	}
	byName := make(map[string]onnx.TensorType, len(actuals))
	for _, a := range actuals {
		if _, dup := byName[a.Name]; dup {
			return false
		}
		byName[a.Name] = a
	}
	for _, p := range patterns {
		a, ok := byName[p.Name]
		if !ok || !matchGraphTensor(p, a) {
			return false
		}
	}
	return true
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

// ValidateInput checks one concrete input tensor spec against any signed
// descriptor input pattern and protocol bounds.
func (s *Stage) ValidateInput(spec sharedproto.TensorSpec) error {
	if s == nil {
		return ErrInvalidInput
	}
	for _, p := range s.inputs {
		if p.Name != spec.Name {
			continue
		}
		if !matchConcreteTensor(p, spec) {
			return ErrInvalidInput
		}
		if _, err := sharedproto.ValidateTensorSpec(spec); err != nil {
			return ErrInvalidInput
		}
		return nil
	}
	return ErrInvalidInput
}

// ValidateInputs checks the complete named input set against the signed stage
// descriptor patterns and total payload bound.
func (s *Stage) ValidateInputs(inputs []sharedproto.StageTensor) error {
	if s == nil || len(inputs) != len(s.inputs) {
		return ErrInvalidInput
	}
	byName := make(map[string]sharedproto.StageTensor, len(inputs))
	for i := range inputs {
		t := inputs[i]
		if _, dup := byName[t.Tensor.Name]; dup {
			return ErrInvalidInput
		}
		byName[t.Tensor.Name] = t
	}
	total := 0
	for _, pattern := range s.inputs {
		t, ok := byName[pattern.Name]
		if !ok || !matchConcreteTensor(pattern, t.Tensor) ||
			sharedproto.ValidateStageTensorData(t.Tensor, t.Data) != nil {
			return ErrInvalidInput
		}
		total += len(t.Data)
		if total > sharedproto.MaxStageTensorBytes {
			return ErrInvalidInput
		}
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

// ExecuteStage runs a single-input/single-output stage via the process
// boundary. It is retained for compatibility with sharednode.StageExecutor.
func (s *Stage) ExecuteStage(ctx context.Context, leaseID string, input sharedproto.TensorSpec, inputData []byte) (sharedproto.TensorSpec, []byte, error) {
	if s == nil || len(s.inputs) != 1 || len(s.outputs) != 1 {
		return sharedproto.TensorSpec{}, nil, ErrUnsupportedStage
	}
	outputs, err := s.ExecuteStageTensors(ctx, leaseID, []sharedproto.StageTensor{{Tensor: input, Data: inputData}})
	if err != nil {
		return sharedproto.TensorSpec{}, nil, err
	}
	if len(outputs) != 1 {
		return sharedproto.TensorSpec{}, nil, ErrInvalidOutput
	}
	return outputs[0].Tensor, outputs[0].Data, nil
}

func tensorDesc(spec sharedproto.TensorSpec) TensorDesc {
	return TensorDesc{Name: spec.Name, DType: spec.DType, Shape: append([]uint64(nil), spec.Shape...)}
}

func (s *Stage) orderedInputs(inputs []sharedproto.StageTensor) ([]sharedproto.StageTensor, error) {
	if err := s.ValidateInputs(inputs); err != nil {
		return nil, err
	}
	byName := make(map[string]sharedproto.StageTensor, len(inputs))
	for _, in := range inputs {
		byName[in.Tensor.Name] = in
	}
	ordered := make([]sharedproto.StageTensor, len(s.inputs))
	for i, pattern := range s.inputs {
		ordered[i] = byName[pattern.Name]
	}
	return ordered, nil
}

// ExecuteStageTensors runs one stage with named input/output tensors through
// the separate qm-stage-exec process boundary.
func (s *Stage) ExecuteStageTensors(ctx context.Context, leaseID string, inputs []sharedproto.StageTensor) ([]sharedproto.StageTensor, error) {
	if s == nil || ctx == nil || leaseID == "" {
		return nil, ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	orderedInputs, err := s.orderedInputs(inputs)
	if err != nil {
		if strings.Contains(err.Error(), "input") {
			return nil, ErrInvalidInput
		}
		return nil, ErrInvalidInput
	}
	if err := s.recheckFiles(); err != nil {
		return nil, err
	}
	single := len(s.inputs) == 1 && len(s.outputs) == 1
	req := HelperRequest{
		Schema: ProtocolSchema, GraphPath: s.graph.Path,
		AllowedOps:         append([]string(nil), s.ops...),
		AllowedWeightFiles: make([]string, 0, len(s.weights)),
		MaxOutputBytes:     s.cfg.MaxOutputBytes,
	}
	var payloadData []byte
	if single {
		req.Input = tensorDesc(orderedInputs[0].Tensor)
		req.OutputName = s.outputs[0].Name
		req.DataBytes = uint64(len(orderedInputs[0].Data))
		payloadData = orderedInputs[0].Data
	} else {
		for i := range orderedInputs {
			req.Inputs = append(req.Inputs, tensorDesc(orderedInputs[i].Tensor))
			payloadData = append(payloadData, orderedInputs[i].Data...)
		}
		for _, out := range s.outputs {
			req.Outputs = append(req.Outputs, out.Name)
		}
		req.DataBytes = uint64(len(payloadData))
	}
	for _, w := range s.weights {
		req.AllowedWeightFiles = append(req.AllowedWeightFiles, w.Name)
	}
	if err := ValidateHelperRequest(&req); err != nil {
		return nil, ErrInvalidConfig
	}
	var payload bytes.Buffer
	if err := WriteHeader(&payload, &req); err != nil {
		return nil, ErrProtocol
	}
	if _, err := payload.Write(payloadData); err != nil {
		return nil, ErrProtocol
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
		return nil, ErrOutputTooLarge
	}
	if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return nil, ErrTimeout
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	raw := out.buf.Bytes()
	defer zeroBytes(raw)
	reader := bytes.NewReader(raw)
	var resp HelperResponse
	headerErr := ReadHeader(reader, &resp)
	if headerErr != nil {
		if runErr != nil {
			if errors.Is(runErr, exec.ErrNotFound) {
				return nil, ErrInvalidConfig
			}
			return nil, ErrExecutor
		}
		return nil, ErrProtocol
	}
	if resp.Schema != ProtocolSchema {
		return nil, ErrProtocol
	}
	if resp.DataBytes > s.cfg.MaxOutputBytes {
		return nil, ErrOutputTooLarge
	}
	if !resp.OK {
		if resp.Output != nil || len(resp.Outputs) != 0 || resp.DataBytes != 0 || resp.ErrorCode == "" || len(resp.ErrorCode) > 64 {
			return nil, ErrProtocol
		}
		return nil, fmt.Errorf("%w: %s", ErrHelperRejected, resp.ErrorCode)
	}
	if runErr != nil {
		return nil, ErrExecutor
	}
	if resp.ErrorCode != "" || resp.DataBytes == 0 {
		return nil, ErrProtocol
	}
	if single {
		if resp.Output == nil || len(resp.Outputs) != 0 || uint64(reader.Len()) != resp.DataBytes {
			return nil, ErrProtocol
		}
		outData := make([]byte, int(resp.DataBytes))
		if _, err := io.ReadFull(reader, outData); err != nil {
			return nil, ErrProtocol
		}
		actual := sharedproto.TensorSpec{Name: resp.Output.Name, DType: resp.Output.DType, Shape: append([]uint64(nil), resp.Output.Shape...)}
		if _, err := sharedproto.ValidateTensorSpec(actual); err != nil {
			return nil, ErrInvalidOutput
		}
		if !matchConcreteTensor(s.outputs[0], actual) || sharedproto.ValidateStageTensorData(actual, outData) != nil {
			return nil, ErrInvalidOutput
		}
		return []sharedproto.StageTensor{{Tensor: actual, Data: outData}}, nil
	}
	if resp.Output != nil || len(resp.Outputs) != len(s.outputs) || uint64(reader.Len()) != resp.DataBytes {
		return nil, ErrInvalidOutput
	}
	allData := make([]byte, int(resp.DataBytes))
	if _, err := io.ReadFull(reader, allData); err != nil {
		return nil, ErrProtocol
	}
	patterns := make(map[string]pipeline.TensorSpec, len(s.outputs))
	for _, p := range s.outputs {
		patterns[p.Name] = p
	}
	byName := make(map[string]sharedproto.StageTensor, len(resp.Outputs))
	offset := 0
	for _, outDesc := range resp.Outputs {
		pattern, ok := patterns[outDesc.Name]
		if !ok {
			return nil, ErrInvalidOutput
		}
		if _, dup := byName[outDesc.Name]; dup {
			return nil, ErrInvalidOutput
		}
		actual := sharedproto.TensorSpec{Name: outDesc.Name, DType: outDesc.DType, Shape: append([]uint64(nil), outDesc.Shape...)}
		if _, err := sharedproto.ValidateTensorSpec(actual); err != nil || !matchConcreteTensor(pattern, actual) {
			return nil, ErrInvalidOutput
		}
		size, ok := TensorDescBytes(outDesc)
		if !ok || size == 0 || uint64(offset) > uint64(len(allData)) || size > uint64(len(allData)-offset) {
			return nil, ErrInvalidOutput
		}
		chunk := append([]byte(nil), allData[offset:offset+int(size)]...)
		if sharedproto.ValidateStageTensorData(actual, chunk) != nil {
			return nil, ErrInvalidOutput
		}
		byName[outDesc.Name] = sharedproto.StageTensor{Tensor: actual, Data: chunk}
		offset += int(size)
	}
	if offset != len(allData) || len(byName) != len(s.outputs) {
		return nil, ErrInvalidOutput
	}
	ordered := make([]sharedproto.StageTensor, len(s.outputs))
	for i, pattern := range s.outputs {
		ordered[i] = byName[pattern.Name]
	}
	return ordered, nil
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
