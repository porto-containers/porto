package postgres

import (
	"context"
	"errors"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var ordersTarget = Target{"porto-dev", "shop", "orders"}

func ordersCluster() *unstructured.Unstructured {
	object := newCluster(ordersTarget)
	object.SetUID("orders-uid")
	object.SetLabels(map[string]string{ownerLabel: "porto"})
	object.Object["spec"] = map[string]any{
		"instances": int64(2), "storage": map[string]any{"size": "5Gi"},
		"bootstrap": map[string]any{"initdb": map[string]any{"database": "orders", "owner": "orders"}},
	}
	object.Object["status"] = map[string]any{"image": "registry.example/postgresql:18.1", "readyInstances": int64(2)}
	return object
}

func ordersVolume(name, status string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "shop", UID: "volume-uid",
		Labels:          map[string]string{clusterLabel: "orders"},
		Annotations:     map[string]string{serialAnnotation: "1", statusAnnotation: status},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "postgresql.cnpg.io/v1", Kind: "Cluster", Name: "orders", UID: "orders-uid"}},
	}}
}

func volume(t *testing.T, c client.Client, name string) *corev1.PersistentVolumeClaim {
	t.Helper()
	claim := &corev1.PersistentVolumeClaim{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "shop", Name: name}, claim); err != nil {
		t.Fatal(err)
	}
	return claim
}

func TestDeleteKeepsDataThatRestoreBringsBack(t *testing.T) {
	ctx := context.Background()
	manager, c := testManager(t, append(operator("porto", "1.31.0", true), ordersCluster(), ordersVolume("orders-1", "ready"), ordersVolume("orders-2", "initializing"))...)
	if err := manager.Delete(ctx, ordersTarget, false); err != nil {
		t.Fatal(err)
	}
	if kept := volume(t, c, "orders-1"); len(kept.OwnerReferences) != 0 {
		t.Fatalf("kept volume still has an owner: %+v", kept.OwnerReferences)
	}
	if partial := volume(t, c, "orders-2"); len(partial.OwnerReferences) != 1 {
		t.Fatal("a volume without data was kept")
	}
	inventory, err := manager.List(ctx, "porto-dev")
	if err != nil || len(inventory.Clusters) != 0 || len(inventory.Retained) != 1 {
		t.Fatalf("inventory = %+v, err = %v", inventory, err)
	}
	kept := inventory.Retained[0]
	if kept.Name != "orders" || kept.Database != "orders" || kept.Storage != "5Gi" || kept.DeletedAt == "" || len(kept.Volumes) != 1 {
		t.Fatalf("retained = %+v", kept)
	}

	// CloudNativePG would adopt the old data under a new, unrelated request.
	_, err = manager.Create(ctx, CreateRequest{Context: "porto-dev", Namespace: "shop", Name: "orders"})
	requireCode(t, err, http.StatusConflict)

	restored, err := manager.Restore(ctx, ordersTarget)
	if err != nil || !restored.Managed || restored.Instances != 2 || restored.Image != "registry.example/postgresql:18.1" {
		t.Fatalf("restored = %+v, err = %v", restored, err)
	}
	if inventory, err = manager.List(ctx, "porto-dev"); err != nil || len(inventory.Clusters) != 1 || len(inventory.Retained) != 0 {
		t.Fatalf("inventory = %+v, err = %v", inventory, err)
	}
	requireCode(t, manager.Erase(ctx, ordersTarget), http.StatusConflict)
}

func TestInterruptedDeletionLosesNothingAndCanBeRepeated(t *testing.T) {
	ctx := context.Background()
	manager, c := testManager(t, append(operator("porto", "1.31.0", true), ordersCluster(), ordersVolume("orders-1", "ready"))...)
	fail := true
	failing := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, claim := object.(*corev1.PersistentVolumeClaim); claim && fail {
				return errors.New("synthetic interruption")
			}
			return c.Patch(ctx, object, patch, opts...)
		},
	})
	manager.connect = func(string) (client.Client, error) { return failing, nil }
	requireCode(t, manager.Delete(ctx, ordersTarget, false), http.StatusServiceUnavailable)
	object := newCluster(ordersTarget)
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil || len(object.GetFinalizers()) != 1 {
		t.Fatalf("the cluster is not held: finalizers = %v, err = %v", object.GetFinalizers(), err)
	}
	fail = false
	if err := manager.Delete(ctx, ordersTarget, false); err != nil {
		t.Fatal(err)
	}
	if inventory, err := manager.List(ctx, "porto-dev"); err != nil || len(inventory.Retained) != 1 {
		t.Fatalf("inventory = %+v, err = %v", inventory, err)
	}
}

func TestKeepingDataNeedsInitializedVolumes(t *testing.T) {
	ctx := context.Background()
	manager, _ := testManager(t, append(operator("porto", "1.31.0", true), ordersCluster(), ordersVolume("orders-1", "initializing"))...)
	requireCode(t, manager.Delete(ctx, ordersTarget, false), http.StatusConflict)
	if err := manager.Delete(ctx, ordersTarget, true); err != nil {
		t.Fatal(err)
	}
}

func TestEraseRemovesOnlyKeptVolumes(t *testing.T) {
	ctx := context.Background()
	foreign := ordersVolume("legacy-1", "ready")
	foreign.OwnerReferences, foreign.Labels[clusterLabel] = nil, "legacy"
	manager, c := testManager(t, append(operator("porto", "1.31.0", true), ordersCluster(), ordersVolume("orders-1", "ready"), foreign)...)
	if err := manager.Delete(ctx, ordersTarget, false); err != nil {
		t.Fatal(err)
	}
	requireCode(t, manager.Erase(ctx, Target{"porto-dev", "shop", "legacy"}), http.StatusNotFound)
	volume(t, c, "legacy-1")
	if err := manager.Erase(ctx, ordersTarget); err != nil {
		t.Fatal(err)
	}
	_, err := manager.Restore(ctx, ordersTarget)
	requireCode(t, err, http.StatusNotFound)
}

func TestRestoreWaitsForTheOldInstances(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orders-1", Namespace: "shop", Labels: map[string]string{clusterLabel: "orders"}}}
	manager, c := testManager(t, append(operator("porto", "1.31.0", true), ordersCluster(), ordersVolume("orders-1", "ready"), pod)...)
	if err := manager.Delete(ctx, ordersTarget, false); err != nil {
		t.Fatal(err)
	}
	_, err := manager.Restore(ctx, ordersTarget)
	requireCode(t, err, http.StatusConflict)
	if err := c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Restore(ctx, ordersTarget); err != nil {
		t.Fatal(err)
	}
}

func TestCreateWaitsUntilErasedVolumesAreGone(t *testing.T) {
	ctx := context.Background()
	erased := ordersVolume("orders-1", "ready")
	// Kubernetes holds the volume until the pod that used it is gone.
	erased.Finalizers = []string{"kubernetes.io/pvc-protection"}
	manager, c := testManager(t, append(operator("porto", "1.31.0", true), ordersCluster(), erased)...)
	if err := manager.Delete(ctx, ordersTarget, false); err != nil {
		t.Fatal(err)
	}
	if err := manager.Erase(ctx, ordersTarget); err != nil {
		t.Fatal(err)
	}
	request := CreateRequest{Context: "porto-dev", Namespace: "shop", Name: "orders"}
	_, err := manager.Create(ctx, request)
	requireCode(t, err, http.StatusConflict)
	claim := volume(t, c, "orders-1")
	claim.Finalizers = nil
	if err := c.Update(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Create(ctx, request); err != nil {
		t.Fatal(err)
	}
}
