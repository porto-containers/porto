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

const runConfigUsage = "usage: porto run-config <project> [--command <command>] [--ready-path <path>] [--preset <id> --model <model> [--args <arguments>]] [--reset] | --list-presets"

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
	preset := fs.String("preset", "", "inference engine preset")
	model := fs.String("model", "", "model file, directory or ID for the preset")
	arguments := fs.String("args", "", "extra shell arguments for the preset")
	reset := fs.Bool("reset", false, "restore the detected command and / readiness")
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
		return project, &runconfig.Request{Command: &empty, ReadinessPath: &empty}, false, nil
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
	if *model != "" {
		// The daemon resolves relative paths against the project, so bind local ones to this directory first.
		if _, err := os.Stat(*model); err == nil {
			absolute, err := filepath.Abs(*model)
			if err != nil {
				return "", nil, false, fmt.Errorf("resolve model path: %w", err)
			}
			request.Model = absolute
		}
	}
	return project, request, false, nil
}
