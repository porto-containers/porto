package runconfig

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/app"
)

func pointer(value string) *string { return &value }

func TestApplyPresetBuildsLaunchCommandAndReadiness(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "demo model.gguf")
	if err := os.WriteFile(model, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := app.Project{Path: dir, Strategy: "make", Command: "make"}
	quoted, err := shellQuote(runtime.GOOS, model)
	if err != nil {
		t.Fatal(err)
	}
	port := portVariable(runtime.GOOS)
	tests := []struct {
		request Request
		command string
		ready   string
	}{
		{Request{Preset: "ds4", Model: "demo model.gguf", Arguments: "--ssd-streaming"}, "./ds4-server -m " + quoted + " --host 127.0.0.1 --port " + port + " --ssd-streaming", "/v1/models"},
		{Request{Preset: "llama.cpp", Model: model}, "llama-server -m " + quoted + " --host 127.0.0.1 --port " + port, "/health"},
		{Request{Preset: "vllm", Model: "example/demo", ReadinessPath: pointer("/v1/models")}, "", "/v1/models"},
	}
	for _, test := range tests {
		t.Run(test.request.Preset, func(t *testing.T) {
			got, err := Apply(project, test.request)
			if err != nil {
				t.Fatal(err)
			}
			if test.command != "" && got.RunCommand != test.command {
				t.Errorf("command = %q, want %q", got.RunCommand, test.command)
			}
			if got.ReadinessPath != test.ready {
				t.Errorf("readiness = %q, want %q", got.ReadinessPath, test.ready)
			}
			if got.Command != "make" {
				t.Errorf("detected command changed to %q", got.Command)
			}
		})
	}
}

func TestApplyKeepsOmittedFieldsAndResetsEmptyOnes(t *testing.T) {
	project := app.Project{Strategy: "make", RunCommand: "./server", ReadinessPath: "/health"}
	got, err := Apply(project, Request{ReadinessPath: pointer("/ready?full=1")})
	if err != nil || got.RunCommand != "./server" || got.ReadinessPath != "/ready?full=1" {
		t.Fatalf("partial update = %+v, %v", got, err)
	}
	got, err = Apply(project, Request{Command: pointer(""), ReadinessPath: pointer("/")})
	if err != nil || got.RunCommand != "" || got.ReadinessPath != "" {
		t.Fatalf("reset = %+v, %v", got, err)
	}
}

func TestApplyRejectsInvalidConfiguration(t *testing.T) {
	dir := t.TempDir()
	native := app.Project{Path: dir, Strategy: "make"}
	tests := []struct {
		name    string
		project app.Project
		request Request
		want    string
	}{
		{"compose command", app.Project{Strategy: "compose"}, Request{Command: pointer("./server")}, "Compose file"},
		{"multiline command", native, Request{Command: pointer("one\ntwo")}, "single line"},
		{"absolute readiness URL", native, Request{ReadinessPath: pointer("http://example.test/")}, "start with /"},
		{"readiness with space", native, Request{ReadinessPath: pointer("/a b")}, "no spaces"},
		{"readiness fragment", native, Request{ReadinessPath: pointer("/a#b")}, "fragment"},
		{"unknown preset", native, Request{Preset: "missing", Model: "demo"}, "unknown run preset"},
		{"preset and command", native, Request{Preset: "vllm", Model: "demo", Command: pointer("x")}, "either"},
		{"missing model", native, Request{Preset: "vllm"}, "requires a model"},
		{"option as model", native, Request{Preset: "vllm", Model: "--help"}, "dash"},
		{"absent model file", native, Request{Preset: "ds4", Model: "absent.gguf"}, "unavailable"},
		{"directory as model file", native, Request{Preset: "ds4", Model: dir}, "not a file"},
		{"model without preset", native, Request{Model: "demo"}, "require a preset"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := Apply(test.project, test.request); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestShellQuotePreventsExpansion(t *testing.T) {
	if got, err := shellQuote("linux", "a'b $(x)"); err != nil || got != `'a'\''b $(x)'` {
		t.Fatalf("POSIX quote = %q, %v", got, err)
	}
	if got, err := shellQuote("windows", `C:\My Models\demo.gguf`); err != nil || got != `"C:\My Models\demo.gguf"` {
		t.Fatalf("Windows quote = %q, %v", got, err)
	}
	if _, err := shellQuote("windows", "%PATH%"); err == nil {
		t.Fatal("Windows variable expansion was accepted")
	}
}
