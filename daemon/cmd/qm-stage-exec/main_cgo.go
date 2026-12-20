//go:build cgo

package main

import (
	"io"
	"os"
	"path/filepath"
	"unsafe"

	ort "github.com/yalue/onnxruntime_go"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

const (
	maxStageDataBytes = 1 << 20
	maxTensorElements = uint64(1) << 40
)

var dtypeSizes = map[string]uint64{
	"f32": 4, "f16": 2, "bf16": 2, "i8": 1, "u8": 1,
	"i16": 2, "u16": 2, "i32": 4, "u32": 4, "i64": 8, "u64": 8,
}

func dtypeToORT(dtype string) (ort.TensorElementDataType, bool) {
	switch dtype {
	case "f32":
		return ort.TensorElementDataTypeFloat, true
	case "f16":
		return ort.TensorElementDataTypeFloat16, true
	case "bf16":
		return ort.TensorElementDataTypeBFloat16, true
	case "i8":
		return ort.TensorElementDataTypeInt8, true
	case "u8":
		return ort.TensorElementDataTypeUint8, true
	case "i16":
		return ort.TensorElementDataTypeInt16, true
	case "u16":
		return ort.TensorElementDataTypeUint16, true
	case "i32":
		return ort.TensorElementDataTypeInt32, true
	case "u32":
		return ort.TensorElementDataTypeUint32, true
	case "i64":
		return ort.TensorElementDataTypeInt64, true
	case "u64":
		return ort.TensorElementDataTypeUint64, true
	default:
		return 0, false
	}
}

func ortToDtype(dt ort.TensorElementDataType) (string, bool) {
	switch dt {
	case ort.TensorElementDataTypeFloat:
		return "f32", true
	case ort.TensorElementDataTypeFloat16:
		return "f16", true
	case ort.TensorElementDataTypeBFloat16:
		return "bf16", true
	case ort.TensorElementDataTypeInt8:
		return "i8", true
	case ort.TensorElementDataTypeUint8:
		return "u8", true
	case ort.TensorElementDataTypeInt16:
		return "i16", true
	case ort.TensorElementDataTypeUint16:
		return "u16", true
	case ort.TensorElementDataTypeInt32:
		return "i32", true
	case ort.TensorElementDataTypeUint32:
		return "u32", true
	case ort.TensorElementDataTypeInt64:
		return "i64", true
	case ort.TensorElementDataTypeUint64:
		return "u64", true
	default:
		return "", false
	}
}

func tensorDataBytes(desc stageexec.TensorDesc) (uint64, bool) {
	esize, ok := dtypeSizes[desc.DType]
	if !ok {
		return 0, false
	}
	elems := uint64(1)
	for _, d := range desc.Shape {
		if d == 0 || d > (1<<31) || elems > maxTensorElements/d {
			return 0, false
		}
		elems *= d
	}
	if elems > maxTensorElements/esize {
		return 0, false
	}
	return elems * esize, true
}

func shapeToInt64(shape []uint64) []int64 {
	out := make([]int64, len(shape))
	for i, d := range shape {
		out[i] = int64(d)
	}
	return out
}

func shapeToUint64(shape ort.Shape) ([]uint64, bool) {
	out := make([]uint64, len(shape))
	for i, d := range shape {
		if d <= 0 {
			return nil, false
		}
		out[i] = uint64(d)
	}
	return out, len(out) > 0 && len(out) <= 8
}

func tensorSliceBytes[T any](data []T) []byte {
	if len(data) == 0 {
		return nil
	}
	var zero T
	size := int(unsafe.Sizeof(zero))
	out := make([]byte, len(data)*size)
	copy(out, unsafe.Slice((*byte)(unsafe.Pointer(&data[0])), len(out)))
	return out
}

func extractOutput(v ort.Value) ([]byte, string, []uint64, bool) {
	shape, ok := shapeToUint64(v.GetShape())
	if !ok {
		return nil, "", nil, false
	}
	var data []byte
	switch t := v.(type) {
	case *ort.CustomDataTensor:
		data = append([]byte(nil), t.GetData()...)
	case *ort.Tensor[float32]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[float64]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[int8]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[uint8]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[int16]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[uint16]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[int32]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[uint32]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[int64]:
		data = tensorSliceBytes(t.GetData())
	case *ort.Tensor[uint64]:
		data = tensorSliceBytes(t.GetData())
	default:
		return nil, "", nil, false
	}
	dtype, ok := ortToDtype(ort.TensorElementDataType(v.DataType()))
	if !ok || len(data) == 0 {
		return nil, "", nil, false
	}
	return data, dtype, shape, true
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func writeHelperError(out io.Writer, code string) int {
	_ = stageexec.WriteHeader(out, stageexec.HelperResponse{
		Schema: stageexec.ProtocolSchema, OK: false, ErrorCode: code,
	})
	return 2
}

func readInputData(in io.Reader, n uint64) ([]byte, bool) {
	if n == 0 || n > maxStageDataBytes {
		return nil, false
	}
	data := make([]byte, int(n))
	if _, err := io.ReadFull(in, data); err != nil {
		zeroBytes(data)
		return nil, false
	}
	var extra [1]byte
	if got, err := in.Read(extra[:]); got != 0 || (err != nil && err != io.EOF) {
		zeroBytes(data)
		return nil, false
	}
	return data, true
}

func validateGraphForRequest(req *stageexec.HelperRequest) (*onnx.ModelInfo, bool) {
	info, err := os.Lstat(req.GraphPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > onnx.MaxGraphBytes {
		return nil, false
	}
	raw, err := os.ReadFile(req.GraphPath)
	if err != nil || len(raw) == 0 || len(raw) > onnx.MaxGraphBytes {
		return nil, false
	}
	model, err := onnx.ValidateModel(raw, onnx.ValidateOptions{
		AllowedOps:         req.AllowedOps,
		AllowedWeightFiles: req.AllowedWeightFiles,
	})
	if err != nil {
		return nil, false
	}
	if len(model.Inputs) != 1 || len(model.Outputs) != 1 ||
		model.Inputs[0].Name != req.Input.Name || model.Inputs[0].DType != req.Input.DType ||
		len(model.Inputs[0].Shape) != len(req.Input.Shape) ||
		model.Outputs[0].Name != req.OutputName {
		return nil, false
	}
	for i, dim := range model.Inputs[0].Shape {
		if !dim.Dynamic && dim.Fixed != req.Input.Shape[i] {
			return nil, false
		}
	}
	// External weight files must be ordinary files colocated with the graph;
	// the daemon has already verified their manifest hashes.
	graphDir := filepath.Dir(req.GraphPath)
	for _, name := range model.ExternalWeights {
		if name == "" || filepath.Base(name) != name {
			return nil, false
		}
		fi, err := os.Lstat(filepath.Join(graphDir, name))
		if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
			return nil, false
		}
	}
	return model, true
}

func executeStageRequest(req *stageexec.HelperRequest, data []byte, onnxRuntime string) ([]byte, stageexec.TensorDesc, string) {
	if _, ok := validateGraphForRequest(req); !ok {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrGraphRejected
	}
	ort.SetSharedLibraryPath(onnxRuntime)
	if err := ort.InitializeEnvironment(ort.WithLogLevelFatal()); err != nil {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrRuntimeUnavail
	}
	defer ort.DestroyEnvironment()
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrSessionFailed
	}
	defer opts.Destroy()
	_ = opts.SetLogSeverityLevel(ort.LoggingLevelFatal)
	_ = opts.SetIntraOpNumThreads(1)
	_ = opts.SetInterOpNumThreads(1)
	_ = opts.SetCpuMemArena(false)
	_ = opts.SetMemPattern(false)
	session, err := ort.NewDynamicAdvancedSession(req.GraphPath, []string{req.Input.Name}, []string{req.OutputName}, opts)
	if err != nil {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrSessionFailed
	}
	defer session.Destroy()
	dt, ok := dtypeToORT(req.Input.DType)
	if !ok {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrInputInvalid
	}
	inputCopy := append([]byte(nil), data...)
	defer zeroBytes(inputCopy)
	input, err := ort.NewCustomDataTensor(shapeToInt64(req.Input.Shape), inputCopy, dt)
	if err != nil {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrInputInvalid
	}
	defer input.Destroy()
	outputs := []ort.Value{nil}
	if err := session.Run([]ort.Value{input}, outputs); err != nil || len(outputs) != 1 || outputs[0] == nil {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrRunFailed
	}
	output := outputs[0]
	defer output.Destroy()
	outData, dtype, shape, ok := extractOutput(output)
	if !ok {
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrOutputInvalid
	}
	if uint64(len(outData)) > req.MaxOutputBytes || len(outData) > maxStageDataBytes {
		zeroBytes(outData)
		return nil, stageexec.TensorDesc{}, stageexec.HelperErrOutputTooLarge
	}
	return outData, stageexec.TensorDesc{Name: req.OutputName, DType: dtype, Shape: shape}, ""
}

func runStageHelper(in io.Reader, out io.Writer, onnxRuntime string) int {
	var req stageexec.HelperRequest
	if err := stageexec.ReadHeader(in, &req); err != nil {
		return writeHelperError(out, stageexec.HelperErrInvalidRequest)
	}
	if err := stageexec.ValidateHelperRequest(&req); err != nil {
		return writeHelperError(out, stageexec.HelperErrInvalidRequest)
	}
	expected, ok := tensorDataBytes(req.Input)
	if !ok || expected != req.DataBytes {
		return writeHelperError(out, stageexec.HelperErrInvalidRequest)
	}
	data, ok := readInputData(in, req.DataBytes)
	if !ok {
		return writeHelperError(out, stageexec.HelperErrInputInvalid)
	}
	defer zeroBytes(data)
	outData, output, errCode := executeStageRequest(&req, data, onnxRuntime)
	if errCode != "" {
		zeroBytes(outData)
		return writeHelperError(out, errCode)
	}
	defer zeroBytes(outData)
	if err := stageexec.WriteHeader(out, stageexec.HelperResponse{
		Schema: stageexec.ProtocolSchema, OK: true, Output: &output, DataBytes: uint64(len(outData)),
	}); err != nil {
		return 2
	}
	if _, err := out.Write(outData); err != nil {
		return 2
	}
	return 0
}
