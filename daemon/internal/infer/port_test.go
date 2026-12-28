package infer

import "testing"

func TestIsPortBindFailure(t *testing.T) {
	for _, s := range []string{
		"couldn't bind HTTP server socket, port=1234",
		"listen tcp 127.0.0.1:1234: bind: Only one usage of each socket address is normally permitted.",
		"Address already in use",
	} {
		if !isPortBindFailure(s) {
			t.Errorf("not recognized as a port bind failure: %q", s)
		}
	}
	if isPortBindFailure("model file is corrupt") {
		t.Fatal("unrelated error treated as port race")
	}
}
