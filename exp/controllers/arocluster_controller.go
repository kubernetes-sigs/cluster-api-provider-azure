/*
Copyright 2025 The Kubernetes Authors.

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
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infra "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/mutators"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

var (
	errInvalidControlPlaneKind = errors.New("AROCluster cannot be used without AROControlPlane")
	errUnsupportedResource     = errors.New("unsupported AROCluster resource")
)

// Reasons for the Ready condition of an AROCluster.
const (
	aroClusterReadyReason                   = "Ready"
	aroClusterInvalidResourcesReason        = "InvalidResources"
	aroClusterResourcesNotReadyReason       = "ResourcesNotReady"
	aroClusterWaitingForEndpointReason      = "WaitingForControlPlaneEndpoint"
	aroClusterWaitingForControlPlaneReason  = "WaitingForControlPlane"
	aroClusterResourcesReadyReason          = "InfrastructureReady"
	aroClusterResourcesProvisioningReason   = "ProvisioningInfrastructure"
	aroClusterDeleteRequeueAfter            = 15 * time.Second
	aroClusterResourcesReadyMessageNoneSpec = "No infrastructure resources are specified"
)

// aroClusterResourceKinds are the ASO kinds an AROCluster may manage through spec.resources.
var aroClusterResourceKinds = func() []schema.GroupKind {
	kinds := []string{
		"ResourceGroup.resources.azure.com",
		"VirtualNetwork.network.azure.com",
		"VirtualNetworksSubnet.network.azure.com",
		"NetworkSecurityGroup.network.azure.com",
		"Vault.keyvault.azure.com",
		"VaultKey.keyvault.azure.com",
		"UserAssignedIdentity.managedidentity.azure.com",
		"RoleAssignment.authorization.azure.com",
	}
	gks := make([]schema.GroupKind, 0, len(kinds))
	for _, kind := range kinds {
		gks = append(gks, schema.ParseGroupKind(kind))
	}
	return gks
}()

// resourceReconciler reconciles the ASO resources embedded in an owning CAPZ resource.
type resourceReconciler interface {
	// Reconcile reconciles resources defined by this object and updates this object's status to reflect the
	// state of the specified resources.
	Reconcile(context.Context) error

	// Pause stops ASO from continuously reconciling the specified resources.
	Pause(context.Context) error

	// Delete begins deleting the specified resources and updates the object's status to reflect the state of
	// the specified resources.
	Delete(context.Context) error
}

// AROClusterReconciler reconciles a AROCluster object.
type AROClusterReconciler struct {
	client.Client
	WatchFilterValue string

	newResourceReconciler func(*infra.AROCluster, []*unstructured.Unstructured) resourceReconciler
}

// SetupWithManager sets up the controller with the Manager.
func (r *AROClusterReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROClusterReconciler.SetupWithManager",
		tele.KVP("controller", infra.AROClusterKind),
	)
	defer done()

	c, err := ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&infra.AROCluster{}).
		WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue)).
		WithEventFilter(predicates.ResourceIsNotExternallyManaged(mgr.GetScheme(), log)).
		// Watch clusters for pause/unpause notifications
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(
				util.ClusterToInfrastructureMapFunc(ctx, infra.GroupVersion.WithKind(infra.AROClusterKind), mgr.GetClient(), &infra.AROCluster{}),
			),
			builder.WithPredicates(
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
				predicates.ClusterPausedTransitions(mgr.GetScheme(), log),
			),
		).
		Watches(
			&cplane.AROControlPlane{},
			handler.EnqueueRequestsFromMapFunc(aroControlPlaneToAROClusterMap(r.Client, log)),
			builder.WithPredicates(
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
				aroControlPlaneAvailabilityChanged(),
			),
		).
		Build(r)
	if err != nil {
		return err
	}

	externalTracker := &external.ObjectTracker{
		Cache:           mgr.GetCache(),
		Controller:      c,
		Scheme:          mgr.GetScheme(),
		PredicateLogger: &log,
	}

	r.newResourceReconciler = func(aroCluster *infra.AROCluster, resources []*unstructured.Unstructured) resourceReconciler {
		return controllers.NewResourceReconciler(r.Client, resources, aroCluster, externalTracker)
	}

	return nil
}

// aroControlPlaneAvailabilityChanged passes AROControlPlane events that can change whether its AROCluster is
// ready: creation, deletion (including the deletion timestamp being set), and changes of the API URL or readiness.
func aroControlPlaneAvailabilityChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(ev event.UpdateEvent) bool {
			oldControlPlane, okOld := ev.ObjectOld.(*cplane.AROControlPlane)
			newControlPlane, okNew := ev.ObjectNew.(*cplane.AROControlPlane)
			if !okOld || !okNew {
				return false
			}
			return oldControlPlane.Status.APIURL != newControlPlane.Status.APIURL ||
				oldControlPlane.Status.Ready != newControlPlane.Status.Ready ||
				oldControlPlane.DeletionTimestamp.IsZero() != newControlPlane.DeletionTimestamp.IsZero()
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// aroControlPlaneToAROClusterMap maps an AROControlPlane to the AROCluster referenced as the infrastructure of the
// Cluster that owns it. It maps every event, including deletion and the loss of the API URL, so the AROCluster can
// reflect that the control plane is unavailable.
func aroControlPlaneToAROClusterMap(c client.Client, log logr.Logger) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		aroControlPlane, ok := o.(*cplane.AROControlPlane)
		if !ok {
			log.Error(fmt.Errorf("expected a AROControlPlane, got %T instead", o), "failed to map AROControlPlane")
			return nil
		}

		log := log.WithValues("objectMapper", "aroControlPlaneToAROCluster", "AROControlPlane", klog.KRef(aroControlPlane.Namespace, aroControlPlane.Name))

		cluster, err := util.GetOwnerCluster(ctx, c, aroControlPlane.ObjectMeta)
		if err != nil {
			log.Error(err, "failed to get owning cluster")
			return nil
		}
		if cluster == nil {
			log.V(4).Info("no owning cluster, skipping mapping")
			return nil
		}

		aroClusterRef := cluster.Spec.InfrastructureRef
		if !aroClusterRef.IsDefined() ||
			aroClusterRef.APIGroup != infra.GroupVersion.Group ||
			aroClusterRef.Kind != infra.AROClusterKind {
			return nil
		}

		return []reconcile.Request{
			{
				NamespacedName: client.ObjectKey{
					Namespace: cluster.Namespace,
					Name:      aroClusterRef.Name,
				},
			},
		}
	}
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aroclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aroclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aroclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=arocontrolplanes,verbs=get;list;watch
// ASO kinds supported in spec.resources. ResourceGroup, VirtualNetwork and VirtualNetworksSubnet are already granted
// for the AzureCluster and AzureManagedControlPlane controllers.
// +kubebuilder:rbac:groups=network.azure.com,resources=networksecuritygroups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=network.azure.com,resources=networksecuritygroups/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=keyvault.azure.com,resources=vaults;vaultkeys,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=keyvault.azure.com,resources=vaults/status;vaultkeys/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=managedidentity.azure.com,resources=userassignedidentities,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=managedidentity.azure.com,resources=userassignedidentities/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=authorization.azure.com,resources=roleassignments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=authorization.azure.com,resources=roleassignments/status,verbs=get;list;watch

// Reconcile reconciles an AROCluster.
func (r *AROClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, resultErr error) {
	ctx, _, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROClusterReconciler.Reconcile",
		tele.KVP("namespace", req.Namespace),
		tele.KVP("name", req.Name),
		tele.KVP("kind", infra.AROClusterKind),
	)
	defer done()

	aroCluster := &infra.AROCluster{}
	err := r.Get(ctx, req.NamespacedName, aroCluster)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	patchHelper, err := patch.NewHelper(aroCluster, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create patch helper: %w", err)
	}
	defer func() {
		err := patchHelper.Patch(ctx, aroCluster)
		if err != nil && resultErr == nil {
			resultErr = err
			result = ctrl.Result{}
		}
	}()

	// Status.Ready is only updated from an actual readiness observation in reconcileNormal, so pausing or a
	// transient error keeps the last observed value.
	cluster, err := util.GetOwnerCluster(ctx, r.Client, aroCluster.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, err
	}

	if cluster != nil && ptr.Deref(cluster.Spec.Paused, false) ||
		annotations.HasPaused(aroCluster) {
		return r.reconcilePaused(ctx, aroCluster)
	}

	if !aroCluster.GetDeletionTimestamp().IsZero() {
		return r.reconcileDelete(ctx, aroCluster)
	}

	return r.reconcileNormal(ctx, aroCluster, cluster)
}

func matchesAROControlPlaneAPIGroup(apiGroup string) bool {
	return apiGroup == cplane.GroupVersion.Group
}

// reconcileNormal reconciles the embedded resources and derives the AROCluster readiness:
//   - the ResourcesReady condition is true when every resource in spec.resources is ready (or none is specified)
//     and no previously owned resource is still being deleted;
//   - the control plane endpoint is copied from AROControlPlane.Status.APIURL whenever a valid URL is observed,
//     and is kept when the URL is temporarily unavailable;
//   - Status.Ready and the Ready condition are true when ResourcesReady is true, the endpoint is set and the
//     AROControlPlane is ready;
//   - Status.Initialization.Provisioned is set to true the first time the AROCluster is ready and is never reset.
func (r *AROClusterReconciler) reconcileNormal(ctx context.Context, aroCluster *infra.AROCluster, cluster *clusterv1.Cluster) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROClusterReconciler.reconcileNormal",
	)
	defer done()
	log.V(4).Info("reconciling normally")

	if cluster == nil {
		log.V(4).Info("Cluster Controller has not yet set OwnerRef")
		return ctrl.Result{}, nil
	}
	controlPlaneRef := cluster.Spec.ControlPlaneRef
	if !controlPlaneRef.IsDefined() {
		return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("%w: Cluster %s/%s has no control plane reference", errInvalidControlPlaneKind, cluster.Namespace, cluster.Name))
	}
	if !matchesAROControlPlaneAPIGroup(controlPlaneRef.APIGroup) || controlPlaneRef.Kind != cplane.AROControlPlaneKind {
		return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("%w: Cluster %s/%s references %s %s", errInvalidControlPlaneKind, cluster.Namespace, cluster.Name, controlPlaneRef.Kind, controlPlaneRef.APIGroup))
	}

	needsPatch := controllerutil.AddFinalizer(aroCluster, infra.AROClusterFinalizer)
	needsPatch = controllers.AddBlockMoveAnnotation(aroCluster) || needsPatch
	if needsPatch {
		return ctrl.Result{Requeue: true}, nil
	}

	resources, err := r.validatedResources(ctx, aroCluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The desired set is reconciled against the recorded ownership even when spec.resources is empty, so removing
	// the last entry still deletes the previously owned resource. Applying unchanged resources is a no-op for the
	// API server, and reconciling on every event keeps the dynamic watches installed after a manager restart and
	// removes ASO's skip reconcile policy after the AROCluster is unpaused.
	err = r.newResourceReconciler(aroCluster, resources).Reconcile(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile resources: %w", err)
	}
	resourcesReady := setResourcesReadyCondition(aroCluster)

	controlPlaneReady, waitingReason, waitingMessage, err := r.observeControlPlane(ctx, aroCluster, cluster.Namespace, controlPlaneRef.Name)
	if err != nil {
		return ctrl.Result{}, err
	}

	switch {
	case !resourcesReady:
		setNotReady(aroCluster, aroClusterResourcesNotReadyReason, "Waiting for the infrastructure resources to become ready")
	case aroCluster.Spec.ControlPlaneEndpoint.IsZero():
		setNotReady(aroCluster, aroClusterWaitingForEndpointReason, "Waiting for the AROControlPlane to report its API server URL")
	case !controlPlaneReady:
		setNotReady(aroCluster, waitingReason, waitingMessage)
	default:
		aroCluster.Status.Ready = true
		conditions.Set(aroCluster, metav1.Condition{
			Type:   clusterv1.ReadyCondition,
			Status: metav1.ConditionTrue,
			Reason: aroClusterReadyReason,
		})
	}

	if aroCluster.Status.Initialization == nil {
		aroCluster.Status.Initialization = &infra.AROClusterInitializationStatus{Provisioned: ptr.To(false)}
	}
	if aroCluster.Status.Ready {
		aroCluster.Status.Initialization.Provisioned = ptr.To(true)
	}

	log.V(4).Info("reconciled AROCluster", "ready", aroCluster.Status.Ready)
	return ctrl.Result{}, nil
}

// observeControlPlane reads the AROControlPlane, copies a valid API URL into the AROCluster's control plane
// endpoint, and reports whether the control plane is ready. When it is not, it also returns the reason and message
// for the AROCluster's Ready condition. An existing endpoint is never cleared.
func (r *AROClusterReconciler) observeControlPlane(ctx context.Context, aroCluster *infra.AROCluster, namespace, name string) (bool, string, string, error) {
	aroControlPlane := &cplane.AROControlPlane{}
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, aroControlPlane)
	if apierrors.IsNotFound(err) {
		return false, aroClusterWaitingForControlPlaneReason, fmt.Sprintf("AROControlPlane %s/%s was not found", namespace, name), nil
	}
	if err != nil {
		return false, "", "", fmt.Errorf("failed to get AROControlPlane %s/%s: %w", namespace, name, err)
	}

	if aroControlPlane.Status.APIURL != "" {
		endpoint, err := controlPlaneEndpoint(aroControlPlane.Status.APIURL)
		if err != nil {
			return false, "", "", fmt.Errorf("failed to get endpoint for URL %q from AROControlPlane %s/%s: %w", aroControlPlane.Status.APIURL, namespace, name, err)
		}
		aroCluster.Spec.ControlPlaneEndpoint = endpoint
	}

	switch {
	case !aroControlPlane.DeletionTimestamp.IsZero():
		return false, aroClusterWaitingForControlPlaneReason, fmt.Sprintf("AROControlPlane %s/%s is being deleted", namespace, name), nil
	case aroControlPlane.Status.APIURL == "":
		return false, aroClusterWaitingForEndpointReason, fmt.Sprintf("AROControlPlane %s/%s has no API server URL", namespace, name), nil
	case !aroControlPlane.Status.Ready:
		return false, aroClusterWaitingForControlPlaneReason, fmt.Sprintf("Waiting for AROControlPlane %s/%s to become ready", namespace, name), nil
	}
	return true, "", "", nil
}

func setNotReady(aroCluster *infra.AROCluster, reason, message string) {
	aroCluster.Status.Ready = false
	conditions.Set(aroCluster, metav1.Condition{
		Type:    clusterv1.ReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// setResourcesReadyCondition sets the ResourcesReady condition from the resource statuses recorded by the resource
// reconciler and reports whether all resources are ready. No desired and no remaining resources counts as ready.
func setResourcesReadyCondition(aroCluster *infra.AROCluster) bool {
	total := len(aroCluster.Status.Resources)
	var notReady []string
	for _, status := range aroCluster.Status.Resources {
		if !status.Ready {
			notReady = append(notReady, fmt.Sprintf("%s/%s", status.Resource.Kind, status.Resource.Name))
		}
	}

	switch {
	case total == 0:
		conditions.Set(aroCluster, metav1.Condition{
			Type:    infra.ResourcesReadyCondition,
			Status:  metav1.ConditionTrue,
			Reason:  aroClusterResourcesReadyReason,
			Message: aroClusterResourcesReadyMessageNoneSpec,
		})
		return true
	case len(notReady) == 0:
		conditions.Set(aroCluster, metav1.Condition{
			Type:    infra.ResourcesReadyCondition,
			Status:  metav1.ConditionTrue,
			Reason:  aroClusterResourcesReadyReason,
			Message: fmt.Sprintf("All %d infrastructure resources are ready", total),
		})
		return true
	default:
		conditions.Set(aroCluster, metav1.Condition{
			Type:    infra.ResourcesReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  aroClusterResourcesProvisioningReason,
			Message: fmt.Sprintf("Waiting for infrastructure resources: %d/%d ready, not ready: %s", total-len(notReady), total, strings.Join(notReady, ", ")),
		})
		return false
	}
}

// validatedResources converts spec.resources and enforces their contract before any of them is written: each entry
// must be one of the supported ASO kinds and, if it sets a namespace, use the AROCluster's namespace. A violation
// is reported in the Ready condition and returned as a terminal error, as it requires a spec change.
func (r *AROClusterReconciler) validatedResources(ctx context.Context, aroCluster *infra.AROCluster) ([]*unstructured.Unstructured, error) {
	resources, err := mutators.ToUnstructured(ctx, aroCluster.Spec.Resources)
	if err != nil {
		return nil, fmt.Errorf("failed to convert resources to unstructured: %w", err)
	}

	var errs []error
	for i, resource := range resources {
		gk := resource.GroupVersionKind().GroupKind()
		if !isSupportedAROClusterResource(gk) {
			errs = append(errs, fmt.Errorf("%w: spec.resources[%d] is a %s, supported kinds are %s", errUnsupportedResource, i, gk, supportedAROClusterResourceKinds()))
			continue
		}
		if ns := resource.GetNamespace(); ns != "" && ns != aroCluster.Namespace {
			errs = append(errs, fmt.Errorf("%w: spec.resources[%d] %s %s must be in namespace %q, not %q", errUnsupportedResource, i, gk, resource.GetName(), aroCluster.Namespace, ns))
		}
	}
	if err := errors.Join(errs...); err != nil {
		setNotReady(aroCluster, aroClusterInvalidResourcesReason, err.Error())
		return nil, reconcile.TerminalError(err)
	}
	return resources, nil
}

func isSupportedAROClusterResource(gk schema.GroupKind) bool {
	for _, supported := range aroClusterResourceKinds {
		if gk == supported {
			return true
		}
	}
	return false
}

func supportedAROClusterResourceKinds() string {
	kinds := make([]string, 0, len(aroClusterResourceKinds))
	for _, gk := range aroClusterResourceKinds {
		kinds = append(kinds, gk.String())
	}
	return strings.Join(kinds, ", ")
}

func (r *AROClusterReconciler) reconcilePaused(ctx context.Context, aroCluster *infra.AROCluster) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROClusterReconciler.reconcilePaused")
	defer done()
	log.V(4).Info("reconciling pause")

	resources, err := r.validatedResources(ctx, aroCluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	err = r.newResourceReconciler(aroCluster, resources).Pause(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to pause resources: %w", err)
	}

	controllers.RemoveBlockMoveAnnotation(aroCluster)

	return ctrl.Result{}, nil
}

func (r *AROClusterReconciler) reconcileDelete(ctx context.Context, aroCluster *infra.AROCluster) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROClusterReconciler.reconcileDelete",
	)
	defer done()
	log.V(4).Info("reconciling delete")

	// The resource reconciler discovers the owned resources through the recorded kinds, so it runs even when
	// spec.resources is empty: clearing the spec must not let the finalizer go before the owned resources are gone.
	err := r.newResourceReconciler(aroCluster, controllers.DesiredResourcesForDelete(ctx, aroCluster.Spec.Resources)).Delete(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to delete resources: %w", err)
	}

	if len(aroCluster.Status.Resources) > 0 {
		log.V(4).Info("waiting for resources to be deleted", "remainingResources", len(aroCluster.Status.Resources))
		return ctrl.Result{RequeueAfter: aroClusterDeleteRequeueAfter}, nil
	}

	controllerutil.RemoveFinalizer(aroCluster, infra.AROClusterFinalizer)
	return ctrl.Result{}, nil
}

// controlPlaneEndpoint parses an API server URL into an endpoint. The port defaults to 443 for https and 80 for
// http, and an explicit port must be in 1..65535.
func controlPlaneEndpoint(apiURL string) (clusterv1.APIEndpoint, error) {
	u, err := url.ParseRequestURI(apiURL)
	if err != nil {
		return clusterv1.APIEndpoint{}, err
	}
	host := u.Hostname()
	if host == "" {
		return clusterv1.APIEndpoint{}, fmt.Errorf("URL %q has no host", apiURL)
	}

	var port int32
	switch u.Scheme {
	case "https":
		port = 443
	case "http":
		port = 80
	default:
		return clusterv1.APIEndpoint{}, fmt.Errorf("URL %q has an unsupported scheme %q", apiURL, u.Scheme)
	}
	if p := u.Port(); p != "" {
		// Parsing with a 16-bit size bounds the port to 0..65535, so the conversion to int32 can't overflow.
		parsed, err := strconv.ParseUint(p, 10, 16)
		if err != nil || parsed == 0 {
			return clusterv1.APIEndpoint{}, fmt.Errorf("URL %q has an invalid port %q", apiURL, p)
		}
		port = int32(parsed)
	}

	return clusterv1.APIEndpoint{
		Host: host,
		Port: port,
	}, nil
}
