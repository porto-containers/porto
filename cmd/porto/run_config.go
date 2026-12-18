package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/porto-containers/porto/internal/runconfig"
)

const runConfigUsage = "usage: porto run-config <project> [--command <command>] [--ready-path <path>] [--ready-body <json>] [--stop-command <command>] [--preset <id> --model <model> [--args <arguments>]] [--reset] | --list-presets"

func runConfigCmd(args []string) error {
	project, request, listPresets, err := parseRunConfigArgs(args)
	if err != nil {
		return err
	}
	if listPresets {
		return writeOutput(runconfig.Presets())
	}
	if !daemonUp() {
		return errors.New("daemon is not running; start it with 'porto daemon start'")
	}
	path := "/api/projects/" + url.PathEscape(project) + "/run-config"
	if request == nil {
		return api(http.MethodGet, path, nil, os.Stdout)
	}
	return api(http.MethodPost, path, request, os.Stdout)
}

// parseRunConfigArgs returns a nil request when the current configuration should only be shown.
func parseRunConfigArgs(args []string) (string, *runconfig.Request, bool, error) {
	fs := flag.NewFlagSet("run-config", flag.ContinueOnError)
	command := fs.String("command", "", "shell command that replaces the detected one; empty restores it")
	readyPath := fs.String("ready-path", "", "HTTP path that must return 200; empty restores /")
	readyBody := fs.String("ready-body", "", "JSON sent with POST as the readiness check; empty restores GET")
	stopCommand := fs.String("stop-command", "", "shell command that stops the project; empty restores termination signals")
	preset := fs.String("preset", "", "inference engine preset")
	model := fs.String("model", "", "model file, directory or ID for the preset")
	arguments := fs.String("args", "", "extra shell arguments for the preset")
	reset := fs.Bool("reset", false, "restore the detected command, / readiness and termination signals")
	listPresets := fs.Bool("list-presets", false, "list inference engine presets")
	if err := parseInterspersed(fs, args, map[string]bool{"reset": true, "list-presets": true, "h": true, "help": true}); err != nil {
		return "", nil, false, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if *listPresets {
		if fs.NArg() != 0 || len(set) != 1 {
			return "", nil, false, errors.New(runConfigUsage)
		}
		return "", nil, true, nil
	}
	if fs.NArg() != 1 {
		return "", nil, false, errors.New(runConfigUsage)
	}
	project := fs.Arg(0)
	if len(set) == 0 {
		return project, nil, false, nil
	}
	if *reset {
		if len(set) != 1 {
			return "", nil, false, errors.New("--reset cannot be combined with other run-config flags")
		}
		empty := ""
		return project, &runconfig.Request{Command: &empty, ReadinessPath: &empty, ReadinessBody: &empty, StopCommand: &empty}, false, nil
	}
	if set["preset"] && *preset == "" {
		return "", nil, false, errors.New("--preset requires an ID; see porto run-config --list-presets")
	}
	if !set["preset"] && (set["model"] || set["args"]) {
		return "", nil, false, errors.New("--model and --args require --preset")
	}
	request := &runconfig.Request{Preset: *preset, Model: *model, Arguments: *arguments}
	if set["command"] {
		request.Command = command
	}
	if set["ready-path"] {
		request.ReadinessPath = readyPath
	}
	if set["ready-body"] {
		request.ReadinessBody = readyBody
	}
	if set["stop-command"] {
		request.StopCommand = stopCommand
	}
	if *model != "" {
		resolved, err := localModel(*preset, *model)
		if err != nil {
			return "", nil, false, err
		}
		request.Model = resolved
	}
	return project, request, false, nil
}

// localModel binds local paths to the caller's directory, since the daemon resolves them against the project.
func localModel(presetID, model string) (string, error) {
	preset, err := runconfig.FindPreset(presetID)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(model)
	if preset.ModelKind == runconfig.ModelFile {
		if err != nil {
			return "", fmt.Errorf("model file is unavailable: %w", err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("model %s is not a file", model)
		}
	} else if err != nil {
		return model, nil
	}
	absolute, err := filepath.Abs(model)
	if err != nil {
		return "", fmt.Errorf("resolve model path: %w", err)
	}
	return absolute, nil
}
