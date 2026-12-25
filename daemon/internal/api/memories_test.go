package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/memory"
)

func TestMemories(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	if w := request(h, "GET", "/api/memories", ""); w.Code != http.StatusNotFound {
		t.Fatalf("without a store: %d", w.Code)
	}
	env.srv.memory = memory.Open(filepath.Join(env.dir, "state"))
	want := func(method, path, body string, code int, text string) string {
		t.Helper()
		w := request(h, method, path, body)
		if w.Code != code || !strings.Contains(w.Body.String(), text) {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	want("GET", "/api/memories", "", 200, `"enabled":false`)
	want("GET", "/api/memories", "", 200, `"memories":[]`)
	want("POST", "/api/memories/pick", `{"message":"hi"}`, 409, "turned off")
	want("PUT", "/api/memories", `{}`, 400, "bad memory JSON")
	want("PUT", "/api/memories", `{"enabled":true}`, 200, "true")
	var m memory.Memory
	if err := json.Unmarshal([]byte(want("POST", "/api/memories", `{"text":"Is learning Japanese."}`, 200, "Japanese")), &m); err != nil {
		t.Fatal(err)
	}
	want("POST", "/api/memories", `{"text":" "}`, 400, "1 to 500")
	want("POST", "/api/memories/pick", `{"message":"hi"}`, 200, "Japanese")
	want("POST", "/api/memories/pick", `{"message":"hi","skip":["Is learning Japanese."]}`, 200, `"memories":[]`)
	want("PUT", "/api/memories/"+m.ID, `{"text":"Is learning Korean."}`, 200, "Korean")
	want("DELETE", "/api/memories/..%2Fstate.json", "", 404, "not found")
	want("DELETE", "/api/memories/"+m.ID, "", 204, "")
	want("DELETE", "/api/memories/"+m.ID, "", 404, "not found")
	if env.ex.calls != 0 {
		t.Errorf("%d model calls for a short list", env.ex.calls)
	}
}
