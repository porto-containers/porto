package tailscale

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/app"
)

const runningStatus = `{"Version":"1.0.0","BackendState":"Running","Self":{"DNSName":"devbox.example-tailnet.ts.net."}}`

type fakeTailscale struct {
	serve string
	calls []string
	fail  map[string]error
}

func (f *fakeTailscale) run(_ context.Context, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if err := f.fail[call]; err != nil {
		return nil, err
	}
	switch call {
	case "status --json":
		return []byte(runningStatus), nil
	case "serve status --json":
		return []byte(f.serve), nil
	}
	return nil, nil
}

func (f *fakeTailscale) mutations() []string {
	var result []string
	for _, call := range f.calls {
		if !strings.HasSuffix(call, "--json") {
			result = append(result, call)
		}
	}
	return result
}

const existingServe = `{
  "TCP": {"443": {"HTTPS": true}, "8443": {"HTTPS": true}},
  "Web": {
    "devbox.example-tailnet.ts.net:443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3000"}}},
    "devbox.example-tailnet.ts.net:8443": {"Handlers": {"/": {"Proxy": "http://localhost:4000"}, "/docs": {"Path": "/srv/docs"}}}
  },
  "AllowFunnel": {"devbox.example-tailnet.ts.net:8443": true}
}`

func TestStatusParsesServeConfiguration(t *testing.T) {
	fake := &fakeTailscale{serve: existingServe}
	status, err := NewWithRunner(fake.run).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Ready || status.DNSName != "devbox.example-tailnet.ts.net" {
		t.Fatalf("unexpected status %+v", status)
	}
	if len(status.Exposures) != 3 {
		t.Fatalf("expected 3 exposures, got %+v", status.Exposures)
	}
	first, second, third := status.Exposures[0], status.Exposures[1], status.Exposures[2]
	if first.URL != "https://devbox.example-tailnet.ts.net/" || first.TargetPort != 3000 || first.Funnel {
		t.Fatalf("unexpected first exposure %+v", first)
	}
	if second.URL != "https://devbox.example-tailnet.ts.net:8443/" || second.TargetPort != 4000 || !second.Funnel {
		t.Fatalf("unexpected second exposure %+v", second)
	}
	if third.Path != "/docs" || third.Target != "path:/srv/docs" || third.TargetPort != 0 {
		t.Fatalf("unexpected third exposure %+v", third)
	}

	Annotate(&status, []app.Project{{Name: "web", Port: 3000}, {Name: "idle"}})
	if status.Exposures[0].Project != "web" || status.Exposures[1].Project != "" {
		t.Fatalf("annotation mismatch %+v", status.Exposures)
	}
}

func TestStatusReportsMissingAndLoggedOutTailscale(t *testing.T) {
	missing := NewWithRunner(func(context.Context, ...string) ([]byte, error) { return nil, ErrNotInstalled })
	status, err := missing.Status(context.Background())
	if err != nil || status.Installed || status.Message == "" {
		t.Fatalf("missing tailscale: status=%+v err=%v", status, err)
	}

	loggedOut := NewWithRunner(func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"BackendState":"NeedsLogin"}`), nil
	})
	status, err = loggedOut.Status(context.Background())
	if err != nil || !status.Installed || status.Ready || !strings.Contains(status.Message, "needslogin") {
		t.Fatalf("logged out tailscale: status=%+v err=%v", status, err)
	}
	if _, err := loggedOut.Expose(context.Background(), ExposeRequest{TargetPort: 3000}); err == nil {
		t.Fatal("expose must fail while tailscale is logged out")
	}
}

func TestExposePicksFreePortAndRefusesConflicts(t *testing.T) {
	fake := &fakeTailscale{serve: existingServe}
	client := NewWithRunner(fake.run)

	exposure, err := client.Expose(context.Background(), ExposeRequest{TargetPort: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if exposure.HTTPSPort != 10000 || exposure.URL != "https://devbox.example-tailnet.ts.net:10000/" {
		t.Fatalf("unexpected exposure %+v", exposure)
	}
	if got := fake.mutations(); len(got) != 1 || got[0] != "serve --bg --yes --https=10000 http://127.0.0.1:5000" {
		t.Fatalf("unexpected commands %q", got)
	}

	if _, err := client.Expose(context.Background(), ExposeRequest{TargetPort: 5000, HTTPSPort: 443}); err == nil || !strings.Contains(err.Error(), "already serves http://127.0.0.1:3000") {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestExposeReusesExistingTargetAndSwitchesFunnel(t *testing.T) {
	fake := &fakeTailscale{serve: existingServe}
	exposure, err := NewWithRunner(fake.run).Expose(context.Background(), ExposeRequest{TargetPort: 3000, Funnel: true})
	if err != nil {
		t.Fatal(err)
	}
	if exposure.HTTPSPort != 443 || !exposure.Funnel {
		t.Fatalf("unexpected exposure %+v", exposure)
	}
	want := []string{"serve --yes --https=443 off", "funnel --bg --yes --https=443 http://127.0.0.1:3000"}
	if got := fake.mutations(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestExposeValidatesInput(t *testing.T) {
	client := NewWithRunner((&fakeTailscale{}).run)
	for _, request := range []ExposeRequest{
		{TargetPort: 0},
		{TargetPort: 70000},
		{TargetPort: 3000, HTTPSPort: 9443, Funnel: true},
		{TargetPort: 37623},
		{TargetPort: 37680},
		{TargetPort: 37681},
	} {
		if _, err := client.Expose(context.Background(), request); err == nil {
			t.Fatalf("expected validation error for %+v", request)
		}
	}
}

func TestUnexposeUsesMatchingMode(t *testing.T) {
	fake := &fakeTailscale{serve: existingServe}
	client := NewWithRunner(fake.run)
	if _, err := client.Unexpose(context.Background(), 8443); err != nil {
		t.Fatal(err)
	}
	removed, err := client.UnexposeTarget(context.Background(), 3000)
	if err != nil || len(removed) != 1 {
		t.Fatalf("removed=%+v err=%v", removed, err)
	}
	want := []string{"funnel --yes --https=8443 off", "serve --yes --https=443 off"}
	if got := fake.mutations(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if _, err := client.Unexpose(context.Background(), 9999); err == nil {
		t.Fatal("expected error for unknown port")
	}
	if _, err := client.UnexposeTarget(context.Background(), 9999); err == nil {
		t.Fatal("expected error for unexposed target")
	}
}

func TestExposeSurfacesCLIErrors(t *testing.T) {
	failure := errors.New("funnel not enabled for this node")
	fake := &fakeTailscale{serve: `{}`, fail: map[string]error{"funnel --bg --yes --https=443 http://127.0.0.1:3000": failure}}
	if _, err := NewWithRunner(fake.run).Expose(context.Background(), ExposeRequest{TargetPort: 3000, Funnel: true}); !errors.Is(err, failure) {
		t.Fatalf("expected CLI failure, got %v", err)
	}
}
