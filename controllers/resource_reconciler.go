/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	"github.com/Azure/azure-service-operator/v2/pkg/genruntime/conditions"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/mutators"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

const (
	ownedKindsAnnotation = "sigs.k8s.io/cluster-api-provider-azure-owned-aso-kinds"
	ownedKindsSep        = ";"

	// resourceFieldManager is the field manager CAPZ applies the desired ASO resources with.
	resourceFieldManager = "capz-manager"
	// pauseFieldManager is the field manager CAPZ applies only the ASO skip reconcile policy with while the owner is
	// paused. Keeping it separate from resourceFieldManager leaves the ownership of the resources' other fields
	// unchanged, and lets the next reconciliation remove the annotation by clearing this field manager.
	pauseFieldManager = "capz-manager-pause"
)

// ResourceReconciler reconciles a set of arbitrary ASO resources.
type ResourceReconciler struct {
	client.Client
	resources []*unstructured.Unstructured
	owner     resourceStatusObject
	watcher   watcher

	// legacyPauseRemovable are the resources, by resourceKey, whose skip reconcile policy owned by resourceFieldManager
	// can only come from a pause by an earlier CAPZ version: Delete records the desired resources that don't set the
	// reconcile policy before it drops them. Nil outside of Delete, so pruning a resource keeps the policy.
	legacyPauseRemovable sets.Set[string]
}

// NewResourceReconciler returns a ResourceReconciler that manages the given ASO resources on behalf of owner and
// watches them with watcher.
func NewResourceReconciler(c client.Client, resources []*unstructured.Unstructured, owner resourceStatusObject, w watcher) *ResourceReconciler {
	return &ResourceReconciler{
		Client:    c,
		resources: resources,
		owner:     owner,
		watcher:   w,
	}
}

type watcher interface {
	Watch(log logr.Logger, obj client.Object, handler handler.EventHandler, p ...predicate.Predicate) error
}

type resourceStatusObject interface {
	client.Object
	SetResourceStatuses([]infrav1.ResourceStatus)
}

// Reconcile creates or updates the specified resources.
func (r *ResourceReconciler) Reconcile(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.Reconcile")
	defer done()
	log.V(4).Info("reconciling resources")
	return r.reconcile(ctx)
}

// DesiredResourcesForDelete returns the desired resources from an owner's spec.resources for a
// ResourceReconciler that deletes the owner's resources, so it keeps the reconcile policies the user set. Deletion
// doesn't depend on them, so a spec that can't be parsed is logged and treated as unknown, which keeps every skip
// reconcile policy.
func DesiredResourcesForDelete(ctx context.Context, resources []runtime.RawExtension) []*unstructured.Unstructured {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.DesiredResourcesForDelete")
	defer done()
	desired, err := mutators.ToUnstructured(ctx, resources)
	if err != nil {
		log.Error(err, "failed to parse spec.resources, keeping every skip reconcile policy of the deleted resources")
		return nil
	}
	return desired
}

// Delete deletes all the resources owned by the owner. The resources the ResourceReconciler was created with are the
// owner's desired spec: Delete only uses them to tell a skip reconcile policy the user set from one of an earlier
// pause, see removeLegacyPausePolicy.
func (r *ResourceReconciler) Delete(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.Delete")
	defer done()
	log.V(4).Info("deleting resources")

	// Delete is a special case of a normal reconciliation which is equivalent to all resources from spec
	// being deleted.
	// A resource is removable only if no entry of the desired spec sets a reconcile policy for it: the webhooks don't
	// reject duplicate entries, and one without a policy must not remove a skip policy another entry sets.
	withPolicy := sets.New[string]()
	withoutPolicy := sets.New[string]()
	for _, spec := range r.resources {
		key := resourceKey(spec.GroupVersionKind().GroupKind(), spec.GetName())
		if _, ok := spec.GetAnnotations()[asoannotations.ReconcilePolicy]; ok {
			withPolicy.Insert(key)
		} else {
			withoutPolicy.Insert(key)
		}
	}
	r.legacyPauseRemovable = withoutPolicy.Difference(withPolicy)
	r.resources = nil
	return r.reconcile(ctx)
}

// Pause pauses reconciliation of the specified resources by applying the ASO skip reconcile policy with
// pauseFieldManager. Only resources that already exist and are controlled by the owner are updated: pausing never
// creates a resource, and doesn't change the spec or any other field of the resource.
func (r *ResourceReconciler) Pause(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.Pause")
	defer done()
	log.V(4).Info("pausing resources")

	err := mutators.Pause(ctx, r.resources)
	if err != nil {
		if errors.As(err, &mutators.Incompatible{}) {
			err = reconcile.TerminalError(err)
		}
		return err
	}

	for _, spec := range r.resources {
		spec.SetNamespace(r.owner.GetNamespace())
		gvk := spec.GroupVersionKind()
		log := log.WithValues("resource", klog.KObj(spec), "resourceVersion", gvk.GroupVersion(), "resourceKind", gvk.Kind)

		existing := &metav1.PartialObjectMetadata{}
		existing.SetGroupVersionKind(gvk)
		err := r.Get(ctx, client.ObjectKeyFromObject(spec), existing)
		if apierrors.IsNotFound(err) {
			log.V(4).Info("resource does not exist, nothing to pause")
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to get resource: %w", err)
		}
		if controller := metav1.GetControllerOfNoCopy(existing); controller == nil || controller.UID != r.owner.GetUID() {
			log.V(4).Info("resource is not controlled by this owner, not pausing it")
			continue
		}
		if policy, ok := existing.GetAnnotations()[asoannotations.ReconcilePolicy]; ok && policy != string(asoannotations.ReconcilePolicySkip) {
			return reconcile.TerminalError(conflictingPolicyError(existing, policy))
		}

		log.V(4).Info("pausing resource")
		if err := r.applyPausePolicy(ctx, existing, true); err != nil {
			return fmt.Errorf("failed to pause resource: %w", err)
		}
	}

	return nil
}

// applyPausePolicy applies, with pauseFieldManager, the ASO skip reconcile policy to the live resource when pause is
// true, or nothing when it's false, which removes the annotation this field manager applied before. The apply
// carries the live UID as a precondition, so it never creates a resource that was deleted in the meantime, nor
// changes one that was recreated: those are skipped.
func (r *ResourceReconciler) applyPausePolicy(ctx context.Context, live *metav1.PartialObjectMetadata, pause bool) error {
	err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(pausePolicy(live, pause)), client.FieldOwner(pauseFieldManager))
	if err == nil {
		return nil
	}
	current := &metav1.PartialObjectMetadata{}
	current.SetGroupVersionKind(live.GroupVersionKind())
	getErr := r.Get(ctx, client.ObjectKeyFromObject(live), current)
	if apierrors.IsNotFound(getErr) || (getErr == nil && current.GetUID() != live.GetUID()) {
		return nil
	}
	if pause && apierrors.IsConflict(err) && getErr == nil {
		// Another field manager set a different reconcile policy between the Get and the Apply. CAPZ doesn't take the
		// annotation over: it reports the conflict, as mutators.Pause does for a policy in the desired spec.
		if policy, ok := current.GetAnnotations()[asoannotations.ReconcilePolicy]; ok && policy != string(asoannotations.ReconcilePolicySkip) {
			return reconcile.TerminalError(conflictingPolicyError(current, policy))
		}
	}
	return err
}

// conflictingPolicyError reports a resource that can't be paused because something other than CAPZ set a different
// ASO reconcile policy on it.
func conflictingPolicyError(obj *metav1.PartialObjectMetadata, policy string) error {
	return fmt.Errorf("can't pause %s %s/%s: its %s annotation is %q, set outside of CAPZ; remove it or set it to %q",
		obj.GroupVersionKind().Kind, obj.GetNamespace(), obj.GetName(), asoannotations.ReconcilePolicy, policy, asoannotations.ReconcilePolicySkip)
}

// pausePolicy returns the apply configuration of pauseFieldManager for the live resource: its identity, its UID as a
// precondition, and the ASO skip reconcile policy when pause is true.
func pausePolicy(live *metav1.PartialObjectMetadata, pause bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(live.GroupVersionKind())
	u.SetName(live.GetName())
	u.SetNamespace(live.GetNamespace())
	u.SetUID(live.GetUID())
	if pause {
		u.SetAnnotations(map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)})
	}
	return u
}

// isPausedByCAPZ reports whether pauseFieldManager owns the ASO reconcile policy annotation of the resource.
func isPausedByCAPZ(obj metav1.Object) bool {
	return ownsReconcilePolicy(obj, pauseFieldManager)
}

// ownsReconcilePolicy reports whether manager applied the ASO reconcile policy annotation of the resource. It reads
// managedFields, so it requires the manager's cache to keep them: with a cache transform such as
// cache.TransformStripManagedFields() it always returns false, and CAPZ would leave its skip policy in place on resume
// and before deletion.
func ownsReconcilePolicy(obj metav1.Object, manager string) bool {
	for _, mf := range obj.GetManagedFields() {
		if mf.Manager != manager || mf.Operation != metav1.ManagedFieldsOperationApply || mf.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Metadata struct {
				Annotations map[string]interface{} `json:"f:annotations"`
			} `json:"f:metadata"`
		}
		if err := json.Unmarshal(mf.FieldsV1.GetRawBytes(), &fields); err != nil {
			continue
		}
		if _, ok := fields.Metadata.Annotations["f:"+asoannotations.ReconcilePolicy]; ok {
			return true
		}
	}
	return false
}

// removeLegacyPausePolicy removes the ASO skip reconcile policy that CAPZ versions before pauseFieldManager applied
// with resourceFieldManager to pause a resource, so ASO deletes the Azure resource when CAPZ deletes the ASO resource.
// A skip policy the user set in the desired spec is also owned by resourceFieldManager, so the policy is only removed
// when the owner is deleted and its desired spec of the resource doesn't set it. It's kept when CAPZ can't tell who
// set it, for a resource removed from the spec or when the spec isn't known, so ASO keeps the Azure resource.
func (r *ResourceReconciler) removeLegacyPausePolicy(ctx context.Context, obj *metav1.PartialObjectMetadata) error {
	if obj.GetAnnotations()[asoannotations.ReconcilePolicy] != string(asoannotations.ReconcilePolicySkip) ||
		!ownsReconcilePolicy(obj, resourceFieldManager) ||
		!r.legacyPauseRemovable.Has(resourceKey(obj.GroupVersionKind().GroupKind(), obj.GetName())) {
		return nil
	}
	_, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.removeLegacyPausePolicy")
	defer done()
	log.V(4).Info("removing the skip reconcile policy of an earlier pause before deleting the resource", "resource", klog.KObj(obj), "resourceKind", obj.Kind)

	base := obj.DeepCopy()
	anns := obj.GetAnnotations()
	delete(anns, asoannotations.ReconcilePolicy)
	obj.SetAnnotations(anns)
	err := r.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	return client.IgnoreNotFound(err)
}

func resourceKey(gk schema.GroupKind, name string) string {
	return gk.String() + "/" + name
}

func (r *ResourceReconciler) reconcile(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.reconcile")
	defer done()

	var newResourceStatuses []infrav1.ResourceStatus

	ownedKindsValue := r.owner.GetAnnotations()[ownedKindsAnnotation]
	ownedKinds, err := parseOwnedKinds(ownedKindsValue)
	if err != nil {
		return fmt.Errorf("failed to parse %s annotation: %s", ownedKindsAnnotation, ownedKindsValue)
	}

	ownedObjs, err := r.ownedObjs(ctx, ownedKinds)
	if err != nil {
		return fmt.Errorf("failed to get owned objects: %w", err)
	}

	// Resume the resources a previous Pause skipped before applying or deleting them. This also covers deletion, so
	// ASO deletes the Azure resources of a cluster that was unpaused and deleted without a reconciliation in between.
	for _, obj := range ownedObjs {
		if !isPausedByCAPZ(obj) {
			continue
		}
		log.V(4).Info("resuming resource", "resource", klog.KObj(obj), "resourceKind", obj.Kind)
		if err := r.applyPausePolicy(ctx, obj, false); err != nil {
			return fmt.Errorf("failed to resume %s %s/%s: %w", obj.GroupVersionKind(), obj.Namespace, obj.Name, err)
		}
	}

	unrecordedTypeResources, recordedTypeResources, toBeDeletedResources := partitionResources(ownedKinds, r.resources, ownedObjs)

	// Newly-defined types in the CAPZ spec are first recorded in the annotation without performing a
	// patch that would create resources of that type. CAPZ only patches resources whose kinds have
	// already been recorded to ensure no resources are orphaned.
	for _, spec := range unrecordedTypeResources {
		newResourceStatuses = append(newResourceStatuses, infrav1.ResourceStatus{
			Resource: statusResource(spec),
			Ready:    false,
		})
	}

	for _, spec := range recordedTypeResources {
		spec.SetNamespace(r.owner.GetNamespace())

		if err := controllerutil.SetControllerReference(r.owner, spec, r.Scheme()); err != nil {
			return fmt.Errorf("failed to set owner reference: %w", err)
		}

		toWatch := meta.AsPartialObjectMetadata(spec)
		toWatch.APIVersion = spec.GetAPIVersion()
		toWatch.Kind = spec.GetKind()
		if err := r.watcher.Watch(log, toWatch, handler.EnqueueRequestForOwner(r.Client.Scheme(), r.Client.RESTMapper(), r.owner)); err != nil {
			return fmt.Errorf("failed to watch resource: %w", err)
		}

		gvk := spec.GroupVersionKind()
		log.V(4).Info("applying resource", "resource", klog.KObj(spec), "resourceVersion", gvk.GroupVersion(), "resourceKind", gvk.Kind)
		err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(spec), client.FieldOwner(resourceFieldManager), client.ForceOwnership)
		if err != nil {
			return fmt.Errorf("failed to apply resource: %w", err)
		}

		ready, err := readyStatus(ctx, spec)
		if err != nil {
			return fmt.Errorf("failed to get ready status: %w", err)
		}
		newResourceStatuses = append(newResourceStatuses, infrav1.ResourceStatus{
			Resource: statusResource(spec),
			Ready:    ready,
		})
	}

	for _, obj := range toBeDeletedResources {
		if err := r.removeLegacyPausePolicy(ctx, obj); err != nil {
			return fmt.Errorf("failed to resume %s %s/%s before deleting it: %w", obj.GroupVersionKind(), obj.Namespace, obj.Name, err)
		}
		newStatus, err := r.deleteResource(ctx, obj)
		if err != nil {
			return fmt.Errorf("failed to delete %s %s/%s: %w", obj.GroupVersionKind(), obj.Namespace, obj.Name, err)
		}
		if newStatus != nil {
			newResourceStatuses = append(newResourceStatuses, *newStatus)
		}
	}

	newOwnedKinds := []schema.GroupVersionKind{}
	for _, status := range newResourceStatuses {
		gvk := schema.GroupVersionKind{
			Group:   status.Resource.Group,
			Version: status.Resource.Version,
			Kind:    status.Resource.Kind,
		}
		if !slices.Contains(newOwnedKinds, gvk) {
			newOwnedKinds = append(newOwnedKinds, gvk)
		}
	}
	annotations := r.owner.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[ownedKindsAnnotation] = getOwnedKindsValue(newOwnedKinds)
	if annotations[ownedKindsAnnotation] == "" {
		delete(annotations, ownedKindsAnnotation)
	}
	r.owner.SetAnnotations(annotations)

	r.owner.SetResourceStatuses(newResourceStatuses)

	return nil
}

func (r *ResourceReconciler) deleteResource(ctx context.Context, resource *metav1.PartialObjectMetadata) (*infrav1.ResourceStatus, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.deleteResource")
	defer done()

	log = log.WithValues("resource", klog.KObj(resource), "resourceVersion", resource.APIVersion, "resourceKind", resource.Kind)

	log.V(4).Info("deleting resource")
	err := r.Client.Delete(ctx, resource)
	if apierrors.IsNotFound(err) {
		log.V(4).Info("resource has been deleted")
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to delete resource: %w", err)
	}

	err = r.Client.Get(ctx, client.ObjectKeyFromObject(resource), resource)
	if apierrors.IsNotFound(err) {
		log.V(4).Info("resource has been deleted")
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get resource: %w", err)
	}

	gvk := resource.GroupVersionKind()
	return &infrav1.ResourceStatus{
		Resource: infrav1.StatusResource{
			Group:   gvk.Group,
			Version: gvk.Version,
			Kind:    gvk.Kind,
			Name:    resource.Name,
		},
		Ready: false,
	}, nil
}

func (r *ResourceReconciler) ownedObjs(ctx context.Context, ownedTypes sets.Set[metav1.TypeMeta]) ([]*metav1.PartialObjectMetadata, error) {
	var ownedObjs []*metav1.PartialObjectMetadata

	for typeMeta := range ownedTypes {
		objs := &metav1.PartialObjectMetadataList{TypeMeta: typeMeta}
		err := r.List(ctx, objs, client.InNamespace(r.owner.GetNamespace()))
		if err != nil {
			return nil, fmt.Errorf("failed to list %s %s: %w", typeMeta.APIVersion, typeMeta.Kind, err)
		}

		for _, obj := range objs.Items {
			controller := metav1.GetControllerOfNoCopy(&obj)
			if controller != nil && controller.UID == r.owner.GetUID() {
				// The items of a metadata list don't necessarily carry their type.
				obj.SetGroupVersionKind(schema.FromAPIVersionAndKind(typeMeta.APIVersion, typeMeta.Kind))
				ownedObjs = append(ownedObjs, &obj)
			}
		}
	}

	return ownedObjs, nil
}

func readyStatus(ctx context.Context, u *unstructured.Unstructured) (bool, error) {
	_, log, done := tele.StartSpanWithLogger(ctx, "controllers.ResourceReconciler.readyStatus")
	defer done()

	statusConditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	for _, el := range statusConditions {
		condition, ok := el.(map[string]any)
		if !ok {
			continue
		}
		condType, found, err := unstructured.NestedString(condition, "type")
		if !found || err != nil || condType != conditions.ConditionTypeReady {
			continue
		}

		observedGen, _, err := unstructured.NestedInt64(condition, "observedGeneration")
		if err != nil {
			return false, err
		}
		if observedGen < u.GetGeneration() {
			log.V(4).Info("waiting for ASO to reconcile the resource")
			return false, nil
		}

		readyStatus, _, err := unstructured.NestedString(condition, "status")
		if err != nil {
			return false, err
		}
		return readyStatus == string(metav1.ConditionTrue), nil
	}

	// no ready condition is set
	return false, nil
}

// partitionResources splits the sets of resources in spec and the current set
// of owned, existing resources into three groups:
// - unrecordedTypeResources are of a type not yet known to this owning CAPZ resource.
// - recordedTypeResources are of a type already known to this owning CAPZ resource.
// - toBeDeletedResources exist but are not defined in spec.
func partitionResources(
	ownedKinds sets.Set[metav1.TypeMeta],
	specs []*unstructured.Unstructured,
	ownedObjs []*metav1.PartialObjectMetadata,
) (
	unrecordedTypeResources []*unstructured.Unstructured,
	recordedTypeResources []*unstructured.Unstructured,
	toBeDeletedResources []*metav1.PartialObjectMetadata,
) {
	for _, spec := range specs {
		typeMeta := metav1.TypeMeta{
			APIVersion: spec.GetAPIVersion(),
			Kind:       spec.GetKind(),
		}
		if ownedKinds.Has(typeMeta) {
			recordedTypeResources = append(recordedTypeResources, spec)
		} else {
			unrecordedTypeResources = append(unrecordedTypeResources, spec)
		}
	}

	for _, owned := range ownedObjs {
		if !slices.ContainsFunc(specs, metadataRefersToResource(owned)) {
			toBeDeletedResources = append(toBeDeletedResources, owned)
		}
	}
	return
}

func statusResource(resource *unstructured.Unstructured) infrav1.StatusResource {
	gvk := resource.GroupVersionKind()
	return infrav1.StatusResource{
		Group:   gvk.Group,
		Version: gvk.Version,
		Kind:    gvk.Kind,
		Name:    resource.GetName(),
	}
}

func metadataRefersToResource(metadata *metav1.PartialObjectMetadata) func(*unstructured.Unstructured) bool {
	return func(u *unstructured.Unstructured) bool {
		// Version is not a stable property of a particular resource. The API version of an ASO resource may
		// change in the CAPZ spec from v1 to v2 but that still represents the same underlying resource.
		return metadata.GroupVersionKind().GroupKind() == u.GroupVersionKind().GroupKind() &&
			metadata.Name == u.GetName()
	}
}

func parseOwnedKinds(value string) (sets.Set[metav1.TypeMeta], error) {
	ownedKinds := sets.Set[metav1.TypeMeta]{}
	if value == "" {
		return nil, nil
	}
	for ownedKind := range strings.SplitSeq(value, ownedKindsSep) {
		gvk, _ := schema.ParseKindArg(ownedKind)
		if gvk == nil {
			return nil, fmt.Errorf("invalid field %q: expected Kind.version.group", ownedKind)
		}
		ownedKinds.Insert(metav1.TypeMeta{
			APIVersion: gvk.GroupVersion().Identifier(),
			Kind:       gvk.Kind,
		})
	}
	return ownedKinds, nil
}

func getOwnedKindsValue(ownedKinds []schema.GroupVersionKind) string {
	fields := make([]string, 0, len(ownedKinds))
	for _, gvk := range ownedKinds {
		fields = append(fields, strings.Join([]string{gvk.Kind, gvk.Version, gvk.Group}, "."))
	}
	return strings.Join(fields, ownedKindsSep)
}
