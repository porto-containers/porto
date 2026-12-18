package daemon

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/inference"
	"github.com/porto-containers/porto/internal/process"
)

const (
	downloadRunning   = "running"
	downloadSucceeded = "succeeded"
	downloadFailed    = "failed"
	downloadCanceled  = "canceled"

	downloadTailLines = 6
	downloadLineLimit = 300
)

var (
	downloadPercent = regexp.MustCompile(`\b([0-9]{1,3})(?:\.[0-9]+)?%`)
	terminalEscape  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
)

type inferenceDownloadView struct {
	Status    string    `json:"status"`
	Targets   []string  `json:"targets"`
	Current   string    `json:"current"`
	Message   string    `json:"message"`
	Percent   *int      `json:"percent,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

type inferenceDownload struct {
	view   inferenceDownloadView
	cancel context.CancelFunc
}

// inferenceDownloads runs at most one ds4 model download per project.
type inferenceDownloads struct {
	mu   sync.Mutex
	jobs map[int64]*inferenceDownload
	wait sync.WaitGroup
}

func (d *inferenceDownloads) view(projectID int64) *inferenceDownloadView {
	d.mu.Lock()
	defer d.mu.Unlock()
	job := d.jobs[projectID]
	if job == nil {
		return nil
	}
	view := job.view
	return &view
}

func (d *inferenceDownloads) start(parent context.Context, project app.Project, directory string, targets []string, finish func(error) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if parent.Err() != nil {
		return errors.New("Porto is shutting down")
	}
	if job := d.jobs[project.ID]; job != nil && job.view.Status == downloadRunning {
		return errors.New("a model download is already running for this engine")
	}
	ctx, cancel := context.WithCancel(parent)
	job := &inferenceDownload{cancel: cancel, view: inferenceDownloadView{Status: downloadRunning, Targets: targets, Current: targets[0], StartedAt: time.Now().UTC()}}
	if d.jobs == nil {
		d.jobs = map[int64]*inferenceDownload{}
	}
	d.jobs[project.ID] = job
	d.wait.Go(func() {
		defer cancel()
		var err error
		for _, target := range targets {
			d.mu.Lock()
			job.view.Current, job.view.Message, job.view.Percent = target, "", nil
			d.mu.Unlock()
			if err = d.run(ctx, job, project, directory, target); err != nil {
				break
			}
		}
		canceled := ctx.Err() != nil
		if canceled {
			err = errors.New("canceled; download again to resume")
		}
		err = finish(err)
		d.mu.Lock()
		defer d.mu.Unlock()
		job.view.Percent = nil
		switch {
		case canceled:
			job.view.Status, job.view.Message = downloadCanceled, "Download canceled. Download again to resume."
		case err != nil:
			job.view.Status, job.view.Message = downloadFailed, err.Error()
		default:
			job.view.Status, job.view.Message = downloadSucceeded, ""
		}
	})
	return nil
}

// run lets ds4's own script download, resume and verify the files.
func (d *inferenceDownloads) run(ctx context.Context, job *inferenceDownload, project app.Project, directory, target string) error {
	cmd := process.NewCommand(ctx, project.Path, "/bin/sh", filepath.Join(project.Path, inference.DownloadScript), target)
	// The Hugging Face CLI hides its progress without a terminal unless TQDM_POSITION is -1.
	cmd.Env = process.WithEnvironment(os.Environ(), "DS4_GGUF_DIR="+directory, "TQDM_POSITION=-1")
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	tail := []string{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(reader)
		scanner.Split(scanProgressLines)
		for scanner.Scan() {
			line := strings.TrimSpace(terminalEscape.ReplaceAllString(strings.ToValidUTF8(scanner.Text(), ""), ""))
			if line == "" {
				continue
			}
			if runes := []rune(line); len(runes) > downloadLineLimit {
				line = string(runes[:downloadLineLimit])
			}
			var percent *int
			if match := downloadPercent.FindStringSubmatch(line); match != nil {
				if value, err := strconv.Atoi(match[1]); err == nil && value <= 100 {
					percent = &value
				}
			}
			if percent == nil {
				tail = append(tail, line)
				tail = tail[max(0, len(tail)-downloadTailLines):]
			}
			d.mu.Lock()
			job.view.Message, job.view.Percent = line, percent
			d.mu.Unlock()
		}
		// Keep draining after an oversized line so the downloader never blocks on output.
		_, _ = io.Copy(io.Discard, reader)
	}()
	err := cmd.Run()
	_ = writer.Close()
	<-done
	if err != nil {
		return fmt.Errorf("%s: %w: %s", target, err, strings.Join(tail, "\n"))
	}
	return nil
}

// scanProgressLines also splits on carriage returns, which progress bars use to redraw.
func scanProgressLines(data []byte, atEOF bool) (int, []byte, error) {
	if index := bytes.IndexAny(data, "\r\n"); index >= 0 {
		return index + 1, data[:index], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (d *inferenceDownloads) cancel(projectID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	job := d.jobs[projectID]
	if job == nil || job.view.Status != downloadRunning {
		return false
	}
	job.cancel()
	return true
}

func (d *inferenceDownloads) close(ctx context.Context) error {
	d.mu.Lock()
	for _, job := range d.jobs {
		job.cancel()
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() {
		d.wait.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for model downloads to stop: %w", ctx.Err())
	}
}
