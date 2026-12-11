package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/porto-containers/porto/internal/tailscale"
)

type tailscaleExposeRequest struct {
	Project   string `json:"project,omitempty"`
	Port      int    `json:"port,omitempty"`
	HTTPSPort int    `json:"httpsPort,omitempty"`
	Funnel    bool   `json:"funnel,omitempty"`
}

func (s *Server) tailscaleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/integrations/tailscale", s.tailscaleStatus)
	mux.HandleFunc("POST /api/integrations/tailscale/expose", s.tailscaleExpose)
	mux.HandleFunc("POST /api/integrations/tailscale/unexpose", s.tailscaleUnexpose)
}

func (s *Server) tailscaleClient() *tailscale.Client {
	if s.tailscale != nil {
		return s.tailscale
	}
	return tailscale.New()
}

func (s *Server) tailscaleStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.tailscaleClient().Status(r.Context())
	if err != nil {
		slog.Warn("Tailscale status failed", "error", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tailscale.Annotate(&status, projects)
	writeJSON(w, status)
}

func decodeTailscaleRequest(r *http.Request) (tailscaleExposeRequest, error) {
	var request tailscaleExposeRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return request, fmt.Errorf("invalid tailscale request: %w", err)
	}
	return request, nil
}

func (s *Server) resolveTailscaleTarget(r *http.Request, request tailscaleExposeRequest) (int, int, error) {
	if request.Project == "" {
		return request.Port, http.StatusOK, nil
	}
	project, err := s.store.GetProject(r.Context(), request.Project)
	if err != nil {
		return 0, http.StatusNotFound, fmt.Errorf("project %q not found", request.Project)
	}
	if project.Port <= 0 {
		return 0, http.StatusConflict, fmt.Errorf("project %q has no local port yet; start it first", project.Name)
	}
	return project.Port, http.StatusOK, nil
}

func (s *Server) tailscaleExpose(w http.ResponseWriter, r *http.Request) {
	request, err := decodeTailscaleRequest(r)
	if err == nil && (request.Project == "") == (request.Port == 0) {
		err = errors.New("specify exactly one of project or port")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	port, code, err := s.resolveTailscaleTarget(r, request)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	exposure, err := s.tailscaleClient().Expose(r.Context(), tailscale.ExposeRequest{TargetPort: port, HTTPSPort: request.HTTPSPort, Funnel: request.Funnel})
	if err != nil {
		slog.Warn("Tailscale expose failed", "targetPort", port, "funnel", request.Funnel, "error", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	exposure.Project = request.Project
	writeJSON(w, exposure)
}

func (s *Server) tailscaleUnexpose(w http.ResponseWriter, r *http.Request) {
	request, err := decodeTailscaleRequest(r)
	if err == nil && countSet(request.Project != "", request.Port != 0, request.HTTPSPort != 0) != 1 {
		err = errors.New("specify exactly one of project, port, or httpsPort")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	client := s.tailscaleClient()
	var removed []tailscale.Exposure
	if request.HTTPSPort != 0 {
		var exposure tailscale.Exposure
		exposure, err = client.Unexpose(r.Context(), request.HTTPSPort)
		removed = []tailscale.Exposure{exposure}
	} else {
		port, code, resolveErr := s.resolveTailscaleTarget(r, request)
		if resolveErr != nil {
			http.Error(w, resolveErr.Error(), code)
			return
		}
		removed, err = client.UnexposeTarget(r.Context(), port)
	}
	if err != nil {
		slog.Warn("Tailscale unexpose failed", "error", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"removed": removed})
}

func countSet(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}
