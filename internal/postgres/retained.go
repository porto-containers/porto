package postgres

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/porto-containers/porto/internal/kubeadmin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// CloudNativePG adopts volumes that carry its cluster label and serial but no
// owner when a cluster with the same name is created. Keeping data means
// removing the owner before Kubernetes garbage collection sees the deletion.
const (
	clusterLabel       = "cnpg.io/cluster"
	serialAnnotation   = "cnpg.io/nodeSerial"
	statusAnnotation   = "cnpg.io/pvcStatus"
	retainedAnnotation = "databases.porto.dev/retained-cluster"
	keepDataFinalizer  = "databases.porto.dev/keep-data"
	detachTimeout      = 30 * time.Second
)

// retainedCluster is stored on every kept volume, so a restore does not depend
// on anything outside the Kubernetes cluster.
type retainedCluster struct {
	DeletedAt string         `json:"deletedAt"`
	Spec      map[string]any `json:"spec"`
}

func clusterVolumes(ctx context.Context, c client.Client, target Target) ([]corev1.PersistentVolumeClaim, error) {
	var list corev1.PersistentVolumeClaimList
	err := c.List(ctx, &list, client.InNamespace(target.Namespace), client.MatchingLabels{clusterLabel: target.Name})
	return list.Items, err
}

func adoptable(claim corev1.PersistentVolumeClaim) bool {
	return len(claim.OwnerReferences) == 0 && claim.DeletionTimestamp == nil && claim.Annotations[serialAnnotation] != ""
}

// settled refuses a name whose previous cluster is still being removed. CloudNativePG
// would count a volume that is about to disappear and leave the new cluster unrecoverable.
func settled(ctx context.Context, c client.Client, target Target) error {
	object := newCluster(target)
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err == nil && object.GetDeletionTimestamp() == nil {
		return conflict("PostgreSQL cluster %s/%s already exists.", target.Namespace, target.Name)
	} else if client.IgnoreNotFound(err) != nil {
		return kubeadmin.APIError(err)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(target.Namespace), client.MatchingLabels{clusterLabel: target.Name}); err != nil {
		return kubeadmin.APIError(err)
	}
	volumes, err := clusterVolumes(ctx, c, target)
	if err != nil {
		return kubeadmin.APIError(err)
	}
	leaving := slices.ContainsFunc(volumes, func(claim corev1.PersistentVolumeClaim) bool { return claim.DeletionTimestamp != nil })
	if len(pods.Items) > 0 || leaving {
		return conflict("The previous PostgreSQL cluster %s/%s is still being removed. Try again in a moment.", target.Namespace, target.Name)
	}
	return nil
}

// Delete removes the cluster. Its volumes are kept for Restore unless eraseData
// is set, in which case Kubernetes removes them through owner references.
func (m *Manager) Delete(ctx context.Context, target Target, eraseData bool) error {
	c, object, err := m.owned(ctx, target)
	if err != nil {
		return err
	}
	uid := object.GetUID()
	if eraseData {
		if err := setFinalizer(ctx, c, object, false); err != nil {
			return kubeadmin.APIError(err)
		}
		return kubeadmin.APIError(client.IgnoreNotFound(c.Delete(ctx, object, client.Preconditions{UID: &uid})))
	}
	if object.GetDeletionTimestamp() == nil {
		volumes, err := clusterVolumes(ctx, c, target)
		if err != nil {
			return kubeadmin.APIError(err)
		}
		if !slices.ContainsFunc(volumes, holdsData) {
			return conflict("PostgreSQL cluster %s/%s has no initialized data to keep. Delete it together with its data instead.", target.Namespace, target.Name)
		}
		if err := setFinalizer(ctx, c, object, true); err != nil {
			return kubeadmin.APIError(err)
		}
		if err := c.Delete(ctx, object, client.Preconditions{UID: &uid}); err != nil {
			return kubeadmin.APIError(err)
		}
	} else if !controllerutil.ContainsFinalizer(object, keepDataFinalizer) {
		return conflict("PostgreSQL cluster %s/%s is already being deleted together with its data.", target.Namespace, target.Name)
	}
	// CloudNativePG ignores a cluster that is being deleted, and the finalizer
	// holds back garbage collection, so an interruption here loses nothing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachTimeout)
	defer cancel()
	if err := m.detach(ctx, c, target); err != nil {
		return &kubeadmin.Error{Code: http.StatusServiceUnavailable, Message: fmt.Sprintf("Keeping the data of %s/%s was interrupted: %v. Nothing was erased; repeat the deletion to finish it.", target.Namespace, target.Name, kubeadmin.APIError(err))}
	}
	return nil
}

func holdsData(claim corev1.PersistentVolumeClaim) bool {
	return claim.Annotations[statusAnnotation] == "ready" && claim.Annotations[serialAnnotation] != ""
}

func setFinalizer(ctx context.Context, c client.Client, object *unstructured.Unstructured, present bool) error {
	stored := object.DeepCopy()
	changed := false
	if present {
		changed = controllerutil.AddFinalizer(object, keepDataFinalizer)
	} else {
		changed = controllerutil.RemoveFinalizer(object, keepDataFinalizer)
	}
	if !changed {
		return nil
	}
	return c.Patch(ctx, object, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{}))
}

func (m *Manager) detach(ctx context.Context, c client.Client, target Target) error {
	object := newCluster(target)
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
		return err
	}
	spec, _, err := unstructured.NestedMap(object.Object, "spec")
	if err != nil {
		return err
	}
	// The operator's default image can move to another major version, which
	// could not open these volumes.
	if _, catalog := spec["imageCatalogRef"]; !catalog {
		if image, _, _ := unstructured.NestedString(object.Object, "status", "image"); image != "" {
			spec["imageName"] = image
		}
	}
	manifest, err := json.Marshal(retainedCluster{DeletedAt: object.GetDeletionTimestamp().UTC().Format(time.RFC3339), Spec: spec})
	if err != nil {
		return err
	}
	volumes, err := clusterVolumes(ctx, c, target)
	if err != nil {
		return err
	}
	for i := range volumes {
		claim := &volumes[i]
		if !holdsData(*claim) {
			continue
		}
		stored := claim.DeepCopy()
		claim.OwnerReferences = slices.DeleteFunc(claim.OwnerReferences, func(reference metav1.OwnerReference) bool {
			return reference.UID == object.GetUID()
		})
		claim.Labels[ownerLabel] = "porto"
		claim.Annotations[retainedAnnotation] = string(manifest)
		if err := c.Patch(ctx, claim, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return client.IgnoreNotFound(setFinalizer(ctx, c, object, false))
}

// retained lists data kept from deleted clusters. A cluster that still exists
// hides its volumes, including while a deletion is being finished.
func retained(ctx context.Context, c client.Client, clusters []Cluster) ([]Retained, error) {
	var list corev1.PersistentVolumeClaimList
	if err := c.List(ctx, &list, client.MatchingLabels{ownerLabel: "porto"}, client.HasLabels{clusterLabel}); err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, cluster := range clusters {
		live[cluster.Namespace+"/"+cluster.Name] = true
	}
	index := map[string]int{}
	result := []Retained{}
	for _, claim := range list.Items {
		name := claim.Labels[clusterLabel]
		key := claim.Namespace + "/" + name
		var kept retainedCluster
		if live[key] || !adoptable(claim) || json.Unmarshal([]byte(claim.Annotations[retainedAnnotation]), &kept) != nil {
			continue
		}
		position, found := index[key]
		if !found {
			position = len(result)
			index[key] = position
			entry := Retained{Name: name, Namespace: claim.Namespace, DeletedAt: kept.DeletedAt, Volumes: []string{}}
			entry.Image, _, _ = unstructured.NestedString(kept.Spec, "imageName")
			entry.Database, _, _ = unstructured.NestedString(kept.Spec, "bootstrap", "initdb", "database")
			entry.Storage, _, _ = unstructured.NestedString(kept.Spec, "storage", "size")
			result = append(result, entry)
		}
		result[position].Volumes = append(result[position].Volumes, claim.Name)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Namespace+"/"+result[i].Name < result[j].Namespace+"/"+result[j].Name
	})
	return result, nil
}

// kept returns the volumes of one deleted cluster and the definition to restore.
func (m *Manager) kept(ctx context.Context, target Target) (client.Client, []corev1.PersistentVolumeClaim, retainedCluster, error) {
	var definition retainedCluster
	if err := target.validate(); err != nil {
		return nil, nil, definition, err
	}
	c, err := m.connect(target.Context)
	if err != nil {
		return nil, nil, definition, kubeadmin.APIError(err)
	}
	object := newCluster(target)
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err == nil {
		return nil, nil, definition, conflict("PostgreSQL cluster %s/%s exists, so its volumes are in use.", target.Namespace, target.Name)
	} else if !apierrors.IsNotFound(err) {
		return nil, nil, definition, kubeadmin.APIError(err)
	}
	volumes, err := clusterVolumes(ctx, c, target)
	if err != nil {
		return nil, nil, definition, kubeadmin.APIError(err)
	}
	volumes = slices.DeleteFunc(volumes, func(claim corev1.PersistentVolumeClaim) bool {
		return !adoptable(claim) || claim.Labels[ownerLabel] != "porto" || claim.Annotations[retainedAnnotation] == ""
	})
	if len(volumes) == 0 {
		return nil, nil, definition, &kubeadmin.Error{Code: http.StatusNotFound, Message: fmt.Sprintf("Porto kept no PostgreSQL data for %s/%s.", target.Namespace, target.Name)}
	}
	return c, volumes, definition, json.Unmarshal([]byte(volumes[0].Annotations[retainedAnnotation]), &definition)
}

// Restore recreates a deleted cluster under its old name on the volumes it left.
func (m *Manager) Restore(ctx context.Context, target Target) (Cluster, error) {
	c, _, definition, err := m.kept(ctx, target)
	if err != nil {
		return Cluster{}, err
	}
	status, _, err := operatorStatus(ctx, c)
	if err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	if !status.Ready {
		return Cluster{}, conflict("A ready CloudNativePG operator is required first. %s", status.Message)
	}
	if err := settled(ctx, c, target); err != nil {
		return Cluster{}, err
	}
	object := newCluster(target)
	object.SetLabels(map[string]string{ownerLabel: "porto"})
	object.Object["spec"] = definition.Spec
	if err := c.Create(ctx, object); err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	return summarize(*object), nil
}

// Erase permanently removes the volumes kept from a deleted cluster.
func (m *Manager) Erase(ctx context.Context, target Target) error {
	c, volumes, _, err := m.kept(ctx, target)
	if err != nil {
		return err
	}
	for i := range volumes {
		// The resource version stops a concurrent restore from losing its data.
		claim := &volumes[i]
		if err := c.Delete(ctx, claim, client.Preconditions{UID: &claim.UID, ResourceVersion: &claim.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return kubeadmin.APIError(err)
		}
	}
	return nil
}
