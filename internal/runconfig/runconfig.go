// Package runconfig resolves per-project launch and stop commands, readiness checks and inference engine presets.
package runconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/porto-containers/porto/internal/app"
)

const (
	DefaultReadinessPath = "/"
	maxCommandLength     = 8192
	maxPathLength        = 2048
	maxBodyLength        = 32 * 1024

	ModelFile      = "file"
	ModelReference = "reference"
)

// Preset describes an inference server that takes its model and port on the command line.
type Preset struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	ModelKind     string `json:"modelKind"`
	ModelHint     string `json:"modelHint"`
	ArgumentsHint string `json:"argumentsHint"`
	ReadinessPath string `json:"readinessPath"`
	executable    string
	modelFlag     string
}

var presets = []Preset{
	{
		ID: "ds4", Name: "DwarfStar (ds4)", Description: "Runs ./ds4-server from a built ds4 checkout.",
		ModelKind: ModelFile, ModelHint: "/path/to/model.gguf", ArgumentsHint: "--ssd-streaming --ctx 32768",
		ReadinessPath: "/v1/models", executable: "./ds4-server", modelFlag: "-m",
	},
	{
		ID: "llama.cpp", Name: "llama.cpp", Description: "Runs llama-server from PATH with a GGUF model.",
		ModelKind: ModelFile, ModelHint: "/path/to/model.gguf", ArgumentsHint: "--ctx-size 32768",
		ReadinessPath: "/health", executable: "llama-server", modelFlag: "-m",
	},
	{
		ID: "mlx-lm", Name: "MLX LM", Description: "Runs mlx_lm.server from PATH on Apple silicon.",
		ModelKind: ModelReference, ModelHint: "Hugging Face ID or local directory", ArgumentsHint: "--max-tokens 4096",
		ReadinessPath: "/health", executable: "mlx_lm.server", modelFlag: "--model",
	},
	{
		ID: "vllm", Name: "vLLM", Description: "Runs vllm serve from PATH.",
		ModelKind: ModelReference, ModelHint: "Hugging Face ID or local directory", ArgumentsHint: "--max-model-len 32768",
		ReadinessPath: "/health", executable: "vllm serve",
	},
}

// Request leaves omitted fields unchanged; empty strings restore the detected defaults.
type Request struct {
	Command       *string `json:"command,omitempty"`
	ReadinessPath *string `json:"readinessPath,omitempty"`
	ReadinessBody *string `json:"readinessBody,omitempty"`
	StopCommand   *string `json:"stopCommand,omitempty"`
	Preset        string  `json:"preset,omitempty"`
	Model         string  `json:"model,omitempty"`
	Arguments     string  `json:"arguments,omitempty"`
}

func Presets() []Preset { return slices.Clone(presets) }

func FindPreset(id string) (Preset, error) {
	index := slices.IndexFunc(presets, func(preset Preset) bool { return preset.ID == id })
	if index < 0 {
		return Preset{}, fmt.Errorf("unknown run preset %q", id)
	}
	return presets[index], nil
}

func ReadinessPath(project app.Project) string {
	if project.ReadinessPath == "" {
		return DefaultReadinessPath
	}
	return project.ReadinessPath
}

// Apply returns the project with validated launch overrides.
func Apply(project app.Project, request Request) (app.Project, error) {
	if request.Preset != "" {
		if request.Command != nil {
			return project, errors.New("choose either a preset or a custom command")
		}
		command, readinessPath, err := resolvePreset(project, request)
		if err != nil {
			return project, err
		}
		project.RunCommand, project.ReadinessPath = command, readinessPath
		// These belong to the engine the preset replaces.
		project.ReadinessBody, project.StopCommand = "", ""
	} else if request.Model != "" || request.Arguments != "" {
		return project, errors.New("model and arguments require a preset")
	}
	if request.Command != nil {
		project.RunCommand = strings.TrimSpace(*request.Command)
	}
	if request.ReadinessPath != nil {
		project.ReadinessPath = strings.TrimSpace(*request.ReadinessPath)
	}
	if request.ReadinessBody != nil {
		project.ReadinessBody = strings.TrimSpace(*request.ReadinessBody)
	}
	if request.StopCommand != nil {
		project.StopCommand = strings.TrimSpace(*request.StopCommand)
	}
	if project.ReadinessPath == DefaultReadinessPath {
		project.ReadinessPath = ""
	}
	if project.Strategy == "compose" && (project.RunCommand != "" || project.StopCommand != "") {
		return project, errors.New("Compose projects launch and stop from their Compose file; only the readiness check can be changed")
	}
	if err := ValidateCommand("run", project.RunCommand); err != nil {
		return project, err
	}
	if err := ValidateCommand("stop", project.StopCommand); err != nil {
		return project, err
	}
	if err := validateReadinessPath(project.ReadinessPath); err != nil {
		return project, err
	}
	return project, validateReadinessBody(project.ReadinessBody)
}

func resolvePreset(project app.Project, request Request) (string, string, error) {
	preset, err := FindPreset(request.Preset)
	if err != nil {
		return "", "", err
	}
	model, err := resolveModel(project.Path, preset, strings.TrimSpace(request.Model))
	if err != nil {
		return "", "", err
	}
	quoted, err := shellQuote(runtime.GOOS, model)
	if err != nil {
		return "", "", err
	}
	parts := []string{preset.executable}
	if runtime.GOOS != "windows" {
		// Some shells, such as Ubuntu's dash, otherwise stay as a wrapper that exits
		// on SIGTERM while the engine is still shutting down.
		parts = []string{"exec", preset.executable}
	}
	if preset.modelFlag != "" {
		parts = append(parts, preset.modelFlag)
	}
	parts = append(parts, quoted, "--host", "127.0.0.1", "--port", portVariable(runtime.GOOS))
	if arguments := strings.TrimSpace(request.Arguments); arguments != "" {
		parts = append(parts, arguments)
	}
	return strings.Join(parts, " "), preset.ReadinessPath, nil
}

func resolveModel(projectPath string, preset Preset, model string) (string, error) {
	if model == "" {
		return "", fmt.Errorf("the %s preset requires a model", preset.Name)
	}
	if strings.HasPrefix(model, "-") {
		return "", errors.New("model must not start with a dash")
	}
	if strings.HasPrefix(model, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve model home directory: %w", err)
		}
		model = filepath.Join(home, model[2:])
	}
	// The engine reports a missing file at launch; checking here would let API callers probe paths.
	if preset.ModelKind == ModelFile && !filepath.IsAbs(model) {
		model = filepath.Join(projectPath, model)
	}
	return model, nil
}

// ValidateCommand checks a shell command that Porto stores and runs.
func ValidateCommand(kind, command string) error {
	if len(command) > maxCommandLength {
		return fmt.Errorf("%s command must be at most %d bytes", kind, maxCommandLength)
	}
	if strings.ContainsFunc(command, unicode.IsControl) {
		return fmt.Errorf("%s command must be a single line without control characters", kind)
	}
	return nil
}

func validateReadinessPath(path string) error {
	if path == "" {
		return nil
	}
	if len(path) > maxPathLength {
		return fmt.Errorf("readiness path must be at most %d bytes", maxPathLength)
	}
	if !strings.HasPrefix(path, "/") || strings.ContainsFunc(path, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("readiness path must start with / and contain no spaces")
	}
	parsed, err := url.ParseRequestURI(path)
	if err != nil {
		return fmt.Errorf("invalid readiness path: %w", err)
	}
	if parsed.Host != "" || strings.Contains(path, "#") {
		return errors.New("readiness path must not contain a host or fragment")
	}
	return nil
}

func validateReadinessBody(body string) error {
	if body == "" {
		return nil
	}
	if len(body) > maxBodyLength {
		return fmt.Errorf("readiness body must be at most %d bytes", maxBodyLength)
	}
	if !json.Valid([]byte(body)) {
		return errors.New("readiness body must be valid JSON")
	}
	return nil
}

// ShellQuote quotes a path for the shell that runs project commands on this host.
func ShellQuote(value string) (string, error) { return shellQuote(runtime.GOOS, value) }

func shellQuote(goos, value string) (string, error) {
	if goos == "windows" {
		if strings.ContainsAny(value, `"%`) {
			return "", errors.New(`model must not contain " or % on Windows`)
		}
		return `"` + value + `"`, nil
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", nil
}

func portVariable(goos string) string {
	if goos == "windows" {
		return "%PORT%"
	}
	return "$PORT"
}
