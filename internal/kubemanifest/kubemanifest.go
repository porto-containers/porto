// Package kubemanifest installs pinned upstream release manifests into a
// cluster without ever taking over an installation Porto does not own.
package kubemanifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	maximumBytes = 32 << 20
	ownerValue   = "porto"
)

// Installer applies manifests labelled with OwnerLabel=porto as FieldOwner.
type Installer struct {
	OwnerLabel string
	FieldOwner string
}

// Download fetches a pinned release. A non-empty digest must match the body.
func Download(ctx context.Context, url, digest string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := (&http.Client{Timeout: 2 * time.Minute}).Do(request)
	if err != nil {
		return nil, fmt.Errorf("download pinned release manifest: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download pinned release manifest: HTTP %s", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download pinned release manifest: %w", err)
	}
	if len(data) > maximumBytes {
		return nil, errors.New("release manifest exceeds 32 MiB")
	}
	if digest != "" {
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != digest {
			return nil, errors.New("release manifest does not match its pinned SHA-256 digest")
		}
	}
	return data, nil
}

func (i Installer) decode(data []byte) ([]*unstructured.Unstructured, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var objects []*unstructured.Unstructured
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(&object.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode release manifest: %w", err)
		}
		if object.GetKind() == "" {
			continue
		}
		labels := object.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[i.OwnerLabel] = ownerValue
		object.SetLabels(labels)
		objects = append(objects, object)
	}
	if len(objects) == 0 {
		return nil, errors.New("empty release manifest")
	}
	return objects, nil
}

// Owned reports whether Porto installed the object.
func (i Installer) Owned(object client.Object) bool {
	return object.GetLabels()[i.OwnerLabel] == ownerValue
}

// CheckOwned fails when the object already exists without Porto's owner label.
func (i Installer) CheckOwned(ctx context.Context, c client.Client, object *unstructured.Unstructured) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(object.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(object), existing); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !i.Owned(existing) {
		return fmt.Errorf("refusing to take ownership of foreign %s %s/%s; remove or manage that installation separately", object.GetKind(), object.GetNamespace(), object.GetName())
	}
	return nil
}

// Install refuses foreign objects before modifying any part of the release.
func (i Installer) Install(ctx context.Context, c client.Client, data []byte) error {
	objects, err := i.decode(data)
	if err != nil {
		return err
	}
	for _, object := range objects {
		if err := i.CheckOwned(ctx, c, object); err != nil {
			return err
		}
	}
	for _, object := range objects {
		if err := c.Patch(ctx, object, client.Apply, client.FieldOwner(i.FieldOwner)); err != nil {
			return fmt.Errorf("install %s %s: %w", object.GetKind(), object.GetName(), err)
		}
		if object.GetKind() == "CustomResourceDefinition" {
			if err := WaitCRD(ctx, c, object.GetName()); err != nil {
				return err
			}
		}
	}
	return nil
}

// WaitCRD waits for a CustomResourceDefinition to be served.
func WaitCRD(ctx context.Context, c client.Client, name string) error {
	return wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := c.Get(ctx, types.NamespacedName{Name: name}, &crd); err != nil {
			if apierrors.IsNotFound(err) {
				return false, fmt.Errorf("CRD %s is not installed: %w", name, err)
			}
			return false, err
		}
		for _, condition := range crd.Status.Conditions {
			if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
				return true, nil
			}
			if condition.Type == apiextensionsv1.NamesAccepted && condition.Status == apiextensionsv1.ConditionFalse {
				return false, fmt.Errorf("CRD %s rejected: %s", name, condition.Message)
			}
		}
		return false, nil
	})
}
