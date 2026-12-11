// Package tailscale exposes local web services on the host's tailnet through
// `tailscale serve`, or on the public internet through `tailscale funnel`.
// Tailscale persists background serve configuration itself, so Porto keeps no
// state of its own and reads exposures back from `tailscale serve status`.
package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/config"
	"github.com/porto-containers/porto/internal/process"
)

const (
	BinaryEnv      = "PORTO_TAILSCALE_BIN"
	commandTimeout = 30 * time.Second
	macAppBinary   = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
)

// FunnelPorts are the only HTTPS ports Tailscale Funnel accepts.
var FunnelPorts = []int{443, 8443, 10000}

var ErrNotInstalled = errors.New("tailscale CLI not found; install Tailscale from https://tailscale.com/download or set " + BinaryEnv)

// Runner executes the tailscale CLI and returns its stdout.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

type Client struct {
	run Runner
}

type Status struct {
	Installed    bool       `json:"installed"`
	Ready        bool       `json:"ready"`
	Version      string     `json:"version,omitempty"`
	BackendState string     `json:"backendState,omitempty"`
	DNSName      string     `json:"dnsName,omitempty"`
	Message      string     `json:"message,omitempty"`
	Exposures    []Exposure `json:"exposures"`
}

type Exposure struct {
	HTTPSPort  int    `json:"httpsPort"`
	Path       string `json:"path"`
	Target     string `json:"target"`
	TargetPort int    `json:"targetPort,omitempty"`
	URL        string `json:"url"`
	Funnel     bool   `json:"funnel"`
	Project    string `json:"project,omitempty"`
}

type ExposeRequest struct {
	TargetPort int
	HTTPSPort  int
	Funnel     bool
}

func New() *Client {
	return &Client{run: execRunner}
}

func NewWithRunner(run Runner) *Client {
	return &Client{run: run}
}

func binary() (string, error) {
	if configured := strings.TrimSpace(os.Getenv(BinaryEnv)); configured != "" {
		return configured, nil
	}
	if path, err := exec.LookPath("tailscale"); err == nil {
		return path, nil
	}
	if runtime.GOOS == "darwin" {
		if info, err := os.Stat(macAppBinary); err == nil && !info.IsDir() {
			return macAppBinary, nil
		}
	}
	return "", ErrNotInstalled
}

func execRunner(ctx context.Context, args ...string) ([]byte, error) {
	path, err := binary()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := process.NewCommand(ctx, "", path, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return nil, fmt.Errorf("tailscale %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return nil, fmt.Errorf("tailscale %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

type nodeStatus struct {
	Version      string `json:"Version"`
	BackendState string `json:"BackendState"`
	Self         *struct {
		DNSName string `json:"DNSName"`
	} `json:"Self"`
}

type serveConfig struct {
	Web map[string]struct {
		Handlers map[string]struct {
			Proxy string `json:"Proxy"`
			Path  string `json:"Path"`
			Text  string `json:"Text"`
		} `json:"Handlers"`
	} `json:"Web"`
	AllowFunnel map[string]bool `json:"AllowFunnel"`
}

// Status reports whether tailscale is usable and lists current HTTPS exposures.
// A missing or logged-out tailscale is a normal state, not an error.
func (c *Client) Status(ctx context.Context) (Status, error) {
	raw, err := c.run(ctx, "status", "--json")
	if errors.Is(err, ErrNotInstalled) {
		return Status{Message: err.Error(), Exposures: []Exposure{}}, nil
	}
	status := Status{Installed: true, Exposures: []Exposure{}}
	if err != nil {
		status.Message = err.Error()
		return status, nil
	}
	var node nodeStatus
	if decodeErr := json.Unmarshal(raw, &node); decodeErr != nil {
		return status, fmt.Errorf("decode tailscale status: %w", decodeErr)
	}
	status.Version = node.Version
	status.BackendState = node.BackendState
	if node.Self != nil {
		status.DNSName = strings.TrimSuffix(node.Self.DNSName, ".")
	}
	status.Ready = node.BackendState == "Running" && status.DNSName != ""
	if !status.Ready {
		status.Message = fmt.Sprintf("tailscale is %s; run 'tailscale up' and enable MagicDNS and HTTPS certificates for the tailnet", stateLabel(node.BackendState))
		return status, nil
	}
	serveRaw, err := c.run(ctx, "serve", "status", "--json")
	if err != nil {
		return status, fmt.Errorf("read tailscale serve configuration: %w", err)
	}
	exposures, err := parseServeConfig(serveRaw)
	if err != nil {
		return status, err
	}
	status.Exposures = exposures
	return status, nil
}

func stateLabel(state string) string {
	if state == "" {
		return "not connected"
	}
	return strings.ToLower(state)
}

func parseServeConfig(raw []byte) ([]Exposure, error) {
	exposures := []Exposure{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return exposures, nil
	}
	var config serveConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("decode tailscale serve configuration: %w", err)
	}
	for hostPort, web := range config.Web {
		host, portText, err := net.SplitHostPort(hostPort)
		if err != nil {
			continue
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			continue
		}
		for mount, handler := range web.Handlers {
			exposure := Exposure{
				HTTPSPort: port,
				Path:      mount,
				URL:       publicURL(host, port, mount),
				Funnel:    config.AllowFunnel[hostPort],
			}
			switch {
			case handler.Proxy != "":
				exposure.Target = handler.Proxy
				exposure.TargetPort = loopbackPort(handler.Proxy)
			case handler.Path != "":
				exposure.Target = "path:" + handler.Path
			default:
				exposure.Target = "text"
			}
			exposures = append(exposures, exposure)
		}
	}
	sort.Slice(exposures, func(i, j int) bool {
		if exposures[i].HTTPSPort != exposures[j].HTTPSPort {
			return exposures[i].HTTPSPort < exposures[j].HTTPSPort
		}
		return exposures[i].Path < exposures[j].Path
	})
	return exposures, nil
}

func publicURL(host string, port int, mount string) string {
	if port != 443 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return (&url.URL{Scheme: "https", Host: host, Path: mount}).String()
}

func loopbackPort(target string) int {
	parsed, err := url.Parse(target)
	if err != nil {
		return 0
	}
	switch parsed.Hostname() {
	case "127.0.0.1", "localhost", "::1":
	default:
		return 0
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		return 0
	}
	return port
}

// Annotate labels exposures that proxy to a Porto project's local port.
func Annotate(status *Status, projects []app.Project) {
	byPort := make(map[int]string, len(projects))
	for _, project := range projects {
		if project.Port > 0 {
			byPort[project.Port] = project.Name
		}
	}
	for index := range status.Exposures {
		status.Exposures[index].Project = byPort[status.Exposures[index].TargetPort]
	}
}

// Expose proxies an HTTPS port of the tailnet hostname to a loopback HTTP port.
// Re-exposing the same target updates it in place; an HTTPS port already used
// by a different target is refused rather than overwritten.
func (c *Client) Expose(ctx context.Context, request ExposeRequest) (Exposure, error) {
	if request.TargetPort < 1 || request.TargetPort > 65535 {
		return Exposure{}, fmt.Errorf("local port %d is outside 1-65535", request.TargetPort)
	}
	if slices.Contains(controlPorts(), request.TargetPort) {
		return Exposure{}, fmt.Errorf("local port %d is an unauthenticated Porto control port and must stay on loopback", request.TargetPort)
	}
	if request.HTTPSPort < 0 || request.HTTPSPort > 65535 {
		return Exposure{}, fmt.Errorf("HTTPS port %d is outside 1-65535", request.HTTPSPort)
	}
	if request.Funnel && request.HTTPSPort != 0 && !slices.Contains(FunnelPorts, request.HTTPSPort) {
		return Exposure{}, fmt.Errorf("tailscale funnel only accepts HTTPS ports %s", portList(FunnelPorts))
	}
	status, err := c.requireReady(ctx)
	if err != nil {
		return Exposure{}, err
	}
	httpsPort, existing, err := choosePort(status.Exposures, request)
	if err != nil {
		return Exposure{}, err
	}
	if existing != nil && existing.Funnel != request.Funnel {
		if err := c.disable(ctx, *existing); err != nil {
			return Exposure{}, err
		}
	}
	verb := "serve"
	if request.Funnel {
		verb = "funnel"
	}
	target := "http://127.0.0.1:" + strconv.Itoa(request.TargetPort)
	if _, err := c.run(ctx, verb, "--bg", "--yes", "--https="+strconv.Itoa(httpsPort), target); err != nil {
		return Exposure{}, err
	}
	slog.Info("Exposed local service through tailscale", "mode", verb, "httpsPort", httpsPort, "target", target)
	return Exposure{
		HTTPSPort:  httpsPort,
		Path:       "/",
		Target:     target,
		TargetPort: request.TargetPort,
		URL:        publicURL(status.DNSName, httpsPort, "/"),
		Funnel:     request.Funnel,
	}, nil
}

func controlPorts() []int {
	var ports []int
	for _, address := range []string{config.DaemonAddr, config.RouterAddr, config.RouterTLSAddress()} {
		if _, text, err := net.SplitHostPort(address); err == nil {
			if port, err := strconv.Atoi(text); err == nil {
				ports = append(ports, port)
			}
		}
	}
	return ports
}

func choosePort(exposures []Exposure, request ExposeRequest) (int, *Exposure, error) {
	used := map[int]*Exposure{}
	for index := range exposures {
		exposure := &exposures[index]
		if exposure.Path == "/" || used[exposure.HTTPSPort] == nil {
			used[exposure.HTTPSPort] = exposure
		}
	}
	if request.HTTPSPort != 0 {
		current := used[request.HTTPSPort]
		if current == nil {
			return request.HTTPSPort, nil, nil
		}
		if current.Path == "/" && current.TargetPort == request.TargetPort {
			return request.HTTPSPort, current, nil
		}
		return 0, nil, fmt.Errorf("tailnet HTTPS port %d already serves %s; unexpose it first or pick another --https-port", request.HTTPSPort, current.Target)
	}
	for _, exposure := range exposures {
		if exposure.Path == "/" && exposure.TargetPort == request.TargetPort && (!request.Funnel || slices.Contains(FunnelPorts, exposure.HTTPSPort)) {
			current := exposure
			return exposure.HTTPSPort, &current, nil
		}
	}
	candidates := FunnelPorts
	if !request.Funnel {
		candidates = append(slices.Clone(FunnelPorts), rangePorts(10001, 10099)...)
	}
	for _, port := range candidates {
		if used[port] == nil {
			return port, nil, nil
		}
	}
	return 0, nil, fmt.Errorf("no free tailnet HTTPS port among %s; pass --https-port or unexpose a service", portList(candidates[:min(len(candidates), 4)]))
}

func rangePorts(first, last int) []int {
	ports := make([]int, 0, last-first+1)
	for port := first; port <= last; port++ {
		ports = append(ports, port)
	}
	return ports
}

func portList(ports []int) string {
	parts := make([]string, len(ports))
	for index, port := range ports {
		parts[index] = strconv.Itoa(port)
	}
	return strings.Join(parts, ", ")
}

// Unexpose removes the root mount served on an HTTPS port.
func (c *Client) Unexpose(ctx context.Context, httpsPort int) (Exposure, error) {
	status, err := c.requireReady(ctx)
	if err != nil {
		return Exposure{}, err
	}
	for _, exposure := range status.Exposures {
		if exposure.HTTPSPort == httpsPort && exposure.Path == "/" {
			if err := c.disable(ctx, exposure); err != nil {
				return Exposure{}, err
			}
			slog.Info("Removed tailscale exposure", "httpsPort", httpsPort, "target", exposure.Target)
			return exposure, nil
		}
	}
	return Exposure{}, fmt.Errorf("nothing is served at / on tailnet HTTPS port %d", httpsPort)
}

// UnexposeTarget removes every root mount that proxies to a local port.
func (c *Client) UnexposeTarget(ctx context.Context, targetPort int) ([]Exposure, error) {
	status, err := c.requireReady(ctx)
	if err != nil {
		return nil, err
	}
	removed := []Exposure{}
	for _, exposure := range status.Exposures {
		if exposure.TargetPort != targetPort || exposure.Path != "/" {
			continue
		}
		if err := c.disable(ctx, exposure); err != nil {
			return removed, err
		}
		removed = append(removed, exposure)
	}
	if len(removed) == 0 {
		return nil, fmt.Errorf("local port %d is not exposed through tailscale", targetPort)
	}
	return removed, nil
}

func (c *Client) disable(ctx context.Context, exposure Exposure) error {
	verb := "serve"
	if exposure.Funnel {
		verb = "funnel"
	}
	_, err := c.run(ctx, verb, "--yes", "--https="+strconv.Itoa(exposure.HTTPSPort), "off")
	return err
}

func (c *Client) requireReady(ctx context.Context) (Status, error) {
	status, err := c.Status(ctx)
	if err != nil {
		return status, err
	}
	if !status.Installed {
		return status, ErrNotInstalled
	}
	if !status.Ready {
		return status, errors.New(status.Message)
	}
	return status, nil
}
