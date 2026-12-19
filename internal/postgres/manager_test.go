package postgres

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/kubeadmin"
	"github.com/porto-containers/porto/internal/operations"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func operator(owner, version string, ready bool) []client.Object {
	labels := map[string]string{"app.kubernetes.io/name": "cloudnative-pg"}
	crdLabels := map[string]string{}
	if owner != "" {
		labels[ownerLabel], crdLabels[ownerLabel] = owner, owner
	}
	available := int32(0)
	if ready {
		available = 1
	}
	return []client.Object{
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: clusterCRD, Labels: crdLabels}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "cnpg-controller-manager", Namespace: "cnpg-system", Labels: labels},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Image: "registry.example:5000/cloudnative-pg/cloudnative-pg:" + version + "@sha256:abc"},
			}}}},
			Status: appsv1.DeploymentStatus{AvailableReplicas: available, UpdatedReplicas: available},
		},
	}
}

func testManager(t *testing.T, objects ...client.Object) (*Manager, client.Client) {
	t.Helper()
	s, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	s.AddKnownTypeWithName(clusterKind, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(clusterKind.GroupVersion().WithKind("ClusterList"), &unstructured.UnstructuredList{})
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		// The fake client has no server-side apply; simulate creation only.
		Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() != types.ApplyPatchType {
				return c.Patch(ctx, object, patch, opts...)
			}
			return c.Create(ctx, object)
		},
	}).Build()
	ops := operations.New(t.TempDir())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ops.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	manager := New(nil, ops)
	manager.connect = func(name string) (client.Client, error) {
		if name != "porto-dev" {
			return nil, errors.New("wrong context")
		}
		return c, nil
	}
	manager.download = func(context.Context) ([]byte, error) {
		t.Error("unexpected download")
		return nil, errors.New("unexpected download")
	}
	return manager, c
}

func requireCode(t *testing.T, err error, code int) {
	t.Helper()
	var known *kubeadmin.Error
	if !errors.As(err, &known) || known.Code != code {
		t.Fatalf("error = %v, want code %d", err, code)
	}
}

func TestOperatorStatusDistinguishesOwnership(t *testing.T) {
	for name, test := range map[string]struct {
		objects   []client.Object
		installed bool
		ready     bool
		managedBy string
		version   string
	}{
		"absent":            {},
		"porto":             {operator("porto", "1.31.0", true), true, true, ManagedByPorto, "1.31.0"},
		"existing":          {operator("", "1.29.0", true), true, true, ManagedByExternal, "1.29.0"},
		"not ready":         {operator("porto", "1.31.0", false), true, false, ManagedByPorto, "1.31.0"},
		"unidentified":      {operator("", "", true)[:1], true, true, ManagedByExternal, ""},
		"porto interrupted": {operator("porto", "", true)[:1], false, false, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			manager, _ := testManager(t, test.objects...)
			inventory, err := manager.List(context.Background(), "porto-dev")
			if err != nil {
				t.Fatal(err)
			}
			status := inventory.Operator
			if status.Installed != test.installed || status.Ready != test.ready || status.ManagedBy != test.managedBy || status.Version != test.version {
				t.Fatalf("status = %+v", status)
			}
		})
	}
}

func TestInstallRefusesExistingAndNewerOperators(t *testing.T) {
	for _, objects := range [][]client.Object{operator("", "1.29.0", true), operator("porto", "99.0.0", true)} {
		manager, _ := testManager(t, objects...)
		_, err := manager.InstallOperator(context.Background(), "porto-dev")
		requireCode(t, err, http.StatusConflict)
	}
}

func TestInstallAppliesOwnedManifestAndReportsTimeout(t *testing.T) {
	manager, c := testManager(t)
	manager.download = func(context.Context) ([]byte, error) {
		return []byte("apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: cnpg-manager, namespace: cnpg-system}\n"), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := manager.InstallOperator(ctx, "porto-dev"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var account corev1.ServiceAccount
		err := c.Get(context.Background(), types.NamespacedName{Namespace: "cnpg-system", Name: "cnpg-manager"}, &account)
		if err == nil {
			if !installer.Owned(&account) {
				t.Fatal("installed object is not marked as Porto-owned")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClusterLifecycle(t *testing.T) {
	ctx := context.Background()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "orders-app", Namespace: "shop"}, Data: map[string][]byte{"username": []byte("orders"), "password": []byte("synthetic"), "dbname": []byte("orders")}}
	manager, c := testManager(t, append(operator("", "1.31.0", true), secret)...)
	target := Target{"porto-dev", "shop", "orders"}
	created, err := manager.Create(ctx, CreateRequest{Context: "porto-dev", Namespace: "shop", Name: "orders", Instances: 3, StorageGiB: 5, Database: "orders", Version: 18})
	if err != nil || created.State != "starting" || !created.Managed || created.Instances != 3 || created.Storage != "5Gi" {
		t.Fatalf("created = %+v, err = %v", created, err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: "shop"}, &corev1.Namespace{}); err != nil {
		t.Fatalf("namespace was not created: %v", err)
	}
	if !strings.Contains(created.Image, "postgresql:18-") {
		t.Fatalf("image = %s", created.Image)
	}
	_, err = manager.Create(ctx, CreateRequest{Context: "porto-dev", Namespace: "shop", Name: "orders"})
	requireCode(t, err, http.StatusConflict)

	connection, err := manager.Connection(ctx, target, false)
	if err != nil || connection.Password != "" || connection.Host != "orders-rw.shop.svc" || connection.Username != "orders" {
		t.Fatalf("connection = %+v, err = %v", connection, err)
	}
	if connection, err = manager.Connection(ctx, target, true); err != nil || connection.Password != "synthetic" {
		t.Fatalf("revealed connection = %+v, err = %v", connection, err)
	}

	if stopped, err := manager.SetHibernated(ctx, target, true); err != nil || stopped.State != "stopped" {
		t.Fatalf("stopped = %+v, err = %v", stopped, err)
	}
	if started, err := manager.SetHibernated(ctx, target, false); err != nil || started.State != "starting" {
		t.Fatalf("started = %+v, err = %v", started, err)
	}
	if err := manager.Delete(ctx, target, true); err != nil {
		t.Fatal(err)
	}
	inventory, err := manager.List(ctx, "porto-dev")
	if err != nil || len(inventory.Clusters) != 0 {
		t.Fatalf("inventory = %+v, err = %v", inventory, err)
	}
}

func TestForeignClusterIsReadOnly(t *testing.T) {
	ctx := context.Background()
	target := Target{"porto-dev", "shop", "legacy"}
	foreign := newCluster(target)
	foreign.Object["spec"] = map[string]any{"instances": int64(2)}
	foreign.Object["status"] = map[string]any{"readyInstances": int64(1), "phase": "Failing over"}
	manager, _ := testManager(t, append(operator("", "1.31.0", true), foreign)...)
	inventory, err := manager.List(ctx, "porto-dev")
	if err != nil || len(inventory.Clusters) != 1 || inventory.Clusters[0].Managed || inventory.Clusters[0].State != "degraded" {
		t.Fatalf("inventory = %+v, err = %v", inventory, err)
	}
	requireCode(t, manager.Delete(ctx, target, false), http.StatusConflict)
	requireCode(t, manager.Delete(ctx, target, true), http.StatusConflict)
	_, err = manager.SetHibernated(ctx, target, true)
	requireCode(t, err, http.StatusConflict)
	_, err = manager.Connection(ctx, target, true)
	requireCode(t, err, http.StatusConflict)
}

func TestCreateNeedsReadyOperatorAndValidInput(t *testing.T) {
	ctx := context.Background()
	manager, _ := testManager(t, operator("porto", "1.31.0", false)...)
	_, err := manager.Create(ctx, CreateRequest{Context: "porto-dev", Name: "orders"})
	requireCode(t, err, http.StatusConflict)
	for name, request := range map[string]CreateRequest{
		"name":      {Name: "Orders"},
		"long name": {Name: strings.Repeat("a", 51)},
		"namespace": {Name: "orders", Namespace: "../x"},
		"instances": {Name: "orders", Instances: 10},
		"storage":   {Name: "orders", StorageGiB: -1},
		"database":  {Name: "orders", Database: `x"; DROP`},
		"reserved":  {Name: "orders", Owner: "postgres"},
		"version":   {Name: "orders", Version: 9},
	} {
		t.Run(name, func(t *testing.T) {
			request.Context = "porto-dev"
			_, err := manager.Create(ctx, request)
			requireCode(t, err, http.StatusBadRequest)
		})
	}
}
