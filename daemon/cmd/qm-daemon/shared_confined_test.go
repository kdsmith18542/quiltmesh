package main

import "testing"

func TestHostingNeedsConfinement(t *testing.T) {
	layers := func(landlock string) string {
		return `{"platform":"linux","layers":[{"name":"landlock","status":"` + landlock + `"},{"name":"seccomp","status":"enforced"}]}`
	}
	for report, ok := range map[string]bool{
		"": true, layers("enforced"): true, layers("degraded"): true, layers("unavailable"): false, "{": false,
	} {
		if err := hostingConfined(report); (err == nil) != ok {
			t.Errorf("%q: %v", report, err)
		}
	}
}
