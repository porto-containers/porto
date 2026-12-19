package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/inference"
	"github.com/porto-containers/porto/internal/ports"
)

const (
	swapWaiting  = "waiting"
	swapChanging = "changing"
	swapFailed   = "failed"

	// An agent leaves short gaps between requests, so one quiet check is not idle.
	swapQuietChecks = 3
	swapIdleLimit   = 30 * time.Minute
)

var (
	errSwapRunning = errors.New("a model change is already in progress")
	errNoEngine    = errors.New("add a ds4 engine on the Inference page first")
)

// localInference is the one engine the menu bar controls.
type localInference struct {
	Supported bool               `json:"supported"`
	ProjectID int64              `json:"projectId,omitempty"`
	Name      string             `json:"name,omitempty"`
	Status    string             `json:"status,omitempty"`
	Model     string             `json:"model,omitempty"`
	Models    []string           `json:"models"`
	Swap      *inferenceSwapView `json:"swap,omitempty"`
	Error     string             `json:"error,omitempty"`
	engine    inferenceEngine
}

type inferenceSwapView struct {
	Model   string `json:"model"`
	Phase   string `json:"phase"`
	Message string `json:"message,omitempty"`
}

// inferenceSwaps runs at most one model change at a time.
type inferenceSwaps struct {
	mu        sync.Mutex
	view      *inferenceSwapView
	cancel    context.CancelFunc
	done      chan struct{}
	pollDelay time.Duration
	active    func(context.Context, int) (int, error)
}

func (s *inferenceSwaps) current() *inferenceSwapView {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view == nil {
		return nil
	}
	view := *s.view
	return &view
}

func (s *inferenceSwaps) start(parent context.Context, model, phase string, run func(context.Context) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view != nil && s.view.Phase != swapFailed {
		return errSwapRunning
	}
	if parent.Err() != nil {
		return errors.New("Porto is shutting down")
	}
	ctx, cancel := context.WithCancel(parent)
	view, done := &inferenceSwapView{Model: model, Phase: phase}, make(chan struct{})
	s.view, s.cancel, s.done = view, cancel, done
	go func() {
		defer close(done)
		defer cancel()
		err := run(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err == nil || ctx.Err() != nil {
			s.view = nil
			return
		}
		log.Printf("change local model to %s: %v", model, err)
		view.Phase, view.Message = swapFailed, err.Error()
	}()
	return nil
}

// changing ends the cancellable wait.
func (s *inferenceSwaps) changing(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.view.Phase = swapChanging
	return nil
}

// abandon cancels a waiting change and forgets a failed one. A change that already stopped the old model must finish.
func (s *inferenceSwaps) abandon() error {
	s.mu.Lock()
	if s.view == nil || s.view.Phase == swapFailed {
		s.view = nil
		s.mu.Unlock()
		return nil
	}
	if s.view.Phase == swapChanging {
		s.mu.Unlock()
		return errSwapRunning
	}
	s.cancel()
	done := s.done
	s.mu.Unlock()
	<-done
	return nil
}

func (s *inferenceSwaps) close(ctx context.Context) error {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop the model change: %w", ctx.Err())
	}
}

// waitIdle returns once the engine answers no request for a few checks. ds4 closes each
// connection after its answer, so open connections are the requests in progress.
func (s *inferenceSwaps) waitIdle(ctx context.Context, port int, running func() (bool, error)) error {
	delay, active := s.pollDelay, s.active
	if delay == 0 {
		delay = 2 * time.Second
	}
	if active == nil {
		active = ports.Connections
	}
	limit, cancel := context.WithTimeout(ctx, swapIdleLimit)
	defer cancel()
	for quiet := 0; ; {
		up, err := running()
		if err != nil {
			return err
		}
		if !up {
			return errors.New("the engine stopped while Porto waited for it to finish; the model was not changed")
		}
		requests, err := active(limit, port)
		switch {
		case limit.Err() != nil:
		case err != nil:
			return err
		case requests > 0:
			quiet = 0
		default:
			quiet++
		}
		if quiet >= swapQuietChecks {
			return nil
		}
		select {
		case <-limit.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("the engine was still answering requests after %d minutes; the model was not changed", int(swapIdleLimit.Minutes()))
		case <-time.After(delay):
		}
	}
}

func (s *Server) localInferenceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/inference/local", func(w http.ResponseWriter, r *http.Request) {
		s.writeLocalInference(w, r, http.StatusOK)
	})
	mux.HandleFunc("POST /api/inference/local/start", s.startLocalInference)
	mux.HandleFunc("POST /api/inference/local/stop", s.stopLocalInference)
	mux.HandleFunc("PUT /api/inference/local/model", s.swapLocalModel)
	mux.HandleFunc("DELETE /api/inference/local/model", s.cancelLocalModelSwap)
}

func (s *Server) writeLocalInference(w http.ResponseWriter, r *http.Request, status int) {
	local, err := s.localInference(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSONStatus(w, status, local)
}

// localInference picks the active engine, otherwise the one that ran last, otherwise a configured one.
func (s *Server) localInference(ctx context.Context) (localInference, error) {
	local := localInference{Supported: runtime.GOOS != "windows", Models: []string{}, Swap: s.inferenceSwap.current()}
	if !local.Supported {
		return local, nil
	}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return local, err
	}
	var chosen app.Project
	var last app.InferenceRun
	best := [2]int64{-1, -1}
	for _, project := range projects {
		if !inference.IsEngine(project.Path) {
			continue
		}
		run, err := s.store.LastInferenceRun(ctx, project.ID)
		if err != nil {
			return local, err
		}
		rank := [2]int64{0, 0}
		if !run.StartedAt.IsZero() {
			rank[1] = run.StartedAt.UnixNano()
		}
		switch {
		case engineActive(project.Status):
			rank[0] = 2
		case project.RunCommand != "":
			rank[0] = 1
		}
		if rank[1] > 0 && rank[0] == 0 {
			rank[0] = 1
		}
		if rank[0] > best[0] || rank[0] == best[0] && rank[1] > best[1] {
			best, chosen, last = rank, project, run
		}
	}
	if chosen.ID == 0 {
		return local, nil
	}
	engine, err := s.inferenceEngine(ctx, chosen)
	if err != nil {
		local.Error = err.Error()
	}
	local.engine, local.ProjectID, local.Name, local.Status = engine, chosen.ID, chosen.Name, chosen.Status
	for _, model := range engine.Models {
		if model.Kind == inference.KindModel && model.Available {
			local.Models = append(local.Models, model.ID)
		}
	}
	local.Model = engine.Config.Model
	if model, ok := inference.Find(engine.Models, last.Model); ok && (model.Available || engineActive(chosen.Status)) {
		local.Model = model.ID
	}
	return local, nil
}

func engineActive(status string) bool {
	return status == "running" || status == "starting"
}

// recordInferenceRun remembers the launched model, so the menu bar can start it again.
func (s *Server) recordInferenceRun(ctx context.Context, project app.Project) {
	saved, err := s.store.InferenceConfig(ctx, project.ID)
	if err == nil && saved != "" {
		var config inference.Config
		if config, err = inference.ParseConfig(saved); err == nil {
			err = s.store.SetLastInferenceRun(ctx, project.ID, app.InferenceRun{Model: config.Model, StartedAt: time.Now().UTC()})
		}
	}
	if err != nil {
		log.Printf("remember the model started by %s: %v", project.Name, err)
	}
}

// runLocalModel requires the project reservation. It selects the model when needed and starts the engine.
func (s *Server) runLocalModel(ctx context.Context, projectID int64, modelID string) error {
	project, err := s.store.GetProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	engine, err := s.inferenceEngine(ctx, project)
	if err != nil {
		return err
	}
	model, ok := inference.Find(engine.Models, modelID)
	if !ok || model.Kind != inference.KindModel || !model.Available {
		return fmt.Errorf("model %q is not on this computer; choose one on the Inference page", modelID)
	}
	if !engine.Built {
		return fmt.Errorf("ds4-server is not built yet; run make in %s", project.Path)
	}
	if !engine.Saved || project.RunCommand == "" || engine.Config.Model != model.ID {
		if engine.Config.Model != model.ID {
			encoder, found := inference.Find(engine.Models, model.VisionID)
			engine.Config.Model = model.ID
			engine.Config.Vision = model.VisionID != "" && found && encoder.Available
			engine.Config.SSDStreaming = inference.NeedsStreaming(model, inference.PhysicalMemory())
		}
		encoded, err := json.Marshal(engine.Config)
		if err != nil {
			return err
		}
		if err := s.store.SetInferenceConfig(ctx, projectID, string(encoded)); err != nil {
			return err
		}
		applied, err := s.applyInferenceConfig(ctx, projectID)
		if err != nil {
			return err
		}
		if !applied.selectedReady {
			return fmt.Errorf("files for %s are missing; check them on the Inference page", model.ID)
		}
	}
	_, err = s.startProject(ctx, strconv.FormatInt(projectID, 10), true)
	if err == nil {
		s.syncKillSwitch(ctx)
	}
	return err
}

func (s *Server) reserveProject(ctx context.Context, projectID int64) (context.Context, func(), error) {
	if s.operations == nil {
		return ctx, func() {}, nil
	}
	reserved, release, err := s.operations.Reserve(ctx, "project:"+strconv.FormatInt(projectID, 10))
	if err != nil {
		return ctx, nil, errors.New("a project or delivery operation already owns this engine")
	}
	return reserved, release, nil
}

// controlledEngine reads the engine for a command, refusing when there is none to control.
func (s *Server) controlledEngine(w http.ResponseWriter, r *http.Request) (localInference, bool) {
	local, err := s.localInference(r.Context())
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	case local.ProjectID == 0:
		http.Error(w, errNoEngine.Error(), http.StatusNotFound)
	case local.Error != "":
		http.Error(w, local.Error, http.StatusConflict)
	default:
		return local, true
	}
	return local, false
}

func (s *Server) startLocalInference(w http.ResponseWriter, r *http.Request) {
	local, ok := s.controlledEngine(w, r)
	if !ok {
		return
	}
	if !engineActive(local.Status) {
		if err := s.inferenceSwap.abandon(); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if local.Model == "" {
			http.Error(w, "choose a model on the Inference page first", http.StatusConflict)
			return
		}
		ctx, release, err := s.reserveProject(r.Context(), local.ProjectID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		defer release()
		if err := s.runLocalModel(ctx, local.ProjectID, local.Model); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	s.writeLocalInference(w, r, http.StatusOK)
}

func (s *Server) stopLocalInference(w http.ResponseWriter, r *http.Request) {
	local, ok := s.controlledEngine(w, r)
	if !ok {
		return
	}
	if err := s.inferenceSwap.abandon(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	ctx, release, err := s.reserveProject(r.Context(), local.ProjectID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	defer release()
	if _, err := s.stopProject(ctx, strconv.FormatInt(local.ProjectID, 10), false); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.syncKillSwitch(r.Context())
	s.writeLocalInference(w, r, http.StatusOK)
}

func (s *Server) swapLocalModel(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ProjectID int64  `json:"projectId"`
		Model     string `json:"model"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid model change: "+err.Error(), http.StatusBadRequest)
		return
	}
	local, ok := s.controlledEngine(w, r)
	if !ok {
		return
	}
	if local.ProjectID != request.ProjectID {
		http.Error(w, "another engine is active now; choose the model again", http.StatusConflict)
		return
	}
	model, ok := inference.Find(local.engine.Models, request.Model)
	if !ok || model.Kind != inference.KindModel || !model.Available {
		http.Error(w, "choose a model that is on this computer", http.StatusBadRequest)
		return
	}
	if engineActive(local.Status) && model.ID == local.Model {
		s.writeLocalInference(w, r, http.StatusOK)
		return
	}
	settings, err := s.store.Settings(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	parent := s.runtimeContext
	if parent == nil {
		parent = context.Background()
	}
	wait, phase := settings.InferenceSwapWhenIdle && local.Status == "running", swapChanging
	if wait {
		phase = swapWaiting
	}
	err = s.inferenceSwap.start(parent, model.ID, phase, func(ctx context.Context) error {
		if wait {
			if err := s.inferenceSwap.waitIdle(ctx, local.engine.Port, func() (bool, error) {
				project, err := s.store.GetProjectByID(ctx, local.ProjectID)
				return project.Status == "running", err
			}); err != nil {
				return err
			}
		}
		if err := s.inferenceSwap.changing(ctx); err != nil {
			return err
		}
		ctx, release, err := s.reserveProject(ctx, local.ProjectID)
		if err != nil {
			return err
		}
		defer release()
		if engineActive(local.Status) {
			if _, err := s.stopProject(ctx, strconv.FormatInt(local.ProjectID, 10), false); err != nil {
				return fmt.Errorf("stop the current model: %w", err)
			}
		}
		return s.runLocalModel(ctx, local.ProjectID, model.ID)
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.writeLocalInference(w, r, http.StatusAccepted)
}

func (s *Server) cancelLocalModelSwap(w http.ResponseWriter, r *http.Request) {
	if err := s.inferenceSwap.abandon(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.writeLocalInference(w, r, http.StatusOK)
}
