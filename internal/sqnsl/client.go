package sqnsl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maximumResponseBytes = 32 << 20

// ErrTokenRequired reports a daemon that rejects requests without its token.
var ErrTokenRequired = errors.New("sql-not-so-lite requires its admin token")

// apiError is a response returned by the sql-not-so-lite daemon.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return "sql-not-so-lite: " + e.message }

type client struct {
	endpoint string
	token    string
	http     *http.Client
}

func newClient(endpoint, token string) *client {
	return &client{
		endpoint: strings.TrimSuffix(endpoint, "/"),
		token:    token,
		http: &http.Client{
			// The admin token must only ever reach the configured origin.
			Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// NormalizeURL validates the address of an existing daemon.
func NormalizeURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("sql-not-so-lite URL must be an http or https address such as http://127.0.0.1:9147")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.Trim(parsed.Path, "/") != "" {
		return "", errors.New("sql-not-so-lite URL must not contain credentials, a path, a query or a fragment")
	}
	if parsed.Scheme == "http" && !loopback(parsed.Hostname()) {
		return "", errors.New("sql-not-so-lite on another host requires https, because requests carry its admin token")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *client) local() bool {
	parsed, err := url.Parse(c.endpoint)
	return err == nil && loopback(parsed.Hostname())
}

func (c *client) do(ctx context.Context, timeout time.Duration, method, path string, body, target any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("reach sql-not-so-lite at %s: %w", c.endpoint, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read sql-not-so-lite response: %w", err)
	}
	if len(data) > maximumResponseBytes {
		return errors.New("sql-not-so-lite response exceeds 32 MiB")
	}
	if response.StatusCode == http.StatusUnauthorized {
		return ErrTokenRequired
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &failure) != nil || failure.Error == "" {
			failure.Error = "HTTP " + strconv.Itoa(response.StatusCode)
		}
		return &apiError{response.StatusCode, failure.Error}
	}
	if target == nil {
		return nil
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode sql-not-so-lite response: %w", err)
	}
	return nil
}

// authRequired identifies a sql-not-so-lite daemon through its public endpoint.
func (c *client) authRequired(ctx context.Context) (bool, error) {
	var auth struct {
		Required *bool `json:"required"`
	}
	probe := newClient(c.endpoint, "")
	if err := probe.do(ctx, 2*time.Second, http.MethodGet, "/api/auth", nil, &auth); err != nil {
		return false, err
	}
	if auth.Required == nil {
		return false, fmt.Errorf("%s is not a sql-not-so-lite daemon", c.endpoint)
	}
	return *auth.Required, nil
}

func (c *client) version(ctx context.Context) (string, error) {
	var health struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := c.do(ctx, 2*time.Second, http.MethodGet, "/api/health", nil, &health); err != nil {
		return "", err
	}
	if health.Status != "ok" {
		return "", fmt.Errorf("%s did not report a healthy sql-not-so-lite daemon", c.endpoint)
	}
	return health.Version, nil
}

// scan retries while the daemon runs its own startup or periodic scan.
func (c *client) scan(ctx context.Context, paths []string) (int, error) {
	var result struct {
		Scanned int `json:"scanned"`
	}
	for {
		err := c.do(ctx, 5*time.Minute, http.MethodPost, "/api/scan", map[string]any{"paths": paths}, &result)
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != http.StatusConflict {
			return result.Scanned, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
