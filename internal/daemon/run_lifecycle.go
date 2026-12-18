package daemon

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/process"
)

const (
	// A readiness body usually asks a model to generate, which outlasts the plain check on a cold start.
	readinessBodyTimeout = 5 * time.Minute
	// Together with the signal fallback this stays under the CLI's one-minute request timeout.
	projectStopTimeout    = 45 * time.Second
	stopCommandOutputTail = 4096
)

// checkReadiness sends GET, or POST with a JSON body when one is configured.
func (s *Server) checkReadiness(ctx context.Context, port int, path, body string) (int, error) {
	client := *s.healthClient
	method := http.MethodGet
	if body != "" {
		method, client.Timeout = http.MethodPost, readinessBodyTimeout
	}
	request, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return 0, err
	}
	return response.StatusCode, nil
}

// stopProjectGracefully runs the configured stop command, then falls back to signals if the project is still up.
func (s *Server) stopProjectGracefully(ctx context.Context, project app.Project, running *projectProcess) error {
	if project.StopCommand == "" || project.Strategy == "compose" || projectProcessDone(running) {
		return stopProjectProcess(running)
	}
	if err := stopProjectSetup(running); err != nil {
		return err
	}
	if projectProcessDone(running) {
		return nil
	}
	timeout := projectStopTimeout
	if deadline, ok := ctx.Deadline(); ok {
		// Leave the signal fallback enough time before the caller gives up.
		timeout = min(timeout, time.Until(deadline)-2*projectProcessExitTimeout)
	}
	if timeout <= 0 {
		return stopProjectProcess(running)
	}
	deadline := time.Now().Add(timeout)
	stopContext, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	cmd := process.NewShellCommand(stopContext, project.Path, project.StopCommand, running.project.Port)
	cmd.Env = process.WithEnvironment(s.projectEnvironment(project, cmd.Env), "PORTO_PID="+strconv.Itoa(running.cmd.Process.Pid))
	output, err := cmd.CombinedOutput()
	if text := strings.TrimSpace(string(output[max(0, len(output)-stopCommandOutputTail):])); text != "" {
		s.logStop(project, text)
	}
	if err != nil {
		s.logStop(project, fmt.Sprintf("Stop command failed: %v; sending termination signals instead.", err))
		return stopProjectProcess(running)
	}
	if !waitForProjectProcess(running, time.Until(deadline)) {
		s.logStop(project, "Project is still running after its stop command; sending termination signals instead.")
	}
	return stopProjectProcess(running)
}

func (s *Server) logStop(project app.Project, message string) {
	if s.delivery != nil {
		message = s.delivery.Redact(project.ID, message)
	}
	if err := s.store.AddLog(context.Background(), project.ID, "system", message); err != nil {
		log.Printf("store stop log for %s: %v", project.Name, err)
	}
}
