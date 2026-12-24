// Package inference reads ds4 checkouts: which models they can download, which are on disk and how to serve them.
package inference

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	DownloadScript = "download_model.sh"
	maxScriptBytes = 1 << 20

	KindModel  = "model"
	KindVision = "vision"
	KindDraft  = "draft"
)

// Model is one download target of the ds4 script.
type Model struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	File        string `json:"file"`
	Description string `json:"description"`
	SizeBytes   int64  `json:"sizeBytes"`
	// ResidentBytes is the part that must fit in memory; the rest of the file stays on disk.
	ResidentBytes int64  `json:"residentBytes"`
	VisionID      string `json:"visionId"`
	Available     bool   `json:"available"`
	// MTP tells whether the file has a draft block for --mtp; nil until the file is on disk and readable.
	MTP *bool `json:"mtp,omitempty"`
}

var (
	scriptVariable = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)="([^"]*)"$`)
	scriptTarget   = regexp.MustCompile(`^  ([a-z0-9][a-z0-9.-]*)(?: \(alias.*\))?$`)
	scriptArm      = regexp.MustCompile(`^\s*([a-z0-9][a-z0-9.|-]*)\)\s*(.*)$`)
	scriptSize     = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?) (GiB|GB)\b`)
	scriptResident = regexp.MustCompile(`weights occupy ([0-9]+(?:\.[0-9]+)?) (GiB|GB)\b`)
	shardSuffix    = regexp.MustCompile(`-00001-of-([0-9]{5})\.gguf$`)
)

type scriptEntry struct {
	file, files string
	accessory   bool
}

// IsEngine reports whether a project is a ds4 checkout with a model downloader.
func IsEngine(projectPath string) bool {
	for _, name := range []string{DownloadScript, "ds4_server.c"} {
		if info, err := os.Stat(filepath.Join(projectPath, name)); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// ReadCatalog lists the models the checkout's own downloader knows, so new ds4 releases need no Porto change.
func ReadCatalog(projectPath string) ([]Model, error) {
	path := filepath.Join(projectPath, DownloadScript)
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("read ds4 model list: %w", err)
	}
	if info.Size() > maxScriptBytes {
		return nil, errors.New("ds4 model downloader is unexpectedly large")
	}
	script, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ds4 model list: %w", err)
	}
	models := parseCatalog(string(script))
	if len(models) == 0 {
		return nil, errors.New("no models recognized in download_model.sh; this ds4 version uses a format Porto does not know")
	}
	return models, nil
}

func parseCatalog(script string) []Model {
	lines := strings.Split(strings.ReplaceAll(script, "\r\n", "\n"), "\n")
	entries := parseEntries(lines)
	models := []Model{}
	files := map[string]string{}
	for _, target := range parseTargets(lines) {
		entry := entries[target.ID]
		if entry == nil || filepath.Base(entry.file) != entry.file || !strings.HasSuffix(entry.file, ".gguf") {
			continue
		}
		target.File, target.Kind = entry.file, KindModel
		if entry.accessory {
			// Other accessories, such as speculative decoding support and split halves, cannot be served alone.
			if !strings.Contains(target.ID, "vision") || strings.Contains(target.ID, "dspark") {
				continue
			}
			target.Kind = KindVision
			files[entry.file] = target.ID
		}
		models = append(models, target)
	}
	for index := range models {
		if models[index].Kind == KindModel {
			models[index].VisionID = matchVision(models[index], entries[models[index].ID], models, files)
		}
	}
	return models
}

// matchVision prefers an encoder the target downloads itself, then one that names the target, then the family's own.
func matchVision(model Model, entry *scriptEntry, models []Model, files map[string]string) string {
	for _, file := range strings.Fields(entry.files) {
		if id := files[file]; id != "" {
			return id
		}
	}
	family := model.ID
	if index := strings.LastIndex(family, "-"); index > 0 {
		family = family[:index]
	}
	fallback := ""
	for _, candidate := range models {
		if candidate.Kind != KindVision {
			continue
		}
		words := strings.FieldsFunc(candidate.Description, func(r rune) bool { return strings.ContainsRune(" ,;:()", r) })
		if slices.ContainsFunc(words, func(word string) bool { return strings.TrimSuffix(word, ".") == model.ID }) {
			return candidate.ID
		}
		if candidate.ID == family+"-vision" {
			fallback = candidate.ID
		}
	}
	return fallback
}

func parseTargets(lines []string) []Model {
	start := slices.Index(lines, "Targets:")
	if start < 0 {
		return nil
	}
	var targets []Model
	for _, line := range lines[start+1:] {
		if line == "Options:" {
			break
		}
		if match := scriptTarget.FindStringSubmatch(line); match != nil {
			targets = append(targets, Model{ID: match[1]})
		} else if text := strings.TrimSpace(line); text != "" && len(targets) > 0 {
			target := &targets[len(targets)-1]
			target.Description = strings.TrimSpace(target.Description + " " + text)
		}
	}
	for index := range targets {
		targets[index].SizeBytes = parseSize(scriptSize, targets[index].Description)
		targets[index].ResidentBytes = parseSize(scriptResident, targets[index].Description)
		if targets[index].ResidentBytes == 0 {
			targets[index].ResidentBytes = targets[index].SizeBytes
		}
	}
	return targets
}

func parseSize(pattern *regexp.Regexp, text string) int64 {
	match := pattern.FindStringSubmatch(text)
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0
	}
	unit := 1e9
	if match[2] == "GiB" {
		unit = 1 << 30
	}
	return int64(math.Round(value * unit))
}

// parseEntries reads the file assignments of the script's `case "$MODEL" in` block without running it.
func parseEntries(lines []string) map[string]*scriptEntry {
	variables := map[string]string{}
	entries := map[string]*scriptEntry{}
	var names, nestedNames []string
	inside, nested := false, false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inside {
			if match := scriptVariable.FindStringSubmatch(line); match != nil {
				variables[match[1]] = os.Expand(match[2], func(name string) string { return variables[name] })
			}
			inside = line == `case "$MODEL" in`
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "case "):
			nested = true
			continue
		case trimmed == "esac" && nested:
			nested, nestedNames = false, nil
			continue
		case trimmed == "esac":
			return entries
		}
		if match := scriptArm.FindStringSubmatch(line); match != nil {
			matched := strings.Split(match[1], "|")
			if nested {
				nestedNames = matched
			} else {
				names = matched
			}
			trimmed = match[2]
		}
		current := names
		if nested {
			current = nestedNames
		}
		for statement := range strings.SplitSeq(trimmed, ";") {
			key, value, ok := strings.Cut(strings.TrimSpace(statement), "=")
			// Loops assemble shard lists from a counter; the shard name itself says how many there are.
			if !ok || strings.Contains(value, "${part}") {
				continue
			}
			for _, name := range current {
				entry := entries[name]
				if entry == nil {
					entry = &scriptEntry{}
					entries[name] = entry
				}
				expanded := os.Expand(strings.Trim(value, `"`), func(variable string) string {
					if variable == "MODEL_FILE" {
						return entry.file
					}
					return variables[variable]
				})
				switch key {
				case "MODEL_FILE":
					entry.file = expanded
				case "MODEL_FILES":
					entry.files = expanded
				case "LINK_MODEL":
					entry.accessory = expanded == "0"
				}
			}
		}
		if strings.HasSuffix(trimmed, ";;") {
			if nested {
				nestedNames = nil
			} else {
				names = nil
			}
		}
	}
	return entries
}
