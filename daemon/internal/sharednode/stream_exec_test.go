package sharednode

import (
	"context"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func TestTokenStreamExecutorFuncCollects(t *testing.T) {
	f := TokenStreamExecutorFunc(func(ctx context.Context, lease string, in []uint64, max uint64, emit func(StreamedToken) error) error {
		for i, id := range []uint64{5, 6, 7} {
			tok := StreamedToken{ID: id}
			if i != 1 {
				tok.TopK = &sharedproto.TopKEntry{Tokens: []uint64{id, 9}, Logprobs: []int64{-1, -2}}
			}
			if err := emit(tok); err != nil {
				return err
			}
		}
		return nil
	})
	var _ TokenStreamExecutor = f
	var exec TokenExecutor = f
	ids, err := exec.ExecuteSharedTokens(context.Background(), "lease", []uint64{1}, 8)
	if err != nil || len(ids) != 3 || ids[0] != 5 || ids[2] != 7 {
		t.Fatalf("collected ids = %v, %v", ids, err)
	}
	out, err := f.ExecuteSharedTokensLogprobs(context.Background(), "lease", []uint64{1}, 8)
	if err != nil || len(out.Tokens) != 3 || len(out.TopK) != 2 || out.TopK[0].Step != 0 || out.TopK[1].Step != 2 {
		t.Fatalf("collected logprob output = %+v, %v", out, err)
	}
}
