package inference

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/porto-containers/porto/internal/runconfig"
)

const (
	ReadyServer = "server"
	ReadyAnswer = "answer"

	// StopCommand lets ds4 drain requests and save its KV cache; without one, a
	// project is killed after a few seconds.
	StopCommand = "kill -s TERM -- -$PORTO_PID"

	presetID   = "ds4"
	answerPath = "/v1/chat/completions"
	// The answer itself is not checked, so a few tokens prove that the model generates.
	answerBody = `{"messages":[{"role":"user","content":"Reply with OK."}],"max_tokens":16}`
)

// Config is what the Inference page saves for one engine.
type Config struct {
	ModelsDir     string `json:"modelsDir"`
	Model         string `json:"model"`
	Vision        bool   `json:"vision"`
	SSDStreaming  bool   `json:"ssdStreaming"`
	MTP           bool   `json:"mtp"`
	ContextTokens int    `json:"contextTokens"`
	Readiness     string `json:"readiness"`
	// ExactSampling keeps the normal sampling distribution while drafting.
	ExactSampling bool `json:"exactSampling"`
	// Zero leaves the engine's default for these numbers.
	Sessions     int    `json:"sessions"`
	OutputTokens int    `json:"outputTokens"`
	PowerPercent int    `json:"powerPercent"`
	SSDCacheGB   int    `json:"ssdCacheGB"`
	KVCacheDir   string `json:"kvCacheDir"`
	KVCacheGB    int    `json:"kvCacheGB"`
	Arguments    string `json:"arguments"`
	// Drafts holds DSpark files in the models directory, by model ID, because each fits only one checkpoint.
	Drafts map[string]string `json:"drafts,omitempty"`
	// Commands holds launch commands edited by hand, by model ID. They replace the generated command.
	Commands map[string]string `json:"commands,omitempty"`
}

func (c Config) Validate() error {
	if !filepath.IsAbs(c.ModelsDir) || strings.ContainsFunc(c.ModelsDir, unicode.IsControl) {
		return errors.New("models directory must be an absolute path")
	}
	if c.ContextTokens < 0 || c.ContextTokens > 10_000_000 {
		return errors.New("context size must be between 0 and 10000000 tokens")
	}
	if c.Sessions != 0 && (c.Sessions < 2 || c.Sessions > 64) {
		return errors.New("parallel requests must be between 2 and 64, or 0 for one at a time")
	}
	if c.OutputTokens < 0 || c.OutputTokens > 10_000_000 {
		return errors.New("output tokens must be between 0 and 10000000")
	}
	if c.PowerPercent < 0 || c.PowerPercent > 100 {
		return errors.New("GPU power must be between 1 and 100 percent, or 0 for the default")
	}
	if min(c.SSDCacheGB, c.KVCacheGB) < 0 || max(c.SSDCacheGB, c.KVCacheGB) > 100_000 {
		return errors.New("cache sizes must be between 0 and 100000 GB")
	}
	if c.KVCacheDir != "" && (!filepath.IsAbs(c.KVCacheDir) || strings.ContainsFunc(c.KVCacheDir, unicode.IsControl)) {
		return errors.New("prompt cache directory must be an absolute path")
	}
	for model, file := range c.Drafts {
		if model == "" || filepath.Base(file) != file || !strings.HasSuffix(file, ".gguf") || strings.ContainsFunc(file, unicode.IsControl) {
			return errors.New("a draft model must be a GGUF file in the models directory")
		}
	}
	if c.Readiness != ReadyServer && c.Readiness != ReadyAnswer {
		return errors.New("readiness must be server or answer")
	}
	if strings.ContainsFunc(c.Arguments, unicode.IsControl) {
		return errors.New("extra arguments must be a single line")
	}
	for model, command := range c.Commands {
		if model == "" || strings.TrimSpace(command) == "" {
			return errors.New("an edited command needs a model and must not be empty; reset it to use the default")
		}
		if err := runconfig.ValidateCommand("run", command); err != nil {
			return err
		}
	}
	return nil
}

// DefaultConfig follows the checkout's current ds4flash.gguf link when there is one.
func DefaultConfig(projectPath string) Config {
	config := Config{ModelsDir: filepath.Join(projectPath, "gguf"), Readiness: ReadyServer}
	if target, err := os.Readlink(filepath.Join(projectPath, "ds4flash.gguf")); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(projectPath, target)
		}
		config.ModelsDir = filepath.Dir(target)
		config.Model = filepath.Base(target)
	}
	return config
}

// ReadLibrary marks downloaded catalog models and adds other GGUF files found in the directory.
func ReadLibrary(catalog []Model, directory string) ([]Model, error) {
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read models directory: %w", err)
	}
	sizes := map[string]int64{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".gguf") {
			continue
		}
		// Stat follows links, so a library of symlinks works and broken ones are ignored.
		if info, err := os.Stat(filepath.Join(directory, entry.Name())); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			sizes[entry.Name()] = info.Size()
		}
	}
	models := slices.Clone(catalog)
	known := map[string]bool{}
	for index := range models {
		shards := shardNames(models[index].File)
		size := int64(0)
		models[index].Available = true
		for _, shard := range shards {
			known[shard] = true
			size += sizes[shard]
			models[index].Available = models[index].Available && sizes[shard] > 0
		}
		if models[index].Available {
			if models[index].ResidentBytes == models[index].SizeBytes {
				models[index].ResidentBytes = size
			}
			models[index].SizeBytes = size
			if models[index].Kind == KindModel {
				models[index].MTP = embeddedMTP(filepath.Join(directory, models[index].File))
			}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		size := sizes[name]
		if size > 0 && !known[name] && isDraftName(name) {
			models = append(models, Model{ID: name, Kind: KindDraft, File: name, SizeBytes: size, ResidentBytes: size, Available: true})
			continue
		}
		if size == 0 || known[name] || isLaterShard(name) || isAccessoryName(name) {
			continue
		}
		complete := true
		size = 0
		for _, shard := range shardNames(name) {
			complete = complete && sizes[shard] > 0
			size += sizes[shard]
		}
		if complete {
			models = append(models, Model{ID: name, Kind: KindModel, File: name, Description: "Found in the models directory.", SizeBytes: size, ResidentBytes: size, Available: true, MTP: embeddedMTP(filepath.Join(directory, name))})
		}
	}
	return models, nil
}

func shardNames(file string) []string {
	match := shardSuffix.FindStringSubmatch(file)
	if match == nil {
		return []string{file}
	}
	count, err := strconv.Atoi(match[1])
	if err != nil || count < 1 || count > 1000 {
		return []string{file}
	}
	names := make([]string, count)
	for index := range names {
		names[index] = strings.TrimSuffix(file, match[0]) + fmt.Sprintf("-%05d-of-%s.gguf", index+1, match[1])
	}
	return names
}

func isLaterShard(name string) bool {
	trimmed := strings.TrimSuffix(name, ".gguf")
	of := strings.LastIndex(trimmed, "-of-")
	if of < 6 {
		return false
	}
	number, err := strconv.Atoi(trimmed[of-5 : of])
	return err == nil && trimmed[of-6] == '-' && number > 1
}

func isAccessoryName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "mmproj") ||
		strings.HasSuffix(lower, "-vision.gguf") || strings.HasSuffix(lower, "vision-encoder.gguf")
}

func isDraftName(name string) bool { return strings.Contains(strings.ToLower(name), "dspark") }

// Find resolves a catalog ID or file name.
func Find(models []Model, id string) (Model, bool) {
	index := slices.IndexFunc(models, func(model Model) bool { return model.ID == id || model.File == id })
	if index < 0 {
		return Model{}, false
	}
	return models[index], true
}

// Selection returns the chosen model followed by its vision encoder when requested.
func Selection(models []Model, config Config) ([]Model, error) {
	model, ok := Find(models, config.Model)
	if !ok || model.Kind != KindModel {
		return nil, errors.New("choose a model")
	}
	selected := []Model{model}
	if config.Vision {
		encoder, ok := Find(models, model.VisionID)
		if model.VisionID == "" || !ok {
			return nil, fmt.Errorf("%s has no separate vision encoder", model.ID)
		}
		selected = append(selected, encoder)
	}
	return selected, nil
}

// RunRequest turns a configuration into the launch command and readiness check.
func RunRequest(config Config, selected []Model) (runconfig.Request, error) {
	request, err := launchRequest(config, selected)
	if err == nil && config.Readiness == ReadyAnswer {
		path, body := answerPath, answerBody
		request.ReadinessPath, request.ReadinessBody = &path, &body
	}
	return request, err
}

func launchRequest(config Config, selected []Model) (runconfig.Request, error) {
	if command, ok := config.Commands[selected[0].ID]; ok {
		preset, err := runconfig.FindPreset(presetID)
		if err != nil {
			return runconfig.Request{}, err
		}
		path, body := preset.ReadinessPath, ""
		return runconfig.Request{Command: &command, ReadinessPath: &path, ReadinessBody: &body}, nil
	}
	arguments := []string{}
	if len(selected) > 1 {
		encoder, err := runconfig.ShellQuote(filepath.Join(config.ModelsDir, selected[1].File))
		if err != nil {
			return runconfig.Request{}, err
		}
		arguments = append(arguments, "--vision", encoder)
	}
	if config.SSDStreaming {
		arguments = append(arguments, "--ssd-streaming")
		if config.SSDCacheGB > 0 {
			arguments = append(arguments, "--ssd-streaming-cache-experts", strconv.Itoa(config.SSDCacheGB)+"GB")
		}
	}
	// ds4 refuses to start when the model has no draft block, so the choice waits for one that does.
	drafting := config.MTP && (selected[0].MTP == nil || *selected[0].MTP)
	if draft := config.Drafts[selected[0].ID]; draft != "" {
		file, err := runconfig.ShellQuote(filepath.Join(config.ModelsDir, draft))
		if err != nil {
			return runconfig.Request{}, err
		}
		arguments = append(arguments, "--dspark", "--mtp-model", file)
		drafting = true
	} else if drafting {
		arguments = append(arguments, "--mtp")
	}
	if drafting && config.ExactSampling {
		arguments = append(arguments, "--mtp-exact-sampling")
	}
	if config.ContextTokens > 0 {
		arguments = append(arguments, "--ctx", strconv.Itoa(config.ContextTokens))
	}
	for _, option := range []struct {
		flag  string
		value int
	}{{"--tokens", config.OutputTokens}, {"--batched-session", config.Sessions}, {"--power", config.PowerPercent}} {
		if option.value > 0 {
			arguments = append(arguments, option.flag, strconv.Itoa(option.value))
		}
	}
	if config.KVCacheDir != "" {
		directory, err := runconfig.ShellQuote(config.KVCacheDir)
		if err != nil {
			return runconfig.Request{}, err
		}
		arguments = append(arguments, "--kv-disk-dir", directory)
		if config.KVCacheGB > 0 {
			arguments = append(arguments, "--kv-disk-space-mb", strconv.Itoa(config.KVCacheGB*1024))
		}
	}
	if extra := strings.TrimSpace(config.Arguments); extra != "" {
		arguments = append(arguments, extra)
	}
	return runconfig.Request{Preset: presetID, Model: filepath.Join(config.ModelsDir, selected[0].File), Arguments: strings.Join(arguments, " ")}, nil
}

func ParseConfig(value string) (Config, error) {
	var config Config
	if err := json.Unmarshal([]byte(value), &config); err != nil {
		return config, fmt.Errorf("read saved engine configuration: %w", err)
	}
	return config, nil
}

// NeedsStreaming leaves a quarter of memory for the context and the rest of the system.
func NeedsStreaming(model Model, memory uint64) bool {
	return memory > 0 && float64(model.ResidentBytes) > 0.75*float64(memory)
}
