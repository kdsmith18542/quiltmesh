package sharednode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/compression"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func stageInputFail(ctx context.Context, link Link, lease, reason string) ([]StageTensor, error) {
	_ = link.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeStageError, Lease: lease, Code: sharedproto.ErrCodeBadTensor,
	})
	return nil, fmt.Errorf("%w: %s", ErrProtocol, reason)
}

func setStageTensorPos(msg *sharedproto.Message, index, count uint64) {
	if count > 1 || index > 0 {
		msg.TensorIndex = index
		msg.TensorCount = count
	}
}

func sendStageInput(ctx context.Context, link Link, lease string, tensor sharedproto.TensorSpec, data []byte, index, count uint64, codec string) error {
	wireCodec, ok := compression.Normalize(codec)
	if !ok {
		return ErrInvalidConfig
	}
	wireData := data
	used := ""
	if wireCodec != "" {
		var err error
		wireData, used, err = compression.Compress(wireCodec, data)
		if err != nil {
			return ErrInvalidConfig
		}
	}
	if len(wireData) <= sharedproto.MaxStageChunkBytes {
		msg := &sharedproto.Message{
			Type: sharedproto.TypeStageInput, Lease: lease, Step: 0, Tensor: tensor,
			Data: append([]byte(nil), wireData...), SHA256: sharedproto.HashBytes(wireData),
			Compression: used,
		}
		setStageTensorPos(msg, index, count)
		return link.SendMessage(ctx, msg)
	}
	chunks := (len(wireData) + sharedproto.MaxStageChunkBytes - 1) / sharedproto.MaxStageChunkBytes
	if chunks <= 0 || chunks > sharedproto.MaxStageChunks {
		return ErrInvalidConfig
	}
	for i := 0; i < chunks; i++ {
		start := i * sharedproto.MaxStageChunkBytes
		end := start + sharedproto.MaxStageChunkBytes
		if end > len(wireData) {
			end = len(wireData)
		}
		chunk := wireData[start:end]
		msg := &sharedproto.Message{
			Type: sharedproto.TypeStageInputChunk, Lease: lease, Step: 0, Tensor: tensor,
			Data: append([]byte(nil), chunk...), SHA256: sharedproto.HashBytes(chunk),
			ChunkIndex: uint64(i), Final: i == chunks-1, Compression: used,
		}
		setStageTensorPos(msg, index, count)
		if err := link.SendMessage(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}

func stageInputMsgCommon(msg *sharedproto.Message, lease string, index, count uint64) bool {
	if msg.Lease != lease || msg.Step != 0 || msg.SHA256 != sharedproto.HashBytes(msg.Data) {
		return false
	}
	msgIdx, msgCount := sharedproto.StageTensorPosition(msg)
	return msgIdx == index && msgCount == count
}

func inputCompressionAllowed(msgCompression, allowed string) bool {
	if msgCompression == "" {
		return true
	}
	return allowed != "" && msgCompression == allowed
}

// receiveStageInputs accepts one or more named tensor inputs, each delivered
// as one complete frame or a bounded chunk stream. The count is carried on the
// wire and every tensor is bounded by MaxStageTensorBytes with a total step
// payload cap of the same value. Manfest-allowlisted zstd/lz4 compression is
// expanded with an exact expected-size bound before validation/execution.
func receiveStageInputs(ctx context.Context, link Link, lease string, expected sharedproto.TensorSpec,
	validateInput func(sharedproto.TensorSpec) bool, validateInputs func([]StageTensor) error,
	allowedCompression string) ([]StageTensor, error) {
	allowedCodec, ok := compression.Normalize(allowedCompression)
	if !ok {
		return nil, ErrInvalidConfig
	}
	first, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive stage_input: %v", ErrProtocol, err)
	}
	_, count := sharedproto.StageTensorPosition(first)
	if count == 0 || count > sharedproto.MaxStageTensors {
		return stageInputFail(ctx, link, lease, "invalid stage_input tensor count")
	}
	inputs := make([]StageTensor, 0, count)
	seenNames := map[string]bool{}
	totalWireBytes, totalRawBytes := 0, 0
	nextMsg := first
	for idx := uint64(0); idx < count; idx++ {
		msg := nextMsg
		nextMsg = nil
		if !stageInputMsgCommon(msg, lease, idx, count) {
			return stageInputFail(ctx, link, lease, "invalid stage_input fields")
		}
		msgComp, ok := compression.Normalize(msg.Compression)
		if !ok || !inputCompressionAllowed(msgComp, allowedCodec) {
			return stageInputFail(ctx, link, lease, "invalid stage_input compression")
		}
		var tensor sharedproto.TensorSpec
		var data []byte
		wireBytes := 0
		switch msg.Type {
		case sharedproto.TypeStageInput:
			tensor = msg.Tensor
			expectedBytes, verr := sharedproto.ValidateTensorSpec(tensor)
			if verr != nil || expectedBytes == 0 || expectedBytes > sharedproto.MaxStageTensorBytes {
				return stageInputFail(ctx, link, lease, "invalid stage_input tensor")
			}
			wireBytes = len(msg.Data)
			if msgComp != "" {
				if uint64(wireBytes) > expectedBytes {
					return stageInputFail(ctx, link, lease, "stage_input compressed data too large")
				}
				data, err = compression.Decompress(msgComp, msg.Data, expectedBytes)
				if err != nil {
					return stageInputFail(ctx, link, lease, "invalid compressed stage_input")
				}
			} else {
				data = append([]byte(nil), msg.Data...)
			}
		case sharedproto.TypeStageInputChunk:
			tensor = msg.Tensor
			expectedBytes, verr := sharedproto.ValidateTensorSpec(tensor)
			if verr != nil || expectedBytes == 0 || expectedBytes > sharedproto.MaxStageTensorBytes {
				return stageInputFail(ctx, link, lease, "invalid stage_input tensor")
			}
			var buf bytes.Buffer
			if expectedBytes <= 1<<20 {
				buf.Grow(int(expectedBytes))
			}
			chunkIndex := uint64(0)
			chunks := 0
			tensorComp := msgComp
			for {
				if !stageInputMsgCommon(msg, lease, idx, count) ||
					msg.Type != sharedproto.TypeStageInputChunk ||
					!sameTensor(msg.Tensor, tensor) || msg.ChunkIndex != chunkIndex ||
					len(msg.Data) == 0 || len(msg.Data) > sharedproto.MaxStageChunkBytes {
					return stageInputFail(ctx, link, lease, "invalid stage_input chunk")
				}
				chunkComp, cok := compression.Normalize(msg.Compression)
				if !cok || chunkComp != tensorComp {
					return stageInputFail(ctx, link, lease, "invalid stage_input chunk compression")
				}
				if uint64(buf.Len())+uint64(len(msg.Data)) > sharedproto.MaxStageTensorBytes ||
					(tensorComp != "" && uint64(buf.Len())+uint64(len(msg.Data)) > expectedBytes) {
					return stageInputFail(ctx, link, lease, "stage_input tensor too large")
				}
				_, _ = buf.Write(msg.Data)
				chunks++
				if chunks > sharedproto.MaxStageChunks {
					return stageInputFail(ctx, link, lease, "too many stage_input chunks")
				}
				if msg.Final {
					break
				}
				chunkIndex++
				msg, err = link.RecvMessage(ctx)
				if err != nil {
					return nil, fmt.Errorf("%w: receive stage_input chunk: %v", ErrProtocol, err)
				}
			}
			wireBytes = buf.Len()
			if tensorComp != "" {
				data, err = compression.Decompress(tensorComp, buf.Bytes(), expectedBytes)
				if err != nil {
					return stageInputFail(ctx, link, lease, "invalid compressed stage_input")
				}
			} else {
				data = buf.Bytes()
			}
		default:
			return stageInputFail(ctx, link, lease, "unexpected stage_input type")
		}
		if _, verr := sharedproto.ValidateTensorSpec(tensor); verr != nil ||
			sharedproto.ValidateStageTensorData(tensor, data) != nil {
			return stageInputFail(ctx, link, lease, "stage_input tensor mismatch")
		}
		if verifyFn := validateInput; verifyFn != nil && !verifyFn(tensor) {
			return stageInputFail(ctx, link, lease, "invalid stage_input tensor")
		}
		_ = expected
		if seenNames[tensor.Name] {
			return stageInputFail(ctx, link, lease, "duplicate stage_input tensor")
		}
		seenNames[tensor.Name] = true
		totalWireBytes += wireBytes
		totalRawBytes += len(data)
		if totalWireBytes > sharedproto.MaxStageTensorBytes || totalRawBytes > sharedproto.MaxStageTensorBytes {
			return stageInputFail(ctx, link, lease, "stage_input payload too large")
		}
		inputs = append(inputs, StageTensor{Tensor: tensor, Data: data})
		if idx+1 < count {
			msg, err = link.RecvMessage(ctx)
			if err != nil {
				return nil, fmt.Errorf("%w: receive stage_input tensor: %v", ErrProtocol, err)
			}
			nextMsg = msg
		}
	}
	if validateInputs != nil {
		if err := validateInputs(inputs); err != nil {
			return stageInputFail(ctx, link, lease, "stage_input set rejected")
		}
	}
	return inputs, nil
}

func buildStageOutputFrames(lease string, outputs []StageTensor) ([]*sharedproto.Message, error) {
	return buildStageOutputFramesResume(lease, outputs, 0, 0)
}

func buildStageOutputFramesResume(lease string, outputs []StageTensor, resumeTensor, resumeOffset uint64) ([]*sharedproto.Message, error) {
	return buildStageOutputFramesResumeCodec(lease, outputs, resumeTensor, resumeOffset, "")
}

func buildStageOutputFramesResumeCodec(lease string, outputs []StageTensor, resumeTensor, resumeOffset uint64, compressionName string) ([]*sharedproto.Message, error) {
	codec, ok := compression.Normalize(compressionName)
	if !ok {
		return nil, ErrInvalidConfig
	}
	if len(outputs) == 0 || len(outputs) > sharedproto.MaxStageTensors {
		return nil, ErrInvalidConfig
	}
	seen := map[string]bool{}
	total := 0
	for _, st := range outputs {
		if _, err := sharedproto.ValidateTensorSpec(st.Tensor); err != nil ||
			sharedproto.ValidateStageTensorData(st.Tensor, st.Data) != nil ||
			seen[st.Tensor.Name] {
			return nil, ErrInvalidConfig
		}
		seen[st.Tensor.Name] = true
		total += len(st.Data)
		if total > sharedproto.MaxStageTensorBytes {
			return nil, ErrInvalidConfig
		}
	}
	if resumeTensor >= uint64(len(outputs)) {
		return nil, ErrInvalidConfig
	}
	startIdx := int(resumeTensor)
	var out []*sharedproto.Message
	for idx := startIdx; idx < len(outputs); idx++ {
		st := outputs[idx]
		done := idx == len(outputs)-1
		wireData := st.Data
		usedCodec := ""
		if codec != "" {
			var err error
			wireData, usedCodec, err = compression.Compress(codec, st.Data)
			if err != nil {
				return nil, ErrInvalidConfig
			}
		}
		if idx == startIdx && resumeOffset > 0 {
			if len(wireData) <= sharedproto.MaxStageChunkBytes || resumeOffset >= uint64(len(wireData)) ||
				resumeOffset%sharedproto.MaxStageChunkBytes != 0 {
				return nil, ErrInvalidConfig
			}
			chunks := (len(wireData) + sharedproto.MaxStageChunkBytes - 1) / sharedproto.MaxStageChunkBytes
			if chunks <= 0 || chunks > sharedproto.MaxStageChunks {
				return nil, ErrInvalidConfig
			}
			firstChunk := int(resumeOffset / sharedproto.MaxStageChunkBytes)
			if firstChunk <= 0 || firstChunk >= chunks {
				return nil, ErrInvalidConfig
			}
			for ci := firstChunk; ci < chunks; ci++ {
				start := ci * sharedproto.MaxStageChunkBytes
				end := start + sharedproto.MaxStageChunkBytes
				if end > len(wireData) {
					end = len(wireData)
				}
				chunk := wireData[start:end]
				final := ci == chunks-1
				msg := &sharedproto.Message{
					Type: sharedproto.TypeStageOutputChunk, Lease: lease, Step: 0, Tensor: st.Tensor,
					Data: append([]byte(nil), chunk...), SHA256: sharedproto.HashBytes(chunk),
					ChunkIndex: uint64(ci - firstChunk), Final: final, Done: final && done,
					Compression: usedCodec,
				}
				setStageTensorPos(msg, uint64(idx), uint64(len(outputs)))
				out = append(out, msg)
			}
			continue
		}
		if len(wireData) <= sharedproto.MaxStageChunkBytes {
			msg := &sharedproto.Message{
				Type: sharedproto.TypeStageOutput, Lease: lease, Step: 0, Tensor: st.Tensor,
				Data: append([]byte(nil), wireData...), SHA256: sharedproto.HashBytes(wireData), Done: done,
				Compression: usedCodec,
			}
			setStageTensorPos(msg, uint64(idx), uint64(len(outputs)))
			out = append(out, msg)
			continue
		}
		chunks := (len(wireData) + sharedproto.MaxStageChunkBytes - 1) / sharedproto.MaxStageChunkBytes
		if chunks <= 0 || chunks > sharedproto.MaxStageChunks {
			return nil, ErrInvalidConfig
		}
		for ci := 0; ci < chunks; ci++ {
			start := ci * sharedproto.MaxStageChunkBytes
			end := start + sharedproto.MaxStageChunkBytes
			if end > len(wireData) {
				end = len(wireData)
			}
			chunk := wireData[start:end]
			final := ci == chunks-1
			msg := &sharedproto.Message{
				Type: sharedproto.TypeStageOutputChunk, Lease: lease, Step: 0, Tensor: st.Tensor,
				Data: append([]byte(nil), chunk...), SHA256: sharedproto.HashBytes(chunk),
				ChunkIndex: uint64(ci), Final: final, Done: final && done,
				Compression: usedCodec,
			}
			setStageTensorPos(msg, uint64(idx), uint64(len(outputs)))
			out = append(out, msg)
		}
	}
	if len(out) == 0 {
		return nil, ErrInvalidConfig
	}
	return out, nil
}

func sendStageOutputs(ctx context.Context, link Link, lease string, outputs []StageTensor) error {
	return sendStageOutputsResumeCodec(ctx, link, lease, outputs, 0, 0, "")
}

func sendStageOutputsResume(ctx context.Context, link Link, lease string, outputs []StageTensor, resumeTensor, resumeOffset uint64) error {
	return sendStageOutputsResumeCodec(ctx, link, lease, outputs, resumeTensor, resumeOffset, "")
}

func sendStageOutputsResumeCodec(ctx context.Context, link Link, lease string, outputs []StageTensor, resumeTensor, resumeOffset uint64, codec string) error {
	frames, err := buildStageOutputFramesResumeCodec(lease, outputs, resumeTensor, resumeOffset, codec)
	if err != nil {
		return err
	}
	for _, msg := range frames {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := link.SendMessage(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}

func stageTensorsDigest(tensors []StageTensor) string {
	if len(tensors) == 1 {
		return sharedproto.HashBytes(tensors[0].Data)
	}
	h := sha256.New()
	var buf [8]byte
	putU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	putString := func(s string) {
		putU64(uint64(len(s)))
		_, _ = h.Write([]byte(s))
	}
	for _, t := range tensors {
		putString(t.Tensor.Name)
		putString(t.Tensor.DType)
		putU64(uint64(len(t.Tensor.Shape)))
		for _, d := range t.Tensor.Shape {
			putU64(d)
		}
		putU64(uint64(len(t.Data)))
		_, _ = h.Write(t.Data)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
