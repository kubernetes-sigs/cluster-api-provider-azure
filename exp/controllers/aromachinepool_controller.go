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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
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

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

// aroMachinePoolDeleteRequeueAfter is how often the controller checks whether the resources of a deleted
// AROMachinePool are gone.
const aroMachinePoolDeleteRequeueAfter = 15 * time.Second

var errMachinePoolWithoutAROControlPlane = errors.New("AROMachinePool cannot be used without AROControlPlane")

// AROMachinePoolReconciler reconciles an AROMachinePool object.
type AROMachinePoolReconciler struct {
	client.Client
	Timeouts         reconciler.Timeouts
	WatchFilterValue string
	Tracker          controllers.ClusterTracker

	newMachinePoolService func(*scope.AROMachinePoolScope) machinePoolService
}

// NewAROMachinePoolReconciler returns a new AROMachinePoolReconciler instance.
func NewAROMachinePoolReconciler(client client.Client, timeouts reconciler.Timeouts, watchFilterValue string, tracker controllers.ClusterTracker) *AROMachinePoolReconciler {
	ampr := &AROMachinePoolReconciler{
		Client:           client,
		Timeouts:         timeouts,
		WatchFilterValue: watchFilterValue,
		Tracker:          tracker,
	}
	ampr.newMachinePoolService = func(s *scope.AROMachinePoolScope) machinePoolService {
		return newAROMachinePoolService(s, ampr.Tracker)
	}
	return ampr
}

// SetupWithManager sets up the controller with the Manager.
func (ampr *AROMachinePoolReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROMachinePoolReconciler.SetupWithManager",
		tele.KVP("controller", infrav2exp.AROMachinePoolKind),
	)
	defer done()

	// create mapper to transform incoming AROControlPlanes into AROMachinePool requests
	aroControlPlaneMapper, err := aroControlPlaneToAROMachinePoolsMapper(ctx, ampr.Client, mgr.GetScheme(), log)
	if err != nil {
		return fmt.Errorf("failed to create AROControlPlane to AROMachinePools mapper: %w", err)
	}

	aroMachinePoolMapper, err := util.ClusterToTypedObjectsMapper(ampr.Client, &infrav2exp.AROMachinePoolList{}, mgr.GetScheme())
	if err != nil {
		return fmt.Errorf("failed to create mapper for Cluster to AROMachinePools: %w", err)
	}

	c, err := ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&infrav2exp.AROMachinePool{}).
		WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, ampr.WatchFilterValue)).
		// The MachinePool sets the owner reference and the replicas.
		Watches(
			&clusterv1.MachinePool{},
			handler.EnqueueRequestsFromMapFunc(MachinePoolToInfrastructureMapFunc(infrav2exp.GroupVersion.WithKind(infrav2exp.AROMachinePoolKind), log)),
		).
		// The node pool is created once the HcpOpenShiftCluster of the AROControlPlane is ready.
		Watches(
			&cplane.AROControlPlane{},
			handler.EnqueueRequestsFromMapFunc(aroControlPlaneMapper),
		).
		// Add a watch on clusterv1.Cluster object for pause/unpause notifications, and for a controlPlaneRef that is
		// set after the AROControlPlane is ready, which then doesn't change.
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(aroMachinePoolMapper),
			builder.WithPredicates(predicate.Or(
				predicates.ClusterPausedTransitions(mgr.GetScheme(), log),
				clusterControlPlaneRefChanged(),
			)),
		).
		Build(ampr)
	if err != nil {
		return err
	}

	// Watch the ASO resources dynamically as the resource reconciler applies them.
	externalTracker := &external.ObjectTracker{
		Cache:           mgr.GetCache(),
		Controller:      c,
		Scheme:          mgr.GetScheme(),
		PredicateLogger: &log,
	}
	ampr.newMachinePoolService = func(s *scope.AROMachinePoolScope) machinePoolService {
		svc := newAROMachinePoolService(s, ampr.Tracker)
		svc.newResourceReconciler = func(machinePool *infrav2exp.AROMachinePool, resources []*unstructured.Unstructured) resourceReconciler {
			return controllers.NewResourceReconciler(s.Client, resources, machinePool, externalTracker)
		}
		return svc
	}

	return nil
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aromachinepools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aromachinepools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=aromachinepools/finalizers,verbs=update
// +kubebuilder:rbac:groups=redhatopenshift.azure.com,resources=hcpopenshiftclustersnodepools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=redhatopenshift.azure.com,resources=hcpopenshiftclustersnodepools/status,verbs=get;list;watch

// Reconcile idempotently gets, creates, and updates a machine pool.
func (ampr *AROMachinePoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, ampr.Timeouts.DefaultedLoopTimeout())
	defer cancel()

	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePoolReconciler.Reconcile",
		tele.KVP("namespace", req.Namespace),
		tele.KVP("name", req.Name),
		tele.KVP("kind", infrav2exp.AROMachinePoolKind),
	)
	defer done()

	infraPool := &infrav2exp.AROMachinePool{}
	if err := ampr.Get(ctx, req.NamespacedName, infraPool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Only a normal reconcile requires the owner MachinePool and its Cluster: pausing and deleting also work after
	// they're gone.
	ownerPool, err := controllers.GetOwnerMachinePool(ctx, ampr.Client, infraPool.ObjectMeta)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	var ownerCluster *clusterv1.Cluster
	if ownerPool != nil {
		ownerCluster, err = util.GetOwnerCluster(ctx, ampr.Client, ownerPool.ObjectMeta)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}

	// These are the only patch helpers of the AROMachinePool and its MachinePool. They're deferred first, so they
	// persist all changes after everything else in this reconcile has run.
	mpScope, err := scope.NewAROMachinePoolScope(scope.AROMachinePoolScopeParams{
		Client:         ampr.Client,
		Cluster:        ownerCluster,
		MachinePool:    ownerPool,
		AROMachinePool: infraPool,
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create AROMachinePool scope: %w", err)
	}
	defer func() {
		if err := mpScope.PatchObject(ctx); err != nil && resultErr == nil {
			resultErr = err
			result = ctrl.Result{}
		}
		if err := mpScope.PatchCAPIMachinePoolObject(ctx); err != nil && resultErr == nil {
			resultErr = err
			result = ctrl.Result{}
		}
	}()

	// Pausing and deleting don't require the owners or the control plane, so they're handled before the owner checks
	// below.
	if isPaused(ownerCluster, infraPool) {
		return ampr.reconcilePause(ctx, mpScope)
	}
	if !infraPool.DeletionTimestamp.IsZero() {
		return ampr.reconcileDelete(ctx, mpScope)
	}
	if ownerPool == nil {
		log.V(4).Info("MachinePool Controller has not yet set OwnerRef")
		return ctrl.Result{}, nil
	}
	if ownerCluster == nil {
		log.V(4).Info("Cluster Controller has not yet set OwnerRef")
		return ctrl.Result{}, nil
	}
	return ampr.reconcileNormal(ctx, mpScope)
}

// isPaused reports whether the machine pool or its Cluster, if any, is paused.
func isPaused(cluster *clusterv1.Cluster, machinePool *infrav2exp.AROMachinePool) bool {
	return annotations.HasPaused(machinePool) || (cluster != nil && ptr.Deref(cluster.Spec.Paused, false))
}

// clusterControlPlaneRefChanged matches an update of a Cluster that sets or changes spec.controlPlaneRef.
func clusterControlPlaneRefChanged() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCluster, okOld := e.ObjectOld.(*clusterv1.Cluster)
			newCluster, okNew := e.ObjectNew.(*clusterv1.Cluster)
			return okOld && okNew && oldCluster.Spec.ControlPlaneRef != newCluster.Spec.ControlPlaneRef
		},
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (ampr *AROMachinePoolReconciler) reconcileNormal(ctx context.Context, mpScope *scope.AROMachinePoolScope) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePoolReconciler.reconcileNormal")
	defer done()

	log.V(4).Info("reconciling normally")

	infraPool := mpScope.InfraMachinePool
	// Register the finalizer immediately to avoid orphaning Azure resources on delete
	needsPatch := controllerutil.AddFinalizer(infraPool, infrav2exp.AROMachinePoolFinalizer)
	// Register the block-move annotation immediately to avoid moving un-paused ASO resources
	needsPatch = controllers.AddBlockMoveAnnotation(infraPool) || needsPatch
	if needsPatch {
		return ctrl.Result{Requeue: true}, nil
	}

	controlPlane, waiting, err := ampr.controlPlane(ctx, mpScope.Cluster)
	if err != nil {
		if errors.Is(err, errMachinePoolWithoutAROControlPlane) {
			setMachinePoolNotReady(infraPool, invalidControlPlaneReason, err.Error())
		}
		return ctrl.Result{}, err
	}
	if controlPlane == nil {
		// The Cluster and AROControlPlane watches reconcile the machine pool when the control plane is referenced and
		// exists.
		log.V(4).Info("waiting for the AROControlPlane", "reason", waiting)
		setMachinePoolNotReady(infraPool, waitingForControlPlaneReason, waiting)
		return ctrl.Result{}, nil
	}

	requeueAfter, err := ampr.newMachinePoolService(mpScope).Reconcile(ctx, controlPlane)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile AROMachinePool %s/%s: %w", infraPool.Namespace, infraPool.Name, err)
	}
	log.V(4).Info("reconciled AROMachinePool", "ready", infraPool.Status.Ready)
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// controlPlane returns the AROControlPlane of the cluster. While the Cluster doesn't reference it yet or it doesn't
// exist, it returns nil and why.
func (ampr *AROMachinePoolReconciler) controlPlane(ctx context.Context, cluster *clusterv1.Cluster) (*cplane.AROControlPlane, string, error) {
	ref := cluster.Spec.ControlPlaneRef
	if !ref.IsDefined() {
		return nil, fmt.Sprintf("Waiting for Cluster %s to reference its AROControlPlane", cluster.Name), nil
	}
	if ref.APIGroup != cplane.GroupVersion.Group || ref.Kind != cplane.AROControlPlaneKind {
		return nil, "", reconcile.TerminalError(errMachinePoolWithoutAROControlPlane)
	}
	controlPlane := &cplane.AROControlPlane{}
	err := ampr.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: ref.Name}, controlPlane)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Sprintf("Waiting for AROControlPlane %s to exist", ref.Name), nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to get AROControlPlane %s: %w", ref.Name, err)
	}
	return controlPlane, "", nil
}

func (ampr *AROMachinePoolReconciler) reconcilePause(ctx context.Context, mpScope *scope.AROMachinePoolScope) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePoolReconciler.reconcilePause")
	defer done()

	log.V(4).Info("reconciling pause")

	if err := ampr.newMachinePoolService(mpScope).Pause(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to pause AROMachinePool %s/%s: %w", mpScope.InfraMachinePool.Namespace, mpScope.InfraMachinePool.Name, err)
	}
	controllers.RemoveBlockMoveAnnotation(mpScope.InfraMachinePool)

	return ctrl.Result{}, nil
}

// reconcileDelete deletes the ASO resources and removes the finalizer once they're gone. It doesn't require the
// owners.
//
// When the whole cluster is deleted, the node pool is left to the deletion of its HcpOpenShiftCluster: ARO-HCP
// forbids deleting the last node pool of a cluster, and CAPI deletes the control plane only after the MachinePools,
// so deleting the node pool and waiting for it would never finish. The node pool is paused first, as
// AzureManagedMachinePool does for AKS agent pools. Once it has ASO's skip reconcile policy, ASO doesn't issue an
// Azure delete for it when the garbage collector deletes it, which ARO-HCP would reject for the last node pool and
// which could conflict with the deletion of the HcpOpenShiftCluster for any node pool. Deleting the
// HcpOpenShiftCluster deletes the node pools in Azure. A reconcile policy the user set is kept and doesn't block the
// deletion, so with manage, ASO can still try to delete the node pool in Azure.
func (ampr *AROMachinePoolReconciler) reconcileDelete(ctx context.Context, mpScope *scope.AROMachinePoolScope) (ctrl.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePoolReconciler.reconcileDelete")
	defer done()

	log.V(4).Info("reconciling delete")

	infraPool := mpScope.InfraMachinePool
	if cluster := mpScope.Cluster; cluster != nil && !cluster.DeletionTimestamp.IsZero() {
		log.V(4).Info("leaving the node pool to the deletion of the HcpOpenShiftCluster", "cluster", cluster.Name)
		if err := ampr.newMachinePoolService(mpScope).Pause(ctx); err != nil {
			// A reconcile policy the user set, or a spec that can't be validated, doesn't change on a retry, and
			// without the node pool CRD there's no node pool to pause: none of them must block the cluster deletion.
			if !errors.Is(err, reconcile.TerminalError(nil)) && !meta.IsNoMatchError(err) {
				return ctrl.Result{}, fmt.Errorf("failed to pause the node pool of AROMachinePool %s/%s before the cluster deletion: %w", infraPool.Namespace, infraPool.Name, err)
			}
			log.Info("not pausing the node pool before the cluster deletion", "reason", err.Error())
		}
	} else {
		if err := ampr.newMachinePoolService(mpScope).Delete(ctx); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete AROMachinePool %s/%s: %w", infraPool.Namespace, infraPool.Name, err)
		}
		if len(infraPool.Status.Resources) > 0 {
			log.V(4).Info("waiting for resources to be deleted", "remainingResources", len(infraPool.Status.Resources))
			return ctrl.Result{RequeueAfter: aroMachinePoolDeleteRequeueAfter}, nil
		}
	}

	controllerutil.RemoveFinalizer(infraPool, infrav2exp.AROMachinePoolFinalizer)
	return ctrl.Result{}, nil
}
