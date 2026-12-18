// Package sqnsl integrates sql-not-so-lite. Porto uses a daemon the user
// already runs when there is one, and otherwise runs a private one.
package sqnsl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/process"
)

const (
	defaultEndpoint = "http://127.0.0.1:9147"
	requestTimeout  = 15 * time.Second
	retryDelay      = 30 * time.Second

	ManagedByPorto    = "porto"
	ManagedByExternal = "external"
)

var (
	ErrInvalid   = errors.New("invalid SQLite database request")
	databaseName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

type Runner interface {
	LookPath(name string) (string, error)
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type ExecRunner struct{}

func (ExecRunner) LookPath(name string) (string, error) {
	return exec.LookPath(name)
}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return process.NewCommand(ctx, "", name, args...).CombinedOutput()
}

// Options select an existing installation. Empty values mean automatic.
type Options struct {
	// Path is an existing sqnsl binary for the daemon Porto runs.
	Path string
	// URL is an existing daemon. Porto never starts or installs one when set.
	URL string
	// TokenFile holds the admin token of an existing daemon.
	TokenFile string
}

func OptionsFrom(settings app.Settings) Options {
	return Options{Path: settings.SQLNotSoLitePath, URL: settings.SQLNotSoLiteURL, TokenFile: settings.SQLNotSoLiteTokenFile}
}

type Status struct {
	State      string    `json:"state"`
	Message    string    `json:"message"`
	UpdatedAt  time.Time `json:"updatedAt"`
	ManagedBy  string    `json:"managedBy,omitempty"`
	Endpoint   string    `json:"endpoint,omitempty"`
	Version    string    `json:"version,omitempty"`
	BinaryPath string    `json:"binaryPath,omitempty"`
}

type Result struct {
	ProjectPaths []string
	Output       string
}

// Database is a SQLite file served by sql-not-so-lite. Kind is "managed" for
// files it owns and "project" for files discovered inside a Porto project.
type Database struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	Tables    *int64 `json:"tables,omitempty"`
	Available bool   `json:"available"`
	Project   string `json:"project,omitempty"`
}

type Inventory struct {
	Status    Status     `json:"status"`
	Databases []Database `json:"databases"`
}

type Table struct {
	Name     string   `json:"name"`
	RowCount int64    `json:"rowCount"`
	Columns  []Column `json:"columns"`
}

type Column struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Nullable   bool   `json:"nullable"`
	PrimaryKey bool   `json:"primaryKey"`
}

type connection struct {
	*client
	options   Options
	managedBy string
	number    string
	binary    string
	daemon    *managedDaemon
}

type Manager struct {
	runner          Runner
	stateDir        string
	defaultEndpoint string
	install         func(ctx context.Context, destination string) error

	mu       sync.Mutex
	status   Status
	options  Options
	scanning bool
	failure  error
	failedAt time.Time

	connectMu sync.Mutex
	current   *connection
	closed    bool
}

func NewManager(stateDir string, runner Runner) *Manager {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Manager{
		runner: runner, stateDir: stateDir, defaultEndpoint: defaultEndpoint, install: installRelease,
		status: Status{State: "idle", Message: "Integration has not run yet.", UpdatedAt: time.Now().UTC()},
	}
}

// Configure applies on the next connection; a changed target reconnects.
func (m *Manager) Configure(options Options) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.options != options {
		m.options, m.failure = options, nil
	}
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) setStatus(status Status) {
	status.UpdatedAt = time.Now().UTC()
	m.mu.Lock()
	m.status = status
	m.mu.Unlock()
}

func (c *connection) status(state, message string) Status {
	return Status{State: state, Message: message, ManagedBy: c.managedBy, Endpoint: c.endpoint, Version: c.number, BinaryPath: c.binary}
}

func (c *connection) describe() string {
	if c.managedBy == ManagedByExternal {
		return "Using the existing sql-not-so-lite daemon at " + c.endpoint + "."
	}
	return "Porto runs a private sql-not-so-lite daemon."
}

func (m *Manager) Start(projects []app.Project, done func(Result, error)) bool {
	m.mu.Lock()
	if m.scanning {
		m.mu.Unlock()
		return false
	}
	m.scanning = true
	m.mu.Unlock()
	m.setStatus(Status{State: "running", Message: "Looking for SQLite databases."})

	go func() {
		result, err := m.Sync(context.Background(), projects)
		m.mu.Lock()
		m.scanning = false
		m.mu.Unlock()
		if done != nil {
			done(result, err)
		}
	}()
	return true
}

// Sync registers SQLite files found in projects. It installs and starts nothing
// unless a project contains one or the managed daemon already stores databases.
func (m *Manager) Sync(ctx context.Context, projects []app.Project) (result Result, err error) {
	defer func() {
		if err != nil {
			m.setStatus(Status{State: "error", Message: err.Error()})
		}
	}()
	result.ProjectPaths, err = ProjectPathsWithSQLite(projects)
	if err != nil {
		return Result{}, err
	}
	conn, err := m.connect(ctx, len(result.ProjectPaths) > 0 || m.hasManagedState())
	if err != nil {
		return result, err
	}
	if conn == nil {
		m.setStatus(Status{State: "idle", Message: "No SQLite databases found in orchestrated projects."})
		return result, nil
	}
	switch {
	case len(result.ProjectPaths) == 0:
		result.Output = "No SQLite databases found in orchestrated projects."
	case !conn.local():
		result.Output = "Project files were not scanned because the daemon runs on another host."
	default:
		count, err := conn.scan(ctx, result.ProjectPaths)
		if err != nil {
			return result, fmt.Errorf("scan project databases: %w", err)
		}
		result.Output = fmt.Sprintf("Found %d SQLite database(s) in %d project(s).", count, len(result.ProjectPaths))
	}
	m.setStatus(conn.status("ready", conn.describe()+" "+result.Output))
	return result, nil
}

// connect returns nil without an error when no daemon runs and start is false.
func (m *Manager) connect(ctx context.Context, start bool) (*connection, error) {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	if m.closed {
		return nil, errors.New("sql-not-so-lite integration is shutting down")
	}
	m.mu.Lock()
	options := m.options
	m.mu.Unlock()
	if m.current != nil {
		if m.current.options == options && m.current.daemon != nil && m.current.daemon.running() {
			return m.current, nil
		}
		if m.current.options == options && m.current.daemon == nil {
			if _, err := m.current.version(ctx); err == nil {
				return m.current, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if err := m.release(); err != nil {
			return nil, err
		}
	}
	conn, err := m.external(ctx, options)
	if err != nil {
		return nil, err
	}
	if conn == nil && start {
		conn, err = m.managed(ctx, options)
	}
	if err != nil || conn == nil {
		return nil, err
	}
	if conn.number, err = conn.version(ctx); err != nil {
		if conn.daemon != nil {
			err = errors.Join(err, conn.daemon.stop())
		}
		return nil, err
	}
	conn.options, m.current = options, conn
	return conn, nil
}

// external finds a daemon Porto did not start. An explicit URL must work; the
// default address is only used when sql-not-so-lite really answers there.
func (m *Manager) external(ctx context.Context, options Options) (*connection, error) {
	endpoint := options.URL
	if endpoint == "" {
		endpoint = m.defaultEndpoint
	}
	token := ""
	if options.TokenFile != "" {
		var err error
		if token, err = readTokenFile(options.TokenFile); err != nil {
			return nil, err
		}
	}
	found := newClient(endpoint, token)
	required, err := found.authRequired(ctx)
	if err != nil {
		if options.URL != "" {
			return nil, fmt.Errorf("the configured sql-not-so-lite daemon is unavailable; start it or clear its URL: %w", err)
		}
		return nil, ctx.Err()
	}
	if required && token == "" {
		return nil, fmt.Errorf("%w; set its token file in Settings to use the daemon at %s", ErrTokenRequired, endpoint)
	}
	if _, err := found.version(ctx); err != nil {
		if errors.Is(err, ErrTokenRequired) {
			return nil, fmt.Errorf("the daemon at %s rejected the configured token: %w", endpoint, err)
		}
		return nil, err
	}
	return &connection{client: found, managedBy: ManagedByExternal}, nil
}

func (m *Manager) managed(ctx context.Context, options Options) (*connection, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("sql-not-so-lite does not run on Windows; set the URL of an existing daemon")
	}
	if !filepath.IsAbs(m.stateDir) {
		return nil, errors.New("sql-not-so-lite requires an absolute Porto state directory")
	}
	binary, err := m.resolveBinary(ctx, options)
	if err != nil {
		return nil, err
	}
	daemon, connected, err := m.startManaged(ctx, binary)
	if err != nil {
		return nil, err
	}
	return &connection{client: connected, managedBy: ManagedByPorto, binary: binary, daemon: daemon}, nil
}

func (m *Manager) release() error {
	current := m.current
	m.current = nil
	if current == nil || current.daemon == nil {
		return nil
	}
	return current.daemon.stop()
}

// Disconnect stops only a daemon Porto started. Its databases are kept.
func (m *Manager) Disconnect() error {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	return m.release()
}

// Close disconnects permanently during shutdown.
func (m *Manager) Close() error {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	m.closed = true
	return m.release()
}

// List never installs anything. It restarts a managed daemon that already has
// databases, and repeats a failure for a while instead of retrying every poll.
func (m *Manager) List(ctx context.Context, projects []app.Project) (Inventory, error) {
	inventory := Inventory{Databases: []Database{}}
	m.mu.Lock()
	failure, recent, scanning := m.failure, time.Since(m.failedAt) < retryDelay, m.scanning
	m.mu.Unlock()
	if scanning {
		if !m.connectMu.TryLock() {
			inventory.Status = m.Status()
			return inventory, nil
		}
		m.connectMu.Unlock()
	}
	if failure != nil && recent {
		return inventory, failure
	}
	conn, err := m.connect(ctx, m.hasManagedState())
	if err != nil {
		if ctx.Err() == nil {
			m.mu.Lock()
			m.failure, m.failedAt = err, time.Now()
			m.mu.Unlock()
		}
		return inventory, err
	}
	if conn == nil {
		inventory.Status = Status{State: "idle", Message: "No sql-not-so-lite daemon is running. Create a database to start one.", UpdatedAt: time.Now().UTC()}
		return inventory, nil
	}
	inventory.Status = conn.status("ready", conn.describe())
	inventory.Status.UpdatedAt = time.Now().UTC()
	inventory.Databases, err = conn.databases(ctx, projects)
	return inventory, err
}

type databaseInfo struct {
	Name, Path string
	SizeBytes  int64
	TableCount int64
}

func (d databaseInfo) database() Database {
	return Database{ID: "managed:" + d.Name, Name: d.Name, Kind: "managed", Path: d.Path, SizeBytes: d.SizeBytes, Tables: &d.TableCount, Available: true}
}

func (c *connection) databases(ctx context.Context, projects []app.Project) ([]Database, error) {
	var managed []databaseInfo
	if err := c.do(ctx, requestTimeout, http.MethodGet, "/api/databases", nil, &managed); err != nil {
		return []Database{}, err
	}
	databases, seen := []Database{}, map[string]bool{}
	for _, item := range managed {
		seen[item.Path] = true
		if !validName(item.Name) {
			continue
		}
		databases = append(databases, item.database())
	}
	if !c.local() {
		return databases, nil
	}
	var discovered []struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		SourcePath string `json:"source_path"`
		SizeBytes  int64  `json:"size_bytes"`
		Available  bool   `json:"available"`
		Replica    bool   `json:"is_replica"`
		Kind       string `json:"kind"`
	}
	if err := c.do(ctx, requestTimeout, http.MethodGet, "/api/discovered", nil, &discovered); err != nil {
		return databases, err
	}
	// An existing daemon can index the whole home directory. Porto shows only
	// files that belong to its own projects.
	owner := projectOwner(projects)
	for _, item := range discovered {
		project := owner(item.SourcePath)
		if project == "" || seen[item.SourcePath] || item.Replica || item.Kind != "" {
			continue
		}
		databases = append(databases, Database{
			ID: "discovered:" + strconv.FormatInt(item.ID, 10), Name: item.Name, Kind: "project", Path: item.SourcePath,
			SizeBytes: item.SizeBytes, Available: item.Available, Project: project,
		})
	}
	sort.SliceStable(databases, func(i, j int) bool { return databases[i].Name < databases[j].Name })
	return databases, nil
}

// projectOwner returns the innermost project that contains a path.
func projectOwner(projects []app.Project) func(string) string {
	type root struct{ path, name string }
	roots := []root{}
	for _, project := range projects {
		if project.Path == "" {
			continue
		}
		roots = append(roots, root{filepath.Clean(project.Path), project.Name})
		if resolved, err := filepath.EvalSymlinks(project.Path); err == nil && resolved != filepath.Clean(project.Path) {
			roots = append(roots, root{resolved, project.Name})
		}
	}
	sort.SliceStable(roots, func(i, j int) bool { return len(roots[i].path) > len(roots[j].path) })
	return func(path string) string {
		for _, root := range roots {
			if strings.HasPrefix(path, root.path+string(filepath.Separator)) {
				return root.name
			}
		}
		return ""
	}
}

// validName excludes sql-not-so-lite's own catalog, which its API serves like
// any other database.
func validName(name string) bool {
	return databaseName.MatchString(name) && !strings.EqualFold(name, "catalog")
}

// Create starts a managed daemon when no existing one is available.
func (m *Manager) Create(ctx context.Context, name string) (Database, error) {
	if !validName(name) {
		return Database{}, fmt.Errorf("%w: use 1 to 64 letters, digits, underscores or hyphens, starting with a letter or digit; \"catalog\" is reserved", ErrInvalid)
	}
	conn, err := m.connect(ctx, true)
	if err != nil {
		return Database{}, err
	}
	m.mu.Lock()
	m.failure = nil
	m.mu.Unlock()
	var created databaseInfo
	if err := conn.do(ctx, requestTimeout, http.MethodPost, "/api/databases", map[string]string{"name": name}, &created); err != nil {
		return Database{}, err
	}
	m.setStatus(conn.status("ready", conn.describe()))
	return created.database(), nil
}

// Delete removes a managed database file. Project files are never deleted.
func (m *Manager) Delete(ctx context.Context, name string) error {
	if !validName(name) {
		return fmt.Errorf("%w: unknown managed database", ErrInvalid)
	}
	conn, err := m.reachable(ctx)
	if err != nil {
		return err
	}
	return conn.do(ctx, requestTimeout, http.MethodDelete, "/api/databases/"+url.PathEscape(name), nil, nil)
}

func (m *Manager) Schema(ctx context.Context, id string) ([]Table, error) {
	kind, value, _ := strings.Cut(id, ":")
	path := ""
	switch kind {
	case "managed":
		if validName(value) {
			path = "/api/databases/" + url.PathEscape(value) + "/schema"
		}
	case "discovered":
		if number, err := strconv.ParseInt(value, 10, 64); err == nil && number > 0 {
			path = "/api/discovered/" + strconv.FormatInt(number, 10) + "/schema"
		}
	}
	if path == "" {
		return nil, fmt.Errorf("%w: unknown database ID", ErrInvalid)
	}
	conn, err := m.reachable(ctx)
	if err != nil {
		return nil, err
	}
	tables := []Table{}
	if err := conn.do(ctx, requestTimeout, http.MethodGet, path, nil, &tables); err != nil {
		return nil, err
	}
	if tables == nil {
		return []Table{}, nil
	}
	for index := range tables {
		if tables[index].Columns == nil {
			tables[index].Columns = []Column{}
		}
	}
	return tables, nil
}

func (m *Manager) reachable(ctx context.Context) (*connection, error) {
	conn, err := m.connect(ctx, m.hasManagedState())
	if err == nil && conn == nil {
		err = errors.New("no sql-not-so-lite daemon is running")
	}
	return conn, err
}

// HTTPStatus maps an integration failure to a Porto API status.
func HTTPStatus(err error) int {
	var failure *apiError
	switch {
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest
	case errors.As(err, &failure) && failure.status < http.StatusInternalServerError:
		return failure.status
	default:
		return http.StatusServiceUnavailable
	}
}

func commandError(action string, output []byte, err error) error {
	message := strings.TrimSpace(string(output))
	if message == "" {
		return fmt.Errorf("%s failed: %w", action, err)
	}
	return fmt.Errorf("%s failed: %w: %s", action, err, message)
}
