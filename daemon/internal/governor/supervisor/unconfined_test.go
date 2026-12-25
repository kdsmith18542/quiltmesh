package supervisor

import "testing"

func TestUnconfined(t *testing.T) {
	report := func(landlock, seccomp LayerStatus) Report {
		return Report{Platform: "linux", Layers: []Layer{
			{Name: "cgroup", Status: StatusUnavailable}, {Name: "landlock", Status: landlock}, {Name: "seccomp", Status: seccomp},
		}}
	}
	for _, c := range []struct {
		r    Report
		want string
	}{
		{report(StatusEnforced, StatusEnforced), ""},
		{report(StatusDegraded, StatusEnforced), ""}, // files are limited, ports are not
		{report(StatusUnavailable, StatusEnforced), "landlock"},
		{report(StatusEnforced, StatusUnavailable), "seccomp"},
		{Report{Platform: "linux"}, "landlock"},
		{Report{Platform: "windows"}, ""},
	} {
		if got := c.r.Unconfined(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.r.Layers, got, c.want)
		}
	}
}
