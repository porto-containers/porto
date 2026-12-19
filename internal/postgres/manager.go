package postgres

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/porto-containers/porto/internal/kubeadmin"
	"github.com/porto-containers/porto/internal/kubemanifest"
	"github.com/porto-containers/porto/internal/operations"
	"golang.org/x/mod/semver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	clusterKind = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	installer   = kubemanifest.Installer{OwnerLabel: ownerLabel, FieldOwner: "porto-databases"}
)

type Manager struct {
	operations *operations.Manager
	connect    func(string) (client.Client, error)
	download   func(context.Context) ([]byte, error)
}

func New(configs kubeadmin.ConfigProvider, ops *operations.Manager) *Manager {
	return &Manager{
		operations: ops,
		connect: func(contextName string) (client.Client, error) {
			if strings.TrimSpace(contextName) == "" {
				return nil, invalid("Select an explicit Kubernetes context; the global default is never used.")
			}
			config, _, err := configs.AdminConfig(contextName)
			if err != nil {
				return nil, &kubeadmin.Error{Code: http.StatusServiceUnavailable, Message: "The selected managed Kubernetes identity is unavailable. Check its kubeconfig and cluster state."}
			}
			clientScheme, err := newScheme()
			if err != nil {
				return nil, err
			}
			return client.New(config, client.Options{Scheme: clientScheme})
		},
		download: func(ctx context.Context) ([]byte, error) {
			return kubemanifest.Download(ctx, operatorURL, operatorDigest)
		},
	}
}

func newScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, apiextensionsv1.AddToScheme(s)
}

func newCluster(target Target) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(clusterKind)
	object.SetNamespace(target.Namespace)
	object.SetName(target.Name)
	return object
}

func (m *Manager) List(ctx context.Context, contextName string) (Inventory, error) {
	result := Inventory{Context: contextName, Clusters: []Cluster{}, Retained: []Retained{}}
	c, err := m.connect(contextName)
	if err != nil {
		return result, kubeadmin.APIError(err)
	}
	if result.Operator, _, err = operatorStatus(ctx, c); err != nil {
		return result, kubeadmin.APIError(err)
	}
	if result.Operator.Installed {
		if result.Clusters, err = listClusters(ctx, c); err != nil {
			return result, kubeadmin.APIError(err)
		}
	}
	// Kept data outlives the operator that created it.
	if result.Retained, err = retained(ctx, c, result.Clusters); err != nil {
		return result, kubeadmin.APIError(err)
	}
	return result, nil
}

func listClusters(ctx context.Context, c client.Client) ([]Cluster, error) {
	clusters := []Cluster{}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(clusterKind.GroupVersion().WithKind("ClusterList"))
	if err := c.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) {
			return clusters, nil
		}
		return clusters, err
	}
	for _, item := range list.Items {
		clusters = append(clusters, summarize(item))
	}
	sort.Slice(clusters, func(i, j int) bool {
		a, b := clusters[i], clusters[j]
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})
	return clusters, nil
}

// operatorStatus finds CloudNativePG wherever it runs, including Helm and OLM
// installations, and returns its deployment when one is identifiable.
func operatorStatus(ctx context.Context, c client.Client) (OperatorStatus, *appsv1.Deployment, error) {
	status := OperatorStatus{AvailableVersion: OperatorVersion, Message: "CloudNativePG is not installed in this cluster."}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := c.Get(ctx, types.NamespacedName{Name: clusterCRD}, &crd); err != nil {
		return status, nil, client.IgnoreNotFound(err)
	}
	var deployments appsv1.DeploymentList
	if err := c.List(ctx, &deployments, client.MatchingLabels{"app.kubernetes.io/name": "cloudnative-pg"}); err != nil {
		return status, nil, err
	}
	if len(deployments.Items) == 0 {
		if installer.Owned(&crd) {
			status.Message = "The CloudNativePG operator deployment is missing. Install it again to resume reconciliation."
			return status, nil, nil
		}
		status.Installed, status.Ready, status.ManagedBy = true, true, ManagedByExternal
		status.Message = "Using the existing CloudNativePG API. Its operator deployment could not be identified, so its health is unknown."
		return status, nil, nil
	}
	deployment := &deployments.Items[0]
	status.Installed, status.Namespace = true, deployment.Namespace
	status.Ready = deployment.Status.ObservedGeneration >= deployment.Generation && deployment.Status.AvailableReplicas > 0
	if containers := deployment.Spec.Template.Spec.Containers; len(containers) > 0 {
		image, _, _ := strings.Cut(containers[0].Image, "@")
		if index := strings.LastIndex(image, ":"); index > strings.LastIndex(image, "/") {
			status.Version = image[index+1:]
		}
	}
	status.ManagedBy = ManagedByExternal
	status.Message = "Using the CloudNativePG operator already installed in this cluster. Porto does not change or upgrade it."
	if installer.Owned(deployment) {
		status.ManagedBy = ManagedByPorto
		status.Message = "CloudNativePG is installed and managed by Porto."
	}
	if !status.Ready {
		status.Message += " The operator is not ready yet."
	}
	return status, deployment, nil
}

// InstallOperator installs or upgrades the Porto-managed operator.
func (m *Manager) InstallOperator(ctx context.Context, contextName string) (operations.Operation, error) {
	c, err := m.connect(contextName)
	if err != nil {
		return operations.Operation{}, kubeadmin.APIError(err)
	}
	status, _, err := operatorStatus(ctx, c)
	if err != nil {
		return operations.Operation{}, kubeadmin.APIError(err)
	}
	if status.ManagedBy == ManagedByExternal {
		return operations.Operation{}, conflict("CloudNativePG is already installed by something other than Porto. Porto uses it as is; upgrade it with the tool that installed it.")
	}
	if status.Installed && semver.Compare("v"+status.Version, "v"+OperatorVersion) > 0 {
		return operations.Operation{}, conflict("CloudNativePG %s is newer than the %s release this Porto installs; it will not be downgraded.", status.Version, OperatorVersion)
	}
	return m.operations.Start(ctx, kubeadmin.ContextKey(contextName), "postgres.operator-install", func(ctx context.Context, progress func(string) error) error {
		if err := progress("downloading"); err != nil {
			return err
		}
		data, err := m.download(ctx)
		if err != nil {
			return operations.Failure(err.Error())
		}
		if err := progress("applying"); err != nil {
			return err
		}
		if err := installer.Install(ctx, c, data); err != nil {
			return operations.Partial("CloudNativePG installation stopped: " + err.Error() + ". Objects applied earlier remain; retry the installation.")
		}
		if err := progress("waiting for the operator"); err != nil {
			return err
		}
		return waitOperator(ctx, c)
	})
}

func waitOperator(ctx context.Context, c client.Client) error {
	err := wait.PollUntilContextTimeout(ctx, time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		status, deployment, err := operatorStatus(ctx, c)
		if err != nil || deployment == nil {
			return false, err
		}
		for _, condition := range deployment.Status.Conditions {
			if condition.Type == appsv1.DeploymentProgressing && condition.Reason == "ProgressDeadlineExceeded" {
				return false, errors.New(condition.Message)
			}
		}
		desired := int32(1)
		if deployment.Spec.Replicas != nil {
			desired = *deployment.Spec.Replicas
		}
		return status.Ready && deployment.Status.UpdatedReplicas >= desired, nil
	})
	if err != nil {
		return operations.Partial(fmt.Sprintf("CloudNativePG was applied but its operator did not become ready: %v", err))
	}
	return nil
}

func (m *Manager) Create(ctx context.Context, request CreateRequest) (Cluster, error) {
	request, err := request.normalize()
	if err != nil {
		return Cluster{}, err
	}
	c, err := m.connect(request.Context)
	if err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	status, _, err := operatorStatus(ctx, c)
	if err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	if !status.Ready {
		return Cluster{}, conflict("A ready CloudNativePG operator is required first. %s", status.Message)
	}
	// CloudNativePG would silently start the new cluster on this old data.
	volumes, err := clusterVolumes(ctx, c, Target{request.Context, request.Namespace, request.Name})
	if err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	if slices.ContainsFunc(volumes, adoptable) {
		return Cluster{}, conflict("Data from a deleted PostgreSQL cluster named %s is still kept in namespace %s. Restore it, erase it, or choose another name.", request.Name, request.Namespace)
	}
	if err := settled(ctx, c, Target{request.Context, request.Namespace, request.Name}); err != nil {
		return Cluster{}, err
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: request.Namespace}}
	if err := c.Create(ctx, namespace); err != nil && !apierrors.IsAlreadyExists(err) {
		// A namespaced identity may use an existing namespace without create access.
		if !apierrors.IsForbidden(err) {
			return Cluster{}, kubeadmin.APIError(err)
		}
	}
	object := newCluster(Target{request.Context, request.Namespace, request.Name})
	object.SetLabels(map[string]string{ownerLabel: "porto"})
	storage := map[string]any{"size": fmt.Sprintf("%dGi", request.StorageGiB)}
	if request.StorageClass != "" {
		storage["storageClass"] = request.StorageClass
	}
	spec := map[string]any{
		"instances": int64(request.Instances),
		"storage":   storage,
		"bootstrap": map[string]any{"initdb": map[string]any{"database": request.Database, "owner": request.Owner}},
	}
	if request.Version != 0 {
		spec["imageName"] = fmt.Sprintf("ghcr.io/cloudnative-pg/postgresql:%d-standard-trixie", request.Version)
	}
	object.Object["spec"] = spec
	if err := c.Create(ctx, object); err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	return summarize(*object), nil
}

// owned loads a cluster that Porto created; others stay with their owner.
func (m *Manager) owned(ctx context.Context, target Target) (client.Client, *unstructured.Unstructured, error) {
	if err := target.validate(); err != nil {
		return nil, nil, err
	}
	c, err := m.connect(target.Context)
	if err != nil {
		return nil, nil, kubeadmin.APIError(err)
	}
	object := newCluster(target)
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
		return nil, nil, kubeadmin.APIError(err)
	}
	if !installer.Owned(object) {
		return nil, nil, conflict("PostgreSQL cluster %s/%s was not created by Porto. Change it with the tool that owns it.", target.Namespace, target.Name)
	}
	return c, object, nil
}

// SetHibernated stops or resumes the instances and keeps their volumes.
func (m *Manager) SetHibernated(ctx context.Context, target Target, hibernated bool) (Cluster, error) {
	c, object, err := m.owned(ctx, target)
	if err != nil {
		return Cluster{}, err
	}
	stored := object.DeepCopy()
	annotations := object.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[hibernation] = "off"
	if hibernated {
		annotations[hibernation] = "on"
	}
	object.SetAnnotations(annotations)
	if err := c.Patch(ctx, object, client.MergeFrom(stored)); err != nil {
		return Cluster{}, kubeadmin.APIError(err)
	}
	return summarize(*object), nil
}

func (m *Manager) Connection(ctx context.Context, target Target, reveal bool) (Connection, error) {
	if err := target.validate(); err != nil {
		return Connection{}, err
	}
	c, err := m.connect(target.Context)
	if err != nil {
		return Connection{}, kubeadmin.APIError(err)
	}
	object := newCluster(target)
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
		return Connection{}, kubeadmin.APIError(err)
	}
	secretName, _, _ := unstructured.NestedString(object.Object, "spec", "bootstrap", "initdb", "secret", "name")
	if secretName == "" {
		secretName = target.Name + "-app"
	}
	connection := Connection{
		Host:         fmt.Sprintf("%s-rw.%s.svc", target.Name, target.Namespace),
		ReadOnlyHost: fmt.Sprintf("%s-ro.%s.svc", target.Name, target.Namespace),
		Service:      target.Name + "-rw",
		Port:         Port,
		Secret:       secretName,
	}
	connection.Database, _, _ = unstructured.NestedString(object.Object, "spec", "bootstrap", "initdb", "database")
	connection.Username, _, _ = unstructured.NestedString(object.Object, "spec", "bootstrap", "initdb", "owner")
	if !reveal {
		return connection, nil
	}
	var secret corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: secretName}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return connection, conflict("Credentials are not available yet. CloudNativePG creates them while the cluster starts.")
		}
		return connection, kubeadmin.APIError(err)
	}
	connection.Password = string(secret.Data["password"])
	if username := string(secret.Data["username"]); username != "" {
		connection.Username = username
	}
	if database := string(secret.Data["dbname"]); database != "" {
		connection.Database = database
	}
	return connection, nil
}

func summarize(object unstructured.Unstructured) Cluster {
	cluster := Cluster{
		Name: object.GetName(), Namespace: object.GetNamespace(), Managed: installer.Owned(&object),
		CreatedAt: object.GetCreationTimestamp().UTC().Format(time.RFC3339),
	}
	cluster.Instances, _, _ = unstructured.NestedInt64(object.Object, "spec", "instances")
	cluster.Storage, _, _ = unstructured.NestedString(object.Object, "spec", "storage", "size")
	cluster.ReadyInstances, _, _ = unstructured.NestedInt64(object.Object, "status", "readyInstances")
	cluster.Phase, _, _ = unstructured.NestedString(object.Object, "status", "phase")
	cluster.Primary, _, _ = unstructured.NestedString(object.Object, "status", "currentPrimary")
	cluster.Image, _, _ = unstructured.NestedString(object.Object, "status", "image")
	if cluster.Image == "" {
		cluster.Image, _, _ = unstructured.NestedString(object.Object, "spec", "imageName")
	}
	switch {
	case object.GetDeletionTimestamp() != nil:
		cluster.State = "deleting"
	case object.GetAnnotations()[hibernation] == "on":
		cluster.State = "stopping"
		if cluster.ReadyInstances == 0 {
			cluster.State = "stopped"
		}
	case cluster.Instances > 0 && cluster.ReadyInstances >= cluster.Instances:
		cluster.State = "ready"
	case cluster.ReadyInstances > 0:
		cluster.State = "degraded"
	default:
		cluster.State = "starting"
	}
	if cluster.Phase == "" {
		cluster.Phase = "Waiting for CloudNativePG"
	}
	return cluster
}
