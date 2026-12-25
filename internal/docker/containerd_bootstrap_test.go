//go:build !windows

package docker

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	namespacesapi "github.com/containerd/containerd/api/services/namespaces/v1"
	"github.com/porto-containers/porto/internal/windowscontainers"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	grpc_health_v1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

type emptyNamespaceServer struct {
	namespacesapi.UnimplementedNamespacesServer
	createErr error

	mu      sync.Mutex
	created []string
}

func (s *emptyNamespaceServer) List(context.Context, *namespacesapi.ListNamespacesRequest) (*namespacesapi.ListNamespacesResponse, error) {
	return &namespacesapi.ListNamespacesResponse{}, nil
}

func (s *emptyNamespaceServer) Create(_ context.Context, request *namespacesapi.CreateNamespaceRequest) (*namespacesapi.CreateNamespaceResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created = append(s.created, request.GetNamespace().GetName())
	return &namespacesapi.CreateNamespaceResponse{Namespace: request.GetNamespace()}, s.createErr
}

// serveSyntheticContainerd uses a short directory because Unix socket paths are length-limited.
func serveSyntheticContainerd(t *testing.T, namespaces namespacesapi.NamespacesServer) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "porto-ctrd-")
	if err != nil {
		t.Fatal(err)
	}
	address := filepath.Join(directory, "containerd.sock")
	listener, err := net.Listen("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	healthService := health.NewServer()
	healthService.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(server, healthService)
	namespacesapi.RegisterNamespacesServer(server, namespaces)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = os.RemoveAll(directory)
	})
	return address
}

func TestNewContainerdGetsItsNamespaceCreated(t *testing.T) {
	for _, test := range []struct {
		name       string
		namespace  string
		createErr  error
		wantCreate bool
		wantError  bool
	}{
		{name: "missing namespace is created", namespace: "default", wantCreate: true},
		{
			name: "namespace created meanwhile by another client", namespace: "default",
			createErr: status.Error(codes.AlreadyExists, "synthetic race"), wantCreate: true,
		},
		{
			name: "creation failure is reported", namespace: "default",
			createErr: status.Error(codes.PermissionDenied, "synthetic refusal"), wantCreate: true, wantError: true,
		},
		{name: "owned Windows namespace is never created without markers", namespace: windowscontainers.Namespace, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &emptyNamespaceServer{createErr: test.createErr}
			address := serveSyntheticContainerd(t, service)
			client, err := newGRPCContainerRuntime(
				t.Context(), test.namespace, "synthetic containerd",
				func(ctx context.Context, _ string) (net.Conn, error) { return dialLocalContainerd(ctx, address) },
				nil, t.TempDir(), &fakeRunner{}, "", "", nil, nil,
			)
			if err == nil {
				defer client.Close()
			}
			if (err != nil) != test.wantError {
				t.Fatalf("connect error = %v, want error %t", err, test.wantError)
			}
			service.mu.Lock()
			defer service.mu.Unlock()
			if test.wantCreate != (len(service.created) == 1 && service.created[0] == test.namespace) {
				t.Fatalf("created namespaces = %v, want creation %t", service.created, test.wantCreate)
			}
		})
	}
}

func TestLocalContainerdDiscoverySkipsAbsentSocketsAtOnce(t *testing.T) {
	address := serveSyntheticContainerd(t, &emptyNamespaceServer{})
	missing := t.TempDir()
	t.Setenv("CONTAINERD_ADDRESS", filepath.Join(missing, "first.sock"))
	t.Setenv("NERDCTL_ADDRESS", address)
	t.Setenv("CONTAINERD_NAMESPACE", "default")
	manager := New(&fakeRunner{})
	manager.directCLI = true
	started := time.Now()
	client, err := manager.connectContainerRuntime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("connecting took %s; an absent socket used up its health-check timeout", elapsed)
	}
}
