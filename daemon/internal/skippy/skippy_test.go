package skippy

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice/slicetest"
)

// planned is what the planner writes: one config for every stage.
func planned() [][]byte {
	return [][]byte{
		[]byte(`{"topology_id":"c","model_id":"m","stage_id":"stage-0","stage_index":0,"layer_start":0,"layer_end":4,
"load_mode":"runtime-slice","bind_addr":"127.0.0.1:9700","upstream":null,"downstream":{"stage_index":1,"endpoint":"127.0.0.1:9701"}}`),
		[]byte(`{"topology_id":"c","model_id":"m","stage_id":"stage-1","stage_index":1,"layer_start":4,"layer_end":12,"native_mtp_enabled":true,
"load_mode":"runtime-slice","source_model_bytes":1783017344,"bind_addr":"127.0.0.1:9701",
"upstream":{"stage_index":0,"endpoint":"127.0.0.1:9700"},"downstream":{"stage_index":2,"endpoint":"127.0.0.1:9702"}}`),
		[]byte(`{"topology_id":"c","model_id":"m","stage_id":"stage-2","stage_index":2,"layer_start":12,"layer_end":16,
"load_mode":"runtime-slice","bind_addr":"127.0.0.1:9702","upstream":{"stage_index":1,"endpoint":"127.0.0.1:9701"},"downstream":null}`),
	}
}

func testJob(stage int) Job {
	starts, ends := []uint64{0, 4, 12}, []uint64{4, 12, 16}
	return Job{Chain: "chain-1", Stage: stage, Count: 3, Splits: []uint64{4, 12},
		LayerStart: starts[stage], LayerEnd: ends[stage], Context: 512, MaxTokens: 16}
}

// A stage listens on its own port; every neighbour is the daemon's bridge.
func TestLocalizePointsNeighboursAtTheBridge(t *testing.T) {
	cfg, top, err := localize(planned(), testJob(1), 7000)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		NextToken  *bool  `json:"native_mtp_enabled"`
		Bind       string `json:"bind_addr"`
		Bytes      json.Number
		Upstream   struct{ Endpoint string }
		Downstream struct {
			Endpoint string
			Patient  bool `json:"persistent_lane_marker"`
		}
	}
	var tp struct {
		ID     string `json:"topology_id"`
		Model  string `json:"model_id"`
		Stages []struct {
			Endpoint string
			LoadMode string `json:"load_mode"`
			LayerEnd uint64 `json:"layer_end"`
		}
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(top, &tp); err != nil {
		t.Fatal(err)
	}
	if c.NextToken == nil || *c.NextToken {
		t.Fatal("the model's own next-token blocks are on")
	}
	if !c.Downstream.Patient {
		t.Fatal("the next stage hangs up while this one computes a long prompt")
	}
	if c.Bind != "127.0.0.1:7000" || c.Upstream.Endpoint != "127.0.0.1:7001" || c.Downstream.Endpoint != "127.0.0.1:7001" {
		t.Fatalf("stage endpoints: %+v", c)
	}
	got := []string{tp.Stages[0].Endpoint, tp.Stages[1].Endpoint, tp.Stages[2].Endpoint}
	if got[0] != "127.0.0.1:7001" || got[1] != "127.0.0.1:7000" || got[2] != "127.0.0.1:7001" {
		t.Fatalf("topology endpoints: %v", got)
	}
	if tp.ID != "c" || tp.Model != "m" || tp.Stages[2].LoadMode != "runtime-slice" || tp.Stages[2].LayerEnd != 16 {
		t.Fatalf("topology: %+v", tp)
	}
}

func TestLocalizeRefusesADifferentPlan(t *testing.T) {
	for name, job := range map[string]func(*Job){
		"other layers": func(j *Job) { j.LayerEnd = 13 },
		"other stage":  func(j *Job) { j.Stage = 2 },
		"other count":  func(j *Job) { j.Count = 2 },
	} {
		j := testJob(1)
		job(&j)
		if _, _, err := localize(planned(), j, 7000); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every pass, guessed or not, must reach the relay as one size, and guessing
// must not cost more than twice what a single token does.
func TestPassShapeKeepsEveryPassInOneBucket(t *testing.T) {
	for _, c := range []struct {
		width, bucket uint64
		window        int
		off           bool
	}{{1024, 4096, 1, false}, {1536, 16384, 3, false}, {2560, 32768, 3, false}, {4096, 32768, 3, false},
		{5120, 32768, 3, false}, {8192, 65536, 3, false}, {16384, 65536, 1, false}, {0, 0, 1, false}, {1 << 40, 0, 1, false},
		{4096, 16384, 1, true}, {8192, 32768, 1, true}, {0, 0, 1, true}} {
		window, floor := passShape(c.width, !c.off)
		if window != c.window {
			t.Errorf("width %d checks %d tokens a pass, want %d", c.width, window, c.window)
		}
		if c.bucket == 0 {
			if floor != 0 {
				t.Errorf("width %d has floor %d", c.width, floor)
			}
			continue
		}
		for tokens := 1; tokens <= window; tokens++ {
			size := max(floor, tokens*int(c.width)*activationBytes+frameOverhead)
			if got, err := sharedflow.PadWireBytes(uint64(size)); err != nil || got != c.bucket {
				t.Errorf("width %d: %d tokens are padded to %d bytes, want %d (%v)", c.width, tokens, got, c.bucket, err)
			}
		}
	}
}

func TestModelWidthComesFromTheEmbedding(t *testing.T) {
	data, _ := slicetest.Model(4)
	path := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if width, err := modelWidth(path); err != nil || width == 0 {
		t.Fatalf("width %d, %v", width, err)
	}
	if _, err := modelWidth(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("a missing model has a width")
	}
}

// A model with parallel residual streams passes all of them on, so messages
// sized for one would tell the relay which passes hold guesses.
func TestHeaderWidthCountsEveryResidualStream(t *testing.T) {
	embd := func(width uint64) []gguf.Tensor {
		return []gguf.Tensor{{Name: "token_embd.weight", Dims: []uint64{width, 10}}}
	}
	for _, c := range []struct{ width, streams, want uint64 }{{2048, 0, 2048}, {2048, 1, 2048}, {2048, 4, 8192}} {
		got, err := headerWidth(&gguf.File{Tensors: embd(c.width), ResidualStreams: c.streams})
		if err != nil || got != c.want {
			t.Errorf("width %d with %d streams is %d, %v; want %d", c.width, c.streams, got, err, c.want)
		}
	}
	for _, f := range []*gguf.File{{Tensors: embd(2048), ResidualStreams: 1 << 60}, {Tensors: embd(1 << 60), ResidualStreams: 4}, {}} {
		if got, err := headerWidth(f); err == nil {
			t.Errorf("accepted width %d", got)
		}
	}
}

// The relay must not be able to count the tokens of a pass, so they leave
// together however many there are.
func TestGatherPassesSendsOneBatchPerPass(t *testing.T) {
	passes := [][]uint64{{1}, {2, 3, 4}, {5, 6}, {7}, {8, 9, 10}}
	var got [][]uint64
	err := gatherPasses(context.Background(), 30*time.Millisecond,
		func(b []uint64) error { got = append(got, b); return nil },
		func(send func([]uint64) error) error {
			for i, pass := range passes {
				if i > 0 {
					time.Sleep(150 * time.Millisecond)
				}
				for _, tok := range pass {
					if err := send([]uint64{tok}); err != nil {
						return err
					}
				}
			}
			return nil
		})
	if err != nil || !reflect.DeepEqual(got, passes) {
		t.Errorf("got %v, err %v", got, err)
	}
}

func TestGatherPassesStops(t *testing.T) {
	failed := errors.New("failed")
	one := func(send func([]uint64) error) error {
		if err := send([]uint64{1}); err != nil {
			return err
		}
		return failed
	}
	var got []uint64
	keep := func(b []uint64) error { got = append(got, b...); return nil }
	if err := gatherPasses(context.Background(), time.Millisecond, keep, one); !errors.Is(err, failed) || len(got) != 1 {
		t.Errorf("read error: got %v, err %v", got, err)
	}
	refuse := func([]uint64) error { return failed }
	forever := func(send func([]uint64) error) error {
		for {
			if err := send([]uint64{1}); err != nil {
				return err
			}
		}
	}
	if err := gatherPasses(context.Background(), time.Millisecond, refuse, forever); !errors.Is(err, failed) {
		t.Errorf("emit error: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := gatherPasses(ctx, time.Hour, keep, forever); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestCompletionRequestNamesEveryFilter(t *testing.T) {
	for _, c := range []struct {
		job  Job
		topP float64
	}{
		{Job{TemperatureMilli: 600, TopPMilli: 950, TopK: 20, Seed: 7}, 0.95},
		{Job{TemperatureMilli: 1000}, 1},
		{Job{}, 1},
	} {
		got := completionRequest("m", c.job, []uint64{1})
		want := map[string]any{"temperature": float64(c.job.TemperatureMilli) / 1000,
			"top_p": c.topP, "top_k": c.job.TopK, "min_p": 0, "seed": c.job.Seed}
		for field, v := range want {
			if got[field] != v {
				t.Errorf("%+v: %s = %v, want %v", c.job, field, got[field], v)
			}
		}
	}
}

func TestWholeDecode(t *testing.T) {
	// message builds one as Skippy writes it: header, sampling, tokens, activation.
	message := func(kind, flags uint32, tokens, activation int) []byte {
		b := make([]byte, stageHeader)
		put := func(i int, v uint32) { binary.LittleEndian.PutUint32(b[4*i:], v) }
		put(0, kind)
		put(3, uint32(tokens))
		put(5, stageVersion)
		put(8, flags)
		put(15, uint32(activation))
		count := func(n int) { b = binary.LittleEndian.AppendUint32(b, uint32(n)) }
		list := func(items ...string) {
			count(len(items))
			for _, item := range items {
				count(len(item))
				b = append(b, item...)
			}
		}
		if flags&flagSampling != 0 {
			b = append(b, make([]byte, 10*4)...)
			count(2)
			b = append(b, make([]byte, 2*8+8*4)...)
			list("\n", ":", "\"", "*")
			b = append(b, make([]byte, 5*4)...)
			list("penalties", "dry", "top_k", "temperature")
			b = append(b, make([]byte, 2*4)...)
		}
		if flags&flagChatMetadata != 0 {
			list("{}")
			b = append(b[:len(b)-10], b[len(b)-6:]...) // one string, without a count of strings
		}
		if flags&flagTrace != 0 {
			b = append(b, make([]byte, traceContext)...)
		}
		return append(b, make([]byte, 4*tokens+activation)...)
	}
	for _, m := range [][]byte{
		message(kindDecode, 0, 0, 2048), message(kindDecode, flagSampling, 1, 16<<10), message(kindVerify, flagSampling, 0, 48<<10),
		message(kindVerify, flagSampling|flagChatMetadata|flagTrace, 4, 64),
	} {
		if !wholeDecode(m) {
			t.Errorf("a message of %d bytes is not recognised", len(m))
		}
		for n := range m {
			if n > 1024 && n < len(m)-1024 {
				continue
			}
			if wholeDecode(m[:n]) {
				t.Errorf("%d of %d bytes count as complete", n, len(m))
			}
		}
	}
	other := message(kindDecode, 0, 0, 2048)
	binary.LittleEndian.PutUint32(other[20:], stageVersion+1)
	for name, m := range map[string][]byte{"prompt": message(1, 0, 0, 2048), "stop": message(3, 0, 0, 0), "other version": other} {
		if wholeDecode(m) {
			t.Errorf("%s: recognised", name)
		}
	}
}

func TestWholeReply(t *testing.T) {
	reply := func(kind uint32, tokens int) []byte {
		b := make([]byte, replyFixed+4*tokens)
		binary.LittleEndian.PutUint32(b, kind)
		binary.LittleEndian.PutUint32(b[8:], uint32(tokens))
		return b
	}
	for _, m := range [][]byte{reply(replyToken, 1), reply(replyTokens, 3)} {
		if !wholeReply(m) || wholeReply(m[:len(m)-1]) || wholeReply(m[:12]) || wholeReply(nil) {
			t.Errorf("reply of %d bytes", len(m))
		}
	}
	drafted := reply(replyTokens, 3)
	drafted[4*(4+3)] = 1
	if wholeReply(drafted) {
		t.Error("a reply with a draft counts as complete before the draft")
	}
	if wholeReply(reply(1, 0)) || wholeReply(append(reply(20, 0), 1)) {
		t.Error("another kind is recognised")
	}
}

func TestKeptPromptsAlwaysHaveAKey(t *testing.T) {
	key := func(j Job) string {
		k, _ := completionRequest("m", j, []uint64{1})["prompt_cache_key"].(string)
		return k
	}
	if k := key(Job{}); k != "" {
		t.Errorf("a prompt that is not kept has the key %q", k)
	}
	chat := Job{Keep: true, ChatKey: []byte{1, 2}}
	if k := key(chat); k != "0102" || key(chat) != k {
		t.Errorf("key %q", k)
	}
	if a, b := key(Job{Keep: true}), key(Job{Keep: true}); len(a) != 64 || a == b {
		t.Errorf("requests without a chat have the keys %q and %q", a, b)
	}
}
