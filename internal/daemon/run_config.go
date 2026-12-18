package daemon

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/runconfig"
)

type runConfigResponse struct {
	Project         string `json:"project"`
	DetectedCommand string `json:"detectedCommand"`
	RunCommand      string `json:"runCommand"`
	ReadinessPath   string `json:"readinessPath"`
	ReadinessBody   string `json:"readinessBody"`
	StopCommand     string `json:"stopCommand"`
	RestartRequired bool   `json:"restartRequired"`
}

func (s *Server) runPresets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, runconfig.Presets())
}

func (s *Server) getRunConfig(w http.ResponseWriter, r *http.Request) {
	project, ok := s.runConfigProject(w, r)
	if !ok {
		return
	}
	writeJSON(w, newRunConfigResponse(project, false))
}

func (s *Server) setRunConfig(w http.ResponseWriter, r *http.Request) {
	var request runconfig.Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid run configuration: "+err.Error(), http.StatusBadRequest)
		return
	}
	project, ok := s.runConfigProject(w, r)
	if !ok {
		return
	}
	previous := project
	project, err := runconfig.Apply(project, request)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.store.SetRunConfig(r.Context(), project.ID, project); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	active := s.running[project.ID] != nil
	s.mu.Unlock()
	// The stop command is read when the project stops, so it never needs a restart.
	launchChanged := previous.RunCommand != project.RunCommand || previous.ReadinessPath != project.ReadinessPath || previous.ReadinessBody != project.ReadinessBody
	writeJSON(w, newRunConfigResponse(project, active && launchChanged))
}

func (s *Server) runConfigProject(w http.ResponseWriter, r *http.Request) (app.Project, bool) {
	project, err := s.store.GetProject(r.Context(), r.PathValue("name"))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "project not found", http.StatusNotFound)
		return project, false
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return project, false
	}
	return project, true
}

func newRunConfigResponse(project app.Project, restartRequired bool) runConfigResponse {
	return runConfigResponse{
		Project: project.Name, DetectedCommand: project.Command, RunCommand: project.RunCommand,
		ReadinessPath: runconfig.ReadinessPath(project), ReadinessBody: project.ReadinessBody, StopCommand: project.StopCommand,
		RestartRequired: restartRequired,
	}
}
