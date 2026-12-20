package sharednode

import (
	"bytes"
	"context"
	"fmt"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func stageInputFail(ctx context.Context, link Link, lease, reason string) (sharedproto.TensorSpec, []byte, error) {
	_ = link.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeStageError, Lease: lease, Code: sharedproto.ErrCodeBadTensor,
	})
	return sharedproto.TensorSpec{}, nil, fmt.Errorf("%w: %s", ErrProtocol, reason)
}

func sendStageInput(ctx context.Context, link Link, lease string, tensor sharedproto.TensorSpec, data []byte) error {
	if len(data) <= sharedproto.MaxStageChunkBytes {
		return link.SendMessage(ctx, &sharedproto.Message{
			Type: sharedproto.TypeStageInput, Lease: lease, Step: 0, Tensor: tensor,
			Data: append([]byte(nil), data...), SHA256: sharedproto.HashBytes(data),
		})
	}
	chunks := (len(data) + sharedproto.MaxStageChunkBytes - 1) / sharedproto.MaxStageChunkBytes
	if chunks <= 0 || chunks > sharedproto.MaxStageChunks {
		return ErrInvalidConfig
	}
	for i := 0; i < chunks; i++ {
		start := i * sharedproto.MaxStageChunkBytes
		end := start + sharedproto.MaxStageChunkBytes
		if end > len(data) {
			end = len(data)
		}
		chunk := data[start:end]
		msg := &sharedproto.Message{
			Type: sharedproto.TypeStageInputChunk, Lease: lease, Step: 0, Tensor: tensor,
			Data: append([]byte(nil), chunk...), SHA256: sharedproto.HashBytes(chunk),
			ChunkIndex: uint64(i), Final: i == chunks-1,
		}
		if err := link.SendMessage(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}

// receiveStageInput accepts either one complete stage_input frame or a bounded
// stage_input_chunk stream and returns the reassembled tensor bytes.
func receiveStageInput(ctx context.Context, link Link, lease string, expected sharedproto.TensorSpec,
	validateInput func(sharedproto.TensorSpec) bool) (sharedproto.TensorSpec, []byte, error) {
	msg, err := link.RecvMessage(ctx)
	if err != nil {
		return sharedproto.TensorSpec{}, nil, fmt.Errorf("%w: receive stage_input: %v", ErrProtocol, err)
	}
	if msg.Lease != lease {
		return stageInputFail(ctx, link, lease, "invalid stage_input lease")
	}
	if msg.Compression != "" && msg.Compression != "none" {
		return stageInputFail(ctx, link, lease, "compressed stage_input unsupported")
	}
	if msg.SHA256 != sharedproto.HashBytes(msg.Data) {
		return stageInputFail(ctx, link, lease, "invalid stage_input hash")
	}
	validInput := func(t sharedproto.TensorSpec) bool {
		if validateInput != nil {
			return validateInput(t)
		}
		return sameTensor(t, expected)
	}
	switch msg.Type {
	case sharedproto.TypeStageInput:
		if msg.Step != 0 || !validInput(msg.Tensor) ||
			sharedproto.ValidateStageTensorData(msg.Tensor, msg.Data) != nil {
			return stageInputFail(ctx, link, lease, "invalid stage_input")
		}
		return msg.Tensor, append([]byte(nil), msg.Data...), nil
	case sharedproto.TypeStageInputChunk:
		tensor := msg.Tensor
		expectedBytes, verr := sharedproto.ValidateTensorSpec(tensor)
		if verr != nil || expectedBytes == 0 || expectedBytes > sharedproto.MaxStageTensorBytes || !validInput(tensor) {
			return stageInputFail(ctx, link, lease, "invalid stage_input tensor")
		}
		var buf bytes.Buffer
		if expectedBytes <= 1<<20 {
			buf.Grow(int(expectedBytes))
		}
		chunkIndex := uint64(0)
		chunks := 0
		for {
			if msg.Type != sharedproto.TypeStageInputChunk || msg.Lease != lease || msg.Step != 0 ||
				!sameTensor(msg.Tensor, tensor) || msg.ChunkIndex != chunkIndex ||
				msg.SHA256 != sharedproto.HashBytes(msg.Data) ||
				(msg.Compression != "" && msg.Compression != "none") ||
				len(msg.Data) == 0 || len(msg.Data) > sharedproto.MaxStageChunkBytes {
				return stageInputFail(ctx, link, lease, "invalid stage_input chunk")
			}
			if uint64(buf.Len())+uint64(len(msg.Data)) > sharedproto.MaxStageTensorBytes {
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
				return sharedproto.TensorSpec{}, nil, fmt.Errorf("%w: receive stage_input chunk: %v", ErrProtocol, err)
			}
		}
		data := buf.Bytes()
		if sharedproto.ValidateStageTensorData(tensor, data) != nil {
			return stageInputFail(ctx, link, lease, "stage_input length mismatch")
		}
		if !validInput(tensor) {
			return stageInputFail(ctx, link, lease, "invalid stage_input tensor")
		}
		return tensor, append([]byte(nil), data...), nil
	default:
		return stageInputFail(ctx, link, lease, "unexpected stage_input type")
	}
}

func sendStageOutput(ctx context.Context, link Link, lease string, tensor sharedproto.TensorSpec, data []byte) error {
	if len(data) <= sharedproto.MaxStageChunkBytes {
		return link.SendMessage(ctx, &sharedproto.Message{
			Type: sharedproto.TypeStageOutput, Lease: lease, Step: 0, Tensor: tensor,
			Data: append([]byte(nil), data...), SHA256: sharedproto.HashBytes(data), Done: true,
		})
	}
	chunks := (len(data) + sharedproto.MaxStageChunkBytes - 1) / sharedproto.MaxStageChunkBytes
	if chunks <= 0 || chunks > sharedproto.MaxStageChunks {
		return ErrInvalidConfig
	}
	for i := 0; i < chunks; i++ {
		start := i * sharedproto.MaxStageChunkBytes
		end := start + sharedproto.MaxStageChunkBytes
		if end > len(data) {
			end = len(data)
		}
		chunk := data[start:end]
		final := i == chunks-1
		msg := &sharedproto.Message{
			Type: sharedproto.TypeStageOutputChunk, Lease: lease, Step: 0, Tensor: tensor,
			Data: append([]byte(nil), chunk...), SHA256: sharedproto.HashBytes(chunk),
			ChunkIndex: uint64(i), Final: final, Done: final,
		}
		if err := link.SendMessage(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}
