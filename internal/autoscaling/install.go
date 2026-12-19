package autoscaling

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/porto-containers/porto/internal/kubemanifest"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/karpenter/pkg/apis"
)

const kedaManifestURL = "https://github.com/kedacore/keda/releases/download/v" + KEDAVersion + "/keda-" + KEDAVersion + ".yaml"

var installer = kubemanifest.Installer{OwnerLabel: ownerLabel, FieldOwner: "porto-autoscaling"}

func downloadManifest(ctx context.Context, url string) ([]byte, error) {
	return kubemanifest.Download(ctx, url, "")
}

func installKarpenter(ctx context.Context, c client.Client) error {
	for _, data := range [][]byte{apis.NodePoolCRD, apis.NodeClaimCRD, []byte(nodeClassCRD)} {
		if err := installer.Install(ctx, c, data); err != nil {
			return err
		}
	}
	return nil
}

func kedaReady(ctx context.Context, c client.Client) error {
	for _, name := range []string{"scaledobjects.keda.sh", "scaledjobs.keda.sh", "triggerauthentications.keda.sh", "clustertriggerauthentications.keda.sh"} {
		if err := kubemanifest.WaitCRD(ctx, c, name); err != nil {
			return fmt.Errorf("KEDA CRD readiness %s: %w", name, err)
		}
	}
	for _, name := range kedaDeploymentNames {
		if err := wait.PollUntilContextTimeout(ctx, time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			var deployment appsv1.Deployment
			if err := c.Get(ctx, types.NamespacedName{Namespace: "keda", Name: name}, &deployment); err != nil {
				return false, err
			}
			if deployment.Labels[ownerLabel] != "porto" {
				return false, fmt.Errorf("KEDA deployment %s is not managed by Porto", name)
			}
			for _, condition := range deployment.Status.Conditions {
				if condition.Type == appsv1.DeploymentProgressing && condition.Reason == "ProgressDeadlineExceeded" {
					return false, fmt.Errorf("KEDA deployment %s failed rollout: %s", name, condition.Message)
				}
			}
			desired := int32(1)
			if deployment.Spec.Replicas != nil {
				desired = *deployment.Spec.Replicas
			}
			return desired > 0 && deployment.Status.ObservedGeneration >= deployment.Generation &&
				deployment.Status.UpdatedReplicas == desired && deployment.Status.AvailableReplicas == desired, nil
		}); err != nil {
			return fmt.Errorf("KEDA %s is not ready: %w", name, err)
		}
	}
	return nil
}

func disableKEDA(ctx context.Context, c client.Client) error {
	// Keep CRDs, objects, RBAC, webhooks and controller installation intact.
	// Turning off workload scaling only scales owned controllers to zero, and
	// is refused while any ScaledObjects/ScaledJobs would lose their controller.
	for _, kind := range []string{"ScaledObjectList", "ScaledJobList"} {
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion("keda.sh/v1alpha1")
		list.SetKind(kind)
		if err := c.List(ctx, list); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("check existing KEDA resources before disabling: %w", err)
		}
		if len(list.Items) != 0 {
			return errors.New("KEDA cannot be disabled while ScaledObjects or ScaledJobs exist; delete them explicitly or keep KEDA enabled (no workloads were removed)")
		}
	}
	// Retain admission and metrics services so their registered APIService and
	// webhook configurations remain reachable.
	var deployment appsv1.Deployment
	err := c.Get(ctx, types.NamespacedName{Namespace: "keda", Name: "keda-operator"}, &deployment)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if deployment.Labels[ownerLabel] != "porto" {
		return errors.New("refusing to disable a foreign KEDA installation")
	}
	stored := deployment.DeepCopy()
	zero := int32(0)
	deployment.Spec.Replicas = &zero
	return c.Patch(ctx, &deployment, client.MergeFrom(stored))
}
