package skippy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice/slicetest"
)

// planned is what the planner writes: one config for every stage.
func planned() [][]byte {
	return [][]byte{
		[]byte(`{"topology_id":"c","model_id":"m","stage_id":"stage-0","stage_index":0,"layer_start":0,"layer_end":4,
"load_mode":"runtime-slice","bind_addr":"127.0.0.1:9700","upstream":null,"downstream":{"stage_index":1,"endpoint":"127.0.0.1:9701"}}`),
		[]byte(`{"topology_id":"c","model_id":"m","stage_id":"stage-1","stage_index":1,"layer_start":4,"layer_end":12,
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
		Bind       string `json:"bind_addr"`
		Bytes      json.Number
		Upstream   struct{ Endpoint string }
		Downstream struct{ Endpoint string }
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
// must not need a bigger one than a single token does.
func TestPassShapeKeepsEveryPassInOneBucket(t *testing.T) {
	for _, c := range []struct {
		width  uint64
		window int
	}{{1024, 3}, {1536, 2}, {2560, 1}, {4096, 3}, {5120, 3}, {0, 1}, {1 << 40, 1}} {
		window, floor := passShape(c.width)
		if window != c.window {
			t.Errorf("width %d checks %d tokens a pass, want %d", c.width, window, c.window)
		}
		if c.width == 0 || c.width > 1<<16 {
			continue
		}
		one, err := sharedflow.PadWireBytes(4*c.width + frameOverhead)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := sharedflow.PadWireBytes(uint64(floor)); err != nil || got != one {
			t.Errorf("width %d: messages are padded to %d bytes, one token needs %d (%v)", c.width, got, one, err)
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
