package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseRunConfigArgs(t *testing.T) {
	model := filepath.Join(t.TempDir(), "demo.gguf")
	if err := os.WriteFile(model, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	project, request, _, err := parseRunConfigArgs([]string{"engine", "--preset", "ds4", "--model", model, "--args", "--ssd-streaming --ctx 32768"})
	if err != nil || project != "engine" || request.Preset != "ds4" || request.Model != model ||
		request.Arguments != "--ssd-streaming --ctx 32768" || request.Command != nil || request.ReadinessPath != nil {
		t.Fatalf("preset = %q %+v %v", project, request, err)
	}
	if _, request, _, err = parseRunConfigArgs([]string{"engine"}); err != nil || request != nil {
		t.Fatalf("show = %+v %v", request, err)
	}
	if _, request, _, err = parseRunConfigArgs([]string{"engine", "--ready-path", "/health"}); err != nil || request.Command != nil || *request.ReadinessPath != "/health" {
		t.Fatalf("readiness only = %+v %v", request, err)
	}
	if _, request, _, err = parseRunConfigArgs([]string{"engine", "--ready-body", `{"a":1}`, "--stop-command", "./stop -x"}); err != nil ||
		*request.ReadinessBody != `{"a":1}` || *request.StopCommand != "./stop -x" || request.Command != nil || request.ReadinessPath != nil {
		t.Fatalf("readiness body and stop command = %+v %v", request, err)
	}
	if _, request, _, err = parseRunConfigArgs([]string{"--reset", "engine"}); err != nil || *request.Command != "" || *request.ReadinessPath != "" || *request.ReadinessBody != "" || *request.StopCommand != "" {
		t.Fatalf("reset = %+v %v", request, err)
	}
	if _, _, list, err := parseRunConfigArgs([]string{"--list-presets"}); err != nil || !list {
		t.Fatalf("list = %v %v", list, err)
	}
	for _, args := range [][]string{{}, {"a", "b"}, {"engine", "--model", "x"}, {"engine", "--reset", "--command", "x"}, {"engine", "--preset", ""},
		{"engine", "--preset", "missing", "--model", model}, {"engine", "--preset", "ds4", "--model", model + ".absent"}, {"engine", "--preset", "ds4", "--model", filepath.Dir(model)}} {
		if _, _, _, err := parseRunConfigArgs(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}
