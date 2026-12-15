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

// Package controllers provides a way to reconcile ARO resources.
package controllers

import (
	"context"
	"fmt"
	"time"

	asoredhatopenshiftv1hub "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview/storage"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/coalescing"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/mutators"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

var errInvalidClusterKind = errors.New("AROControlPlane cannot be used without AROCluster")

// aroControlPlaneKubeconfigRequeueAfter is how often the AROControlPlane is reconciled while its HcpOpenShiftCluster
// is ready but ASO hasn't written its credentials yet, in addition to the watch on those credentials.
const aroControlPlaneKubeconfigRequeueAfter = 30 * time.Second

// AROControlPlaneReconciler reconciles a AROControlPlane object.
type AROControlPlaneReconciler struct {
	client.Client
	WatchFilterValue                string
	Timeouts                        reconciler.Timeouts
	getNewAROControlPlaneReconciler func(scope *scope.AROControlPlaneScope) *aroControlPlaneService
}

// SetupWithManager sets up the controller with the Manager.
func (r *AROControlPlaneReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controllers.Options) error {
	_, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROControlPlaneReconciler.SetupWithManager",
		tele.KVP("controller", cplane.AROControlPlaneKind),
	)
	defer done()

	var reconciler reconcile.Reconciler = r
	if options.Cache != nil {
		reconciler = coalescing.NewReconciler(r, options.Cache, log)
	}

	// Build controller - ASO resource watches are handled dynamically via external.ObjectTracker
	c, err := ctrl.NewControllerManagedBy(mgr).
		WithOptions(options.Options).
		For(&cplane.AROControlPlane{}, builder.WithPredicates(
			predicate.And(
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
				predicate.Or(
					predicate.GenerationChangedPredicate{},
					predicate.AnnotationChangedPredicate{},
					predicate.LabelChangedPredicate{},
				),
			),
		)).
		Watches(&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToAROControlPlane),
			builder.WithPredicates(
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
				predicates.ClusterPausedTransitions(mgr.GetScheme(), log),
			),
		).
		// HcpOpenShiftClustersExternalAuth resources in spec.resources are only applied once a node pool is
		// ready, and node pools are owned by AROMachinePools, so their readiness changes don't reach this controller
		// through the dynamic ASO watches. Reconcile when an AROMachinePool of the cluster changes.
		Watches(
			&infrav2exp.AROMachinePool{},
			handler.EnqueueRequestsFromMapFunc(r.aroMachinePoolToAROControlPlane),
			builder.WithPredicates(
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
			),
		).
		// Watch for changes to AROCluster infrastructure
		// Reconcile when infrastructure becomes ready (ResourcesReady condition changes)
		// We watch all update events to catch status changes (not just spec/generation changes)
		Watches(
			&infrav2exp.AROCluster{},
			handler.EnqueueRequestsFromMapFunc(r.aroClusterToAROControlPlane),
			builder.WithPredicates(
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
				// Note: We intentionally don't filter by GenerationChangedPredicate here
				// because we need to catch status updates (ResourcesReady condition changes)
			),
		).
		// The CAPI kubeconfig Secret is written and owned by the AROControlPlane.
		Owns(&corev1.Secret{}).
		// The credentials ASO writes for the HcpOpenShiftCluster are owned by the HcpOpenShiftCluster, so creating or
		// rotating them is mapped to the AROControlPlane that owns the HcpOpenShiftCluster.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.hcpOpenShiftClusterSecretToAROControlPlane),
		).
		Build(reconciler)
	if err != nil {
		return fmt.Errorf("failed setting up the AROControlPlane controller manager: %w", err)
	}

	// Create external tracker for dynamic watches on encapsulated ASO resources
	externalTracker := &external.ObjectTracker{
		Cache:           mgr.GetCache(),
		Controller:      c,
		Scheme:          mgr.GetScheme(),
		PredicateLogger: &log,
	}

	// Set up the reconciler factory with access to the external tracker via closure
	r.getNewAROControlPlaneReconciler = func(scope *scope.AROControlPlaneScope) *aroControlPlaneService {
		svc := newAROControlPlaneService(scope)
		// Override the newResourceReconciler to include the watcher
		svc.newResourceReconciler = func(controlPlane *cplane.AROControlPlane, resources []*unstructured.Unstructured) resourceReconciler {
			return controllers.NewResourceReconciler(scope.Client, resources, controlPlane, externalTracker)
		}
		return svc
	}

	return nil
}

func clusterToAROControlPlane(_ context.Context, o client.Object) []ctrl.Request {
	cluster := o.(*clusterv1.Cluster)
	controlPlaneRef := cluster.Spec.ControlPlaneRef
	if controlPlaneRef.IsDefined() &&
		controlPlaneRef.APIGroup == cplane.GroupVersion.Group &&
		controlPlaneRef.Kind == cplane.AROControlPlaneKind {
		return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: cluster.Namespace, Name: controlPlaneRef.Name}}}
	}
	return nil
}

func (r *AROControlPlaneReconciler) aroMachinePoolToAROControlPlane(ctx context.Context, o client.Object) []ctrl.Request {
	aroMachinePool := o.(*infrav2exp.AROMachinePool)
	clusterName := aroMachinePool.Labels[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		return nil
	}
	cluster, err := util.GetClusterByName(ctx, r.Client, aroMachinePool.Namespace, clusterName)
	if client.IgnoreNotFound(err) != nil || cluster == nil {
		return nil
	}
	return clusterToAROControlPlane(ctx, cluster)
}

func (r *AROControlPlaneReconciler) aroClusterToAROControlPlane(ctx context.Context, o client.Object) []ctrl.Request {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROControlPlaneReconciler.aroClusterToAROControlPlane")
	defer done()

	aroCluster := o.(*infrav2exp.AROCluster)
	log.V(4).Info("AROCluster watch triggered", "aroCluster", aroCluster.Name, "namespace", aroCluster.Namespace)

	clusterName := aroCluster.Labels[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		log.V(4).Info("AROCluster has no cluster label, skipping", "aroCluster", aroCluster.Name)
		return nil
	}
	cluster, err := util.GetClusterByName(ctx, r.Client, aroCluster.Namespace, clusterName)
	if client.IgnoreNotFound(err) != nil || cluster == nil {
		log.V(4).Info("Could not get owner cluster, skipping", "clusterName", clusterName, "error", err)
		return nil
	}

	requests := clusterToAROControlPlane(ctx, cluster)
	log.V(4).Info("Enqueuing AROControlPlane reconciliation from AROCluster watch", "requests", len(requests))
	return requests
}

// hcpOpenShiftClusterSecretToAROControlPlane maps a Secret owned by an HcpOpenShiftCluster, such as the credentials
// ASO writes for it, to the AROControlPlane that controls the HcpOpenShiftCluster.
func (r *AROControlPlaneReconciler) hcpOpenShiftClusterSecretToAROControlPlane(ctx context.Context, o client.Object) []ctrl.Request {
	for _, ref := range o.GetOwnerReferences() {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil || gv.Group != asoredhatopenshiftv1hub.GroupVersion.Group || ref.Kind != scope.HcpClusterKindName {
			continue
		}
		hcpCluster := &metav1.PartialObjectMetadata{}
		hcpCluster.SetGroupVersionKind(gv.WithKind(ref.Kind))
		if err := r.Get(ctx, client.ObjectKey{Namespace: o.GetNamespace(), Name: ref.Name}, hcpCluster); err != nil {
			continue
		}
		owner := metav1.GetControllerOf(hcpCluster)
		if owner == nil || owner.Kind != cplane.AROControlPlaneKind {
			continue
		}
		ownerGV, err := schema.ParseGroupVersion(owner.APIVersion)
		if err != nil || ownerGV.Group != cplane.GroupVersion.Group {
			continue
		}
		return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: o.GetNamespace(), Name: owner.Name}}}
	}
	return nil
}

// Dynamic watches for encapsulated ASO resources (HcpOpenShiftCluster, HcpOpenShiftClustersNodePool, etc.)
// are set up automatically via external.ObjectTracker in SetupWithManager.
//
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=arocontrolplanes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=arocontrolplanes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=arocontrolplanes/finalizers,verbs=update
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aromachinepools,verbs=get;list;watch
//+kubebuilder:rbac:groups=redhatopenshift.azure.com,resources=hcpopenshiftclusters;hcpopenshiftclustersexternalauths,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=redhatopenshift.azure.com,resources=hcpopenshiftclusters/status;hcpopenshiftclustersexternalauths/status,verbs=get;list;watch
//+kubebuilder:rbac:groups=redhatopenshift.azure.com,resources=hcpopenshiftclustersnodepools,verbs=get;list;watch
//+kubebuilder:rbac:groups=redhatopenshift.azure.com,resources=hcpopenshiftclustersnodepools/status,verbs=get;list;watch

// Reconcile will reconcile AROControlPlane resources.
func (r *AROControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, r.Timeouts.DefaultedLoopTimeout())
	defer cancel()

	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROControlPlaneReconciler.Reconcile",
		tele.KVP("namespace", req.Namespace),
		tele.KVP("name", req.Name),
		tele.KVP("kind", cplane.AROControlPlaneKind),
	)
	defer done()

	// Get the control plane instance
	aroControlPlane := &cplane.AROControlPlane{}
	err := r.Get(ctx, req.NamespacedName, aroControlPlane)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// This is the only patch helper for the AROControlPlane. It's deferred first, so it persists all changes after
	// everything else in this reconcile has run.
	patchHelper, err := patch.NewHelper(aroControlPlane, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create patch helper: %w", err)
	}
	defer func() {
		patchErr := patchHelper.Patch(ctx, aroControlPlane)
		if patchErr != nil && resultErr == nil {
			resultErr = patchErr
			result = ctrl.Result{}
		}
	}()

	// Initialize the Initialization status early so it's available even if reconciliation fails early
	if aroControlPlane.Status.Initialization == nil {
		aroControlPlane.Status.Initialization = &cplane.AROControlPlaneInitializationStatus{ControlPlaneInitialized: ptr.To(false)}
	}

	// Get the cluster
	cluster, err := util.GetOwnerCluster(ctx, r.Client, aroControlPlane.ObjectMeta)
	if err != nil {
		log.Error(err, "Failed to retrieve owner Cluster from the API Server")
		return ctrl.Result{}, err
	}

	aroScope, err := scope.NewAROControlPlaneScope(scope.AROControlPlaneScopeParams{
		Client:       r.Client,
		Cluster:      cluster,
		ControlPlane: aroControlPlane,
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create scope: %w", err)
	}

	if cluster != nil && cluster.Spec.Paused != nil && *cluster.Spec.Paused ||
		annotations.HasPaused(aroControlPlane) {
		return r.reconcilePaused(ctx, aroScope)
	}

	if !aroControlPlane.GetDeletionTimestamp().IsZero() {
		// Handle deletion reconciliation loop.
		return r.reconcileDelete(ctx, aroScope)
	}

	return r.reconcileNormal(ctx, aroScope, cluster)
}

func (r *AROControlPlaneReconciler) reconcileNormal(ctx context.Context, scope *scope.AROControlPlaneScope, cluster *clusterv1.Cluster) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROControlPlaneReconciler.reconcileNormal",
	)
	defer done()

	log.Info("Reconciling AROControlPlane")

	if cluster == nil {
		log.V(4).Info("Cluster Controller has not yet set OwnerRef")
		return ctrl.Result{}, nil
	}
	infraRef := cluster.Spec.InfrastructureRef
	if !infraRef.IsDefined() ||
		infraRef.APIGroup != infrav2exp.GroupVersion.Group ||
		infraRef.Kind != infrav2exp.AROClusterKind {
		return ctrl.Result{}, reconcile.TerminalError(errInvalidClusterKind)
	}

	aroControlPlane := scope.ControlPlane
	// Register our finalizer immediately to avoid orphaning Azure resources on delete
	needsPatch := controllerutil.AddFinalizer(aroControlPlane, cplane.AROControlPlaneFinalizer)
	// Register the block-move annotation immediately to avoid moving un-paused ASO resources
	needsPatch = controllers.AddBlockMoveAnnotation(aroControlPlane) || needsPatch
	if needsPatch {
		return ctrl.Result{Requeue: true}, nil
	}

	// The HcpOpenShiftCluster in spec.resources is required
	if len(aroControlPlane.Spec.Resources) == 0 {
		return ctrl.Result{}, reconcile.TerminalError(mutators.ErrNoHcpOpenShiftClusterDefined)
	}

	svc := r.getNewAROControlPlaneReconciler(scope)
	if err := svc.Reconcile(ctx); err != nil {
		// Handle transient and terminal errors
		log := log.WithValues("name", scope.ControlPlane.Name, "namespace", scope.ControlPlane.Namespace)
		var reconcileError azure.ReconcileError
		if errors.As(err, &reconcileError) {
			if reconcileError.IsTerminal() {
				log.Error(err, "failed to reconcile AROControlPlane")
				return reconcile.Result{}, nil
			}

			if reconcileError.IsTransient() {
				log.V(4).Info("requeuing due to transient failure", "error", err)
				return reconcile.Result{RequeueAfter: reconcileError.RequeueAfter()}, nil
			}

			return reconcile.Result{}, errors.Wrap(err, "failed to reconcile AROControlPlane")
		}

		return reconcile.Result{}, errors.Wrapf(err, "error creating AROControlPlane %s/%s", scope.ControlPlane.Namespace, scope.ControlPlane.Name)
	}

	// Check HcpClusterReady condition - this is the authoritative source for HCP cluster readiness
	hcpClusterReady := false
	for _, condition := range aroControlPlane.Status.Conditions {
		if condition.Type == cplane.HcpClusterReadyCondition && condition.Status == metav1.ConditionTrue {
			hcpClusterReady = true
			break
		}
	}

	// The control plane is ready when the HcpOpenShiftCluster is ready and the CAPI kubeconfig Secret was written
	// from a usable kubeconfig in this reconcile.
	scope.ControlPlane.Status.Ready = hcpClusterReady && svc.kubeconfigReady

	// Per the CAPI v1beta2 contract, ControlPlaneInitialized stays true once the control plane was initialized,
	// even if it later becomes not ready.
	if scope.ControlPlane.Status.Ready {
		scope.ControlPlane.Status.Initialization.ControlPlaneInitialized = ptr.To(true)
	}

	switch {
	case scope.ControlPlane.Status.Ready:
		log.V(4).Info("Control plane is ready (HCP cluster ready and kubeconfig available)")
	case hcpClusterReady:
		log.Info("HCP cluster is ready, waiting for ASO to write its credentials")
		return ctrl.Result{RequeueAfter: aroControlPlaneKubeconfigRequeueAfter}, nil
	default:
		log.V(4).Info("Waiting for HCP cluster to be ready")
	}

	return ctrl.Result{}, nil
}

func (r *AROControlPlaneReconciler) reconcilePaused(ctx context.Context, scope *scope.AROControlPlaneScope) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROControlPlaneReconciler.reconcilePaused")
	defer done()

	log.Info("Reconciling AROControlPlane pause")

	svc := r.getNewAROControlPlaneReconciler(scope)
	if err := svc.Pause(ctx); err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to pause control plane services")
	}
	controllers.RemoveBlockMoveAnnotation(scope.ControlPlane)

	return reconcile.Result{}, nil
}

func (r *AROControlPlaneReconciler) reconcileDelete(ctx context.Context, scope *scope.AROControlPlaneScope) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROControlPlaneReconciler.reconcileDelete",
	)
	defer done()

	log.Info("Reconciling AROControlPlane delete")

	svc := r.getNewAROControlPlaneReconciler(scope)
	if err := svc.Delete(ctx); err != nil {
		// Handle transient errors
		var reconcileError azure.ReconcileError
		if errors.As(err, &reconcileError) && reconcileError.IsTransient() {
			if azure.IsOperationNotDoneError(reconcileError) {
				log.V(2).Info(fmt.Sprintf("AROControlPlane delete not done: %s", reconcileError.Error()))
			} else {
				log.V(2).Info("transient failure to delete AROControlPlane, retrying")
			}
			return reconcile.Result{RequeueAfter: reconcileError.RequeueAfter()}, nil
		}
		return reconcile.Result{}, errors.Wrapf(err, "error deleting AROControlPlane %s/%s", scope.ControlPlane.Namespace, scope.ControlPlane.Name)
	}

	// The HcpOpenShiftCluster and the other resources are gone, so remove the finalizer.
	controllerutil.RemoveFinalizer(scope.ControlPlane, cplane.AROControlPlaneFinalizer)

	return reconcile.Result{}, nil
}
