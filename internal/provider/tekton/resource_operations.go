package tekton

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// ResourceOperations provides CRUD operations for Tekton resources
type ResourceOperations struct {
	client dynamic.Interface
}

// NewResourceOperations creates a new ResourceOperations instance
func NewResourceOperations(client dynamic.Interface) *ResourceOperations {
	return &ResourceOperations{client: client}
}

// CreateResource creates a Kubernetes resource. If the object already exists
// (AlreadyExists error), it adopts the existing cluster object by updating it
// in-place with the new spec. This handles two cases safely:
//
//  1. A prior apply's rollback failed, leaving an orphaned object in cluster.
//  2. The deterministic-hash name collides — a collision IS the same logical
//     resource, so updating it is correct.
//
// Combined with idempotent DeleteResource, this means apply retries are fully
// safe and will never get stuck on stale cluster objects.
func (r *ResourceOperations) CreateResource(ctx context.Context, obj *unstructured.Unstructured, group, version, resource string) error {
	gvr := k8sschema.GroupVersionResource{
		Group:    group,
		Version:  version,
		Resource: resource,
	}
	namespace := obj.GetNamespace()
	_, err := r.client.Resource(gvr).Namespace(namespace).Create(ctx, obj, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !k8serrors.IsAlreadyExists(err) {
		return err
	}
	// Adopt: a prior attempt's rollback may have failed, or the deterministic-
	// hash name collided. Update in place to bring the existing object to the
	// desired spec.
	current, getErr := r.client.Resource(gvr).Namespace(namespace).Get(ctx, obj.GetName(), metav1.GetOptions{})
	if getErr != nil {
		return getErr
	}
	obj.SetResourceVersion(current.GetResourceVersion())
	_, err = r.client.Resource(gvr).Namespace(namespace).Update(ctx, obj, metav1.UpdateOptions{})
	return err
}

// UpdateResource updates a Kubernetes resource
func (r *ResourceOperations) UpdateResource(ctx context.Context, obj *unstructured.Unstructured, group, version, resource string) error {
	gvr := k8sschema.GroupVersionResource{
		Group:    group,
		Version:  version,
		Resource: resource,
	}

	// Extract namespace and name from metadata
	namespace, name, err := ExtractMetadata(obj)
	if err != nil {
		return err
	}

	// Get current resource to preserve resourceVersion
	current, err := r.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get current resource %s/%s: %w", namespace, name, err)
	}

	// Preserve resourceVersion for optimistic locking
	obj.SetResourceVersion(current.GetResourceVersion())

	_, err = r.client.Resource(gvr).Namespace(namespace).Update(ctx, obj, metav1.UpdateOptions{})
	return err
}

// DeleteResource deletes a Kubernetes resource. The operation is idempotent:
// a NotFound error from the API is treated as a no-op and nil is returned.
func (r *ResourceOperations) DeleteResource(ctx context.Context, namespace, name, group, version, resource string) error {
	gvr := k8sschema.GroupVersionResource{
		Group:    group,
		Version:  version,
		Resource: resource,
	}

	err := r.client.Resource(gvr).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && k8serrors.IsNotFound(err) {
		return nil
	}
	return err
}

// GetResource retrieves a Kubernetes resource
func (r *ResourceOperations) GetResource(ctx context.Context, namespace, name, group, version, resource string) (*unstructured.Unstructured, error) {
	gvr := k8sschema.GroupVersionResource{
		Group:    group,
		Version:  version,
		Resource: resource,
	}

	return r.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
}

// ClaimOutcome is the result of CreateOrAdopt.
type ClaimOutcome int

const (
	// ClaimCreated means the object did not exist and was created.
	ClaimCreated ClaimOutcome = iota
	// ClaimAdopted means an object of that name already existed, belonged to
	// the caller, and was updated in place to the desired spec.
	ClaimAdopted
	// ClaimTaken means an object of that name already exists and belongs to
	// something else. It was not modified.
	ClaimTaken
)

// AdoptExisting updates obj in place when an object of its name already exists
// and owns accepts it. It never creates: false with no error means there was
// nothing to adopt, either because no object holds the name or because owns
// rejected the one that does (which is left untouched).
func (r *ResourceOperations) AdoptExisting(
	ctx context.Context, obj *unstructured.Unstructured, gvr k8sschema.GroupVersionResource,
	owns func(existing *unstructured.Unstructured) bool,
) (bool, error) {
	namespace, name := obj.GetNamespace(), obj.GetName()
	client := r.client.Resource(gvr).Namespace(namespace)

	current, err := client.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("could not read existing %s %s/%s: %w", gvr.Resource, namespace, name, err)
	}
	if !owns(current) {
		return false, nil
	}
	obj.SetResourceVersion(current.GetResourceVersion())
	if _, err := client.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		return false, fmt.Errorf("could not adopt existing %s %s/%s: %w", gvr.Resource, namespace, name, err)
	}
	return true, nil
}

// CreateOrAdopt creates obj, and on AlreadyExists decides with owns whether the
// existing object is the caller's own -- left behind by an earlier apply whose
// state was never saved, say. Its own is updated in place (ClaimAdopted), so
// apply retries stay safe; anyone else's is left untouched (ClaimTaken) and the
// caller picks another name.
//
// Unlike CreateResource, which adopts unconditionally and so silently
// overwrites whatever happens to hold the name, this never writes to an object
// owns rejects.
func (r *ResourceOperations) CreateOrAdopt(
	ctx context.Context, obj *unstructured.Unstructured, gvr k8sschema.GroupVersionResource,
	owns func(existing *unstructured.Unstructured) bool,
) (ClaimOutcome, error) {
	namespace, name := obj.GetNamespace(), obj.GetName()
	client := r.client.Resource(gvr).Namespace(namespace)

	// Bounded: the object can be deleted between a failed Create and the Get,
	// in which case the name is free again and Create is retried.
	const attempts = 3
	for i := 0; i < attempts; i++ {
		_, err := client.Create(ctx, obj, metav1.CreateOptions{})
		if err == nil {
			return ClaimCreated, nil
		}
		if !k8serrors.IsAlreadyExists(err) {
			return ClaimTaken, err
		}

		current, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return ClaimTaken, fmt.Errorf("could not read existing %s %s/%s: %w", gvr.Resource, namespace, name, err)
		}
		if !owns(current) {
			return ClaimTaken, nil
		}

		obj.SetResourceVersion(current.GetResourceVersion())
		if _, err := client.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
			return ClaimTaken, fmt.Errorf("could not adopt existing %s %s/%s: %w", gvr.Resource, namespace, name, err)
		}
		return ClaimAdopted, nil
	}
	return ClaimTaken, fmt.Errorf("%s %s/%s kept disappearing between create and read; retry the apply", gvr.Resource, namespace, name)
}
