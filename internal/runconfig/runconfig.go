// Package runconfig resolves per-project launch commands, readiness paths and inference engine presets.
package runconfig

import (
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
	Preset        string  `json:"preset,omitempty"`
	Model         string  `json:"model,omitempty"`
	Arguments     string  `json:"arguments,omitempty"`
}

func Presets() []Preset { return slices.Clone(presets) }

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
	} else if request.Model != "" || request.Arguments != "" {
		return project, errors.New("model and arguments require a preset")
	}
	if request.Command != nil {
		project.RunCommand = strings.TrimSpace(*request.Command)
	}
	if request.ReadinessPath != nil {
		project.ReadinessPath = strings.TrimSpace(*request.ReadinessPath)
	}
	if project.ReadinessPath == DefaultReadinessPath {
		project.ReadinessPath = ""
	}
	if project.RunCommand != "" {
		if project.Strategy == "compose" {
			return project, errors.New("Compose projects launch from their Compose file; only the readiness path can be changed")
		}
		if err := validateCommand(project.RunCommand); err != nil {
			return project, err
		}
	}
	return project, validateReadinessPath(project.ReadinessPath)
}

func resolvePreset(project app.Project, request Request) (string, string, error) {
	index := slices.IndexFunc(presets, func(preset Preset) bool { return preset.ID == request.Preset })
	if index < 0 {
		return "", "", fmt.Errorf("unknown run preset %q", request.Preset)
	}
	preset := presets[index]
	model, err := resolveModel(project.Path, preset, strings.TrimSpace(request.Model))
	if err != nil {
		return "", "", err
	}
	quoted, err := shellQuote(runtime.GOOS, model)
	if err != nil {
		return "", "", err
	}
	parts := []string{preset.executable}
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
	if preset.ModelKind != ModelFile {
		return model, nil
	}
	if !filepath.IsAbs(model) {
		model = filepath.Join(projectPath, model)
	}
	info, err := os.Stat(model)
	if err != nil {
		return "", fmt.Errorf("model file is unavailable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("model %s is not a file", model)
	}
	return model, nil
}

func validateCommand(command string) error {
	if len(command) > maxCommandLength {
		return fmt.Errorf("run command must be at most %d bytes", maxCommandLength)
	}
	if strings.ContainsFunc(command, unicode.IsControl) {
		return errors.New("run command must be a single line without control characters")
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
