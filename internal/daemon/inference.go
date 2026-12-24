package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/datafiles"
	"github.com/porto-containers/porto/internal/gitutil"
	"github.com/porto-containers/porto/internal/inference"
	"github.com/porto-containers/porto/internal/ports"
	"github.com/porto-containers/porto/internal/runconfig"
)

type inferenceResponse struct {
	Supported   bool              `json:"supported"`
	MemoryBytes uint64            `json:"memoryBytes"`
	Engines     []inferenceEngine `json:"engines"`
}

type inferenceEngine struct {
	ProjectID     int64                  `json:"projectId"`
	Name          string                 `json:"name"`
	Path          string                 `json:"path"`
	Status        string                 `json:"status"`
	Port          int                    `json:"port"`
	PinnedPort    int                    `json:"pinnedPort"`
	RunCommand    string                 `json:"runCommand"`
	Built         bool                   `json:"built"`
	Branch        string                 `json:"branch,omitempty"`
	Saved         bool                   `json:"saved"`
	FreeBytes     uint64                 `json:"freeBytes"`
	Config        inference.Config       `json:"config"`
	Models        []inference.Model      `json:"models"`
	Download      *inferenceDownloadView `json:"download,omitempty"`
	Error         string                 `json:"error,omitempty"`
	selectedReady bool
}

type inferenceRequest struct {
	inference.Config
	Port int `json:"port"`
}

func (s *Server) inferenceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/inference/engines", s.listInferenceEngines)
	mux.HandleFunc("PUT /api/inference/engines/{name}", s.guardProjectOperation(s.saveInferenceEngine))
	mux.HandleFunc("POST /api/inference/engines/{name}/download", s.guardProjectOperation(s.startInferenceDownload))
	mux.HandleFunc("DELETE /api/inference/engines/{name}/download", s.cancelInferenceDownload)
	mux.HandleFunc("POST /api/inference/engines/{name}/update", s.guardProjectOperation(s.updateInferenceEngine))
}

func (s *Server) listInferenceEngines(w http.ResponseWriter, r *http.Request) {
	response := inferenceResponse{Supported: runtime.GOOS != "windows", MemoryBytes: inference.PhysicalMemory(), Engines: []inferenceEngine{}}
	if response.Supported {
		projects, err := s.store.ListProjects(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, project := range projects {
			if !inference.IsEngine(project.Path) {
				continue
			}
			engine, err := s.inferenceEngine(r.Context(), project)
			if err != nil {
				engine.Error = err.Error()
			}
			response.Engines = append(response.Engines, engine)
		}
	}
	writeJSON(w, response)
}

func (s *Server) inferenceEngine(ctx context.Context, project app.Project) (inferenceEngine, error) {
	engine := inferenceEngine{
		ProjectID: project.ID, Name: project.Name, Path: project.Path, Status: project.Status, Port: project.Port, PinnedPort: project.PinnedPort,
		RunCommand: project.RunCommand, Models: []inference.Model{}, Config: inference.DefaultConfig(project.Path), Download: s.inference.view(project.ID),
	}
	if info, err := os.Stat(filepath.Join(project.Path, "ds4-server")); err == nil && info.Mode().IsRegular() {
		engine.Built = true
	}
	engine.Branch = gitutil.Branch(project.Path)
	saved, err := s.store.InferenceConfig(ctx, project.ID)
	if err != nil {
		return engine, err
	}
	if saved != "" {
		if engine.Config, err = inference.ParseConfig(saved); err != nil {
			return engine, err
		}
		engine.Saved = true
	}
	engine.FreeBytes = availableSpace(engine.Config.ModelsDir)
	catalog, err := inference.ReadCatalog(project.Path)
	if err != nil {
		return engine, err
	}
	engine.Models, err = inference.ReadLibrary(catalog, engine.Config.ModelsDir)
	if err != nil {
		engine.Models = catalog
		return engine, err
	}
	if model, ok := inference.Find(engine.Models, engine.Config.Model); !ok {
		engine.Config.Model = ""
	} else {
		engine.Config.Model = model.ID
		if !engine.Saved {
			encoder, found := inference.Find(engine.Models, model.VisionID)
			engine.Config.Vision = model.VisionID != "" && found && encoder.Available
			engine.Config.SSDStreaming = inference.NeedsStreaming(model, inference.PhysicalMemory())
		}
	}
	return engine, nil
}

// availableSpace measures the nearest existing parent, since the models directory is created by the first download.
func availableSpace(directory string) uint64 {
	for {
		if available, err := datafiles.AvailableSpace(directory); err == nil {
			return available
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return 0
		}
		directory = parent
	}
}

func (s *Server) saveInferenceEngine(w http.ResponseWriter, r *http.Request) {
	engine, _, ok := s.storeInferenceConfig(w, r)
	if ok {
		writeJSON(w, engine)
	}
}

// storeInferenceConfig saves the request and, once its files exist, the matching run configuration.
func (s *Server) storeInferenceConfig(w http.ResponseWriter, r *http.Request) (inferenceEngine, app.Project, bool) {
	fail := func(status int, err error) (inferenceEngine, app.Project, bool) {
		http.Error(w, err.Error(), status)
		return inferenceEngine{}, app.Project{}, false
	}
	var request inferenceRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return fail(http.StatusBadRequest, fmt.Errorf("invalid engine configuration: %w", err))
	}
	directory, err := s.expandScanRoot(request.ModelsDir)
	if err != nil {
		return fail(http.StatusBadRequest, errors.New("models directory is required"))
	}
	request.ModelsDir = filepath.Clean(directory)
	if request.KVCacheDir = strings.TrimSpace(request.KVCacheDir); request.KVCacheDir != "" {
		if directory, err = s.expandScanRoot(request.KVCacheDir); err != nil {
			return fail(http.StatusBadRequest, err)
		}
		request.KVCacheDir = filepath.Clean(directory)
	}
	if err := request.Validate(); err != nil {
		return fail(http.StatusBadRequest, err)
	}
	if request.Port < 0 || request.Port > 65535 {
		return fail(http.StatusBadRequest, errors.New("port must be between 1 and 65535, or 0 for automatic"))
	}
	project, err := s.store.GetProject(r.Context(), r.PathValue("name"))
	if errors.Is(err, sql.ErrNoRows) {
		return fail(http.StatusNotFound, errors.New("project not found"))
	}
	if err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	if runtime.GOOS == "windows" || !inference.IsEngine(project.Path) {
		return fail(http.StatusBadRequest, errors.New("project is not a ds4 checkout"))
	}
	encoded, err := json.Marshal(request.Config)
	if err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	if err := s.store.SetInferenceConfig(r.Context(), project.ID, string(encoded)); err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	if request.Port != project.PinnedPort {
		if err := s.store.SetPinnedPort(r.Context(), fmt.Sprint(project.ID), request.Port); err != nil {
			return fail(http.StatusInternalServerError, err)
		}
	}
	engine, err := s.applyInferenceConfig(r.Context(), project.ID)
	if err != nil {
		return fail(http.StatusBadRequest, err)
	}
	return engine, project, true
}

func (s *Server) applyInferenceConfig(ctx context.Context, projectID int64) (inferenceEngine, error) {
	project, err := s.store.GetProjectByID(ctx, projectID)
	if err != nil {
		return inferenceEngine{}, err
	}
	engine, err := s.inferenceEngine(ctx, project)
	if err != nil || engine.Config.Model == "" {
		return engine, err
	}
	selected, err := inference.Selection(engine.Models, engine.Config)
	if err != nil {
		return engine, err
	}
	for _, model := range selected {
		if !model.Available {
			return engine, nil
		}
	}
	request, err := inference.RunRequest(engine.Config, selected)
	if err != nil {
		return engine, err
	}
	stopCommand := project.StopCommand
	if stopCommand == "" {
		stopCommand = inference.StopCommand
	}
	request.StopCommand = &stopCommand
	updated, err := runconfig.Apply(project, request)
	if err != nil {
		return engine, err
	}
	if err := s.store.SetRunConfig(ctx, project.ID, updated); err != nil {
		return engine, err
	}
	engine.RunCommand, engine.selectedReady = updated.RunCommand, true
	return engine, nil
}

func (s *Server) startInferenceDownload(w http.ResponseWriter, r *http.Request) {
	engine, project, ok := s.storeInferenceConfig(w, r)
	if !ok {
		return
	}
	if engine.selectedReady {
		writeJSON(w, engine)
		return
	}
	selected, err := inference.Selection(engine.Models, engine.Config)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	targets := []string{}
	for _, model := range selected {
		if !model.Available {
			targets = append(targets, model.ID)
		}
	}
	parent := s.runtimeContext
	if parent == nil {
		parent = context.Background()
	}
	err = s.inference.start(parent, project, engine.Config.ModelsDir, targets, func(err error) error {
		message := "Model download finished."
		if err != nil {
			message = "Model download stopped: " + err.Error()
		} else if finished, applyErr := s.applyInferenceConfig(context.Background(), project.ID); applyErr != nil {
			err = fmt.Errorf("apply downloaded model: %w", applyErr)
			message = err.Error()
		} else if !finished.selectedReady {
			message = "Model download finished. Another model is selected now."
		}
		if logErr := s.store.AddLog(context.Background(), project.ID, "system", message); logErr != nil {
			log.Printf("store download log for %s: %v", project.Name, logErr)
		}
		return err
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	engine.Download = s.inference.view(project.ID)
	writeJSONStatus(w, http.StatusAccepted, engine)
}

func (s *Server) cancelInferenceDownload(w http.ResponseWriter, r *http.Request) {
	project, err := s.store.GetProject(r.Context(), r.PathValue("name"))
	if err != nil {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if !s.inference.cancel(project.ID) {
		http.Error(w, "no download is running", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// checkInferencePort refuses a busy fixed port instead of picking another one:
// the usual holder is the same engine started by hand, and a second copy of a
// large model can exhaust memory.
func (s *Server) checkInferencePort(ctx context.Context, project app.Project) error {
	if project.PinnedPort == 0 || ports.IsFree(project.PinnedPort) {
		return nil
	}
	config, err := s.store.InferenceConfig(ctx, project.ID)
	if err != nil || config == "" {
		return err
	}
	return fmt.Errorf("port %d is already in use, possibly by a model server started outside Porto; stop it or choose another port on the Inference page", project.PinnedPort)
}

// inferenceUpdateTimeout bounds a pull and a from-scratch build of ds4.
const inferenceUpdateTimeout = 30 * time.Minute

// updateInferenceEngine pulls and builds the checkout like `ds4-server.sh update`.
// A running server is left alone; it uses the new build after its next restart.
func (s *Server) updateInferenceEngine(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Branch string `json:"branch"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid update request: "+err.Error(), http.StatusBadRequest)
		return
	}
	project, err := s.store.GetProject(r.Context(), r.PathValue("name"))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if runtime.GOOS == "windows" || !inference.IsEngine(project.Path) {
		http.Error(w, "project is not a ds4 checkout", http.StatusBadRequest)
		return
	}
	if s.inference.view(project.ID) != nil && s.inference.view(project.ID).Status == downloadRunning {
		http.Error(w, "a model download is running; wait for it or cancel it first", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inferenceUpdateTimeout)
	defer cancel()
	result, err := inference.Update(ctx, project.Path, request.Branch)
	message := result.String()
	if err != nil {
		message = "ds4 update failed: " + err.Error()
	}
	if logErr := s.store.AddLog(context.Background(), project.ID, "system", message); logErr != nil {
		log.Printf("store update log for %s: %v", project.Name, logErr)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"result": result, "message": message})
}
