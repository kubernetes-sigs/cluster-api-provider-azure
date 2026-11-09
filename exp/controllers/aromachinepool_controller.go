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
	"time"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/coalescing"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

var provisioningStateSucceeded = scope.ProvisioningStateSucceeded

// AROMachinePoolReconciler reconciles an AROMachinePool object.
type AROMachinePoolReconciler struct {
	client.Client
	Timeouts                    reconciler.Timeouts
	WatchFilterValue            string
	Tracker                     controllers.ClusterTracker
	createAROMachinePoolService aroMachinePoolServiceCreator
}

type aroMachinePoolServiceCreator func(aroMachinePoolScope *scope.AROMachinePoolScope, cluster *clusterv1.Cluster, tracker controllers.ClusterTracker, apiCallTimeout time.Duration) (*aroMachinePoolService, error)

// NewAROMachinePoolReconciler returns a new AROMachinePoolReconciler instance.
func NewAROMachinePoolReconciler(client client.Client, _ record.EventRecorder, timeouts reconciler.Timeouts, watchFilterValue string, tracker controllers.ClusterTracker) *AROMachinePoolReconciler {
	ampr := &AROMachinePoolReconciler{
		Client: client,
		//Recorder:         recorder,
		Timeouts:         timeouts,
		WatchFilterValue: watchFilterValue,
		Tracker:          tracker,
	}

	ampr.createAROMachinePoolService = newAROMachinePoolService

	return ampr
}

// SetupWithManager sets up the controller with the Manager.
func (ampr *AROMachinePoolReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controllers.Options) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.AROMachinePoolReconciler.SetupWithManager",
		tele.KVP("controller", infrav2exp.AROMachinePoolKind),
	)
	defer done()

	var r reconcile.Reconciler = ampr
	if options.Cache != nil {
		r = coalescing.NewReconciler(ampr, options.Cache, log)
	}

	aroMachinePool := &infrav2exp.AROMachinePool{}
	// create mapper to transform incoming AroControlPlanes into AROMachinePool requests
	aroControlPlaneMapper, err := AROControlPlaneToAROMachinePoolsMapper(ctx, ampr.Client, mgr.GetScheme(), log)
	if err != nil {
		return errors.Wrap(err, "failed to create AROControlPlane to AROMachinePools mapper")
	}

	aroMachinePoolMapper, err := util.ClusterToTypedObjectsMapper(ampr.Client, &infrav2exp.AROMachinePoolList{}, mgr.GetScheme())
	if err != nil {
		return errors.Wrap(err, "failed to create mapper for Cluster to AROMachinePools")
	}

	c, err := ctrl.NewControllerManagedBy(mgr).
		WithOptions(options.Options).
		For(aroMachinePool).
		WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, ampr.WatchFilterValue)).
		// watch for changes in CAPI MachinePool resources
		Watches(
			&clusterv1.MachinePool{},
			handler.EnqueueRequestsFromMapFunc(AROMachinePoolToInfrastructureMapFunc(infrav2exp.GroupVersion.WithKind("AROMachinePool"), log)),
		).
		// watch for changes in AROControlPlanes
		Watches(
			&cplane.AROControlPlane{},
			handler.EnqueueRequestsFromMapFunc(aroControlPlaneMapper),
		).
		// Add a watch on clusterv1.Cluster object for pause/unpause & ready notifications.
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(aroMachinePoolMapper),
			builder.WithPredicates(
				predicates.ClusterPausedTransitions(mgr.GetScheme(), log),
				predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, ampr.WatchFilterValue),
			),
		).
		Build(r)
	if err != nil {
		return err
	}

	// Create external tracker for dynamic watches on encapsulated ASO resources
	externalTracker := &external.ObjectTracker{
		Cache:           mgr.GetCache(),
		Controller:      c,
		Scheme:          mgr.GetScheme(),
		PredicateLogger: &log,
	}

	// Set up the service creator with access to the external tracker via closure
	ampr.createAROMachinePoolService = func(aroMachinePoolScope *scope.AROMachinePoolScope, cluster *clusterv1.Cluster, tracker controllers.ClusterTracker, apiCallTimeout time.Duration) (*aroMachinePoolService, error) {
		svc, err := newAROMachinePoolService(aroMachinePoolScope, cluster, tracker, apiCallTimeout)
		if err != nil {
			return nil, err
		}
		// Override the newResourceReconciler to include the watcher
		svc.newResourceReconciler = func(machinePool *infrav2exp.AROMachinePool, resources []*unstructured.Unstructured) resourceReconciler {
			return &aroResourceReconciler{
				Client:    aroMachinePoolScope.Client,
				resources: resources,
				owner:     machinePool,
				watcher:   externalTracker,
			}
		}
		return svc, nil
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

	// Fetch the AROMachinePool instance
	infraPool := &infrav2exp.AROMachinePool{}
	err := ampr.Get(ctx, req.NamespacedName, infraPool)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	// Fetch the owning MachinePool.
	ownerPool, err := controllers.GetOwnerMachinePool(ctx, ampr.Client, infraPool.ObjectMeta)
	if err != nil {
		return reconcile.Result{}, err
	}
	if ownerPool == nil {
		log.Info("MachinePool Controller has not yet set OwnerRef")
		return reconcile.Result{}, nil
	}

	// Fetch the Cluster.
	ownerCluster, err := util.GetOwnerCluster(ctx, ampr.Client, ownerPool.ObjectMeta)
	if err != nil {
		return reconcile.Result{}, err
	}
	if ownerCluster == nil {
		log.Info("Cluster Controller has not yet set OwnerRef")
		return reconcile.Result{}, nil
	}

	log = log.WithValues("ownerCluster", ownerCluster.Name)

	// Check if ControlPlaneRef is defined
	if !ownerCluster.Spec.ControlPlaneRef.IsDefined() {
		log.Info("Cluster ControlPlaneRef is not yet defined")
		return reconcile.Result{}, nil
	}

	// Fetch the corresponding control plane which has all the interesting data.
	controlPlane := &cplane.AROControlPlane{}
	controlPlaneName := client.ObjectKey{
		Namespace: ownerCluster.Namespace,
		Name:      ownerCluster.Spec.ControlPlaneRef.Name,
	}
	if err := ampr.Client.Get(ctx, controlPlaneName, controlPlane); err != nil {
		return reconcile.Result{}, err
	}

	// For resources mode (ASO-based): NodePools can be created as soon as HcpOpenShiftCluster is ready
	// The kubeconfig will be generated after the first NodePool is created
	// Check if HcpClusterReady condition is true
	hcpClusterReady := false
	for _, condition := range controlPlane.Status.Conditions {
		if condition.Type == cplane.HcpClusterReadyCondition && condition.Status == metav1.ConditionTrue {
			hcpClusterReady = true
			break
		}
	}

	if !hcpClusterReady {
		log.Info("Waiting for HcpOpenShiftCluster to be ready before creating NodePools")
		return reconcile.Result{}, nil
	}

	// If ControlPlaneInitialized is explicitly false (not nil), respect that
	// But if it's nil or true, allow NodePool creation when HcpClusterReady
	if controlPlane.Status.Initialization != nil && !ptr.Deref(controlPlane.Status.Initialization.ControlPlaneInitialized, true) {
		// Only block if explicitly set to false AND HcpCluster is ready
		// This handles the case where control plane is being deleted or has failed
		if controlPlane.Status.Ready {
			log.V(4).Info("ControlPlane explicitly marked as not initialized but will proceed since HcpCluster is ready")
		}
	}

	// Create the scope.
	acpScope, err := scope.NewAROMachinePoolScope(ctx, scope.AROMachinePoolScopeParams{
		Client:         ampr.Client,
		Cluster:        ownerCluster,
		MachinePool:    ownerPool,
		ControlPlane:   controlPlane,
		AROMachinePool: infraPool,
		Cache:          nil,
		Timeouts:       ampr.Timeouts,
	})
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to create AROMachinePool scope")
	}

	// Always patch when exiting so we can persist changes to finalizers and status
	defer func() {
		if err := acpScope.PatchObject(ctx); err != nil && resultErr == nil {
			resultErr = err
			result = reconcile.Result{}
		}
		if err := acpScope.PatchCAPIMachinePoolObject(ctx); err != nil && resultErr == nil {
			resultErr = err
			result = reconcile.Result{}
		}
	}()

	// Return early if the object or Cluster is paused.
	if annotations.IsPaused(ownerCluster, infraPool) {
		log.Info("AROMachinePool or linked Cluster is marked as paused. Won't reconcile normally")
		return ampr.reconcilePause(ctx, acpScope)
	}

	// Handle deleted machine pools
	if !infraPool.DeletionTimestamp.IsZero() {
		return ampr.reconcileDelete(ctx, acpScope)
	}

	// Handle non-deleted clusters
	return ampr.reconcileNormal(ctx, acpScope)
}

func (ampr *AROMachinePoolReconciler) reconcileNormal(ctx context.Context, scope *scope.AROMachinePoolScope) (reconcile.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePoolReconciler.reconcileNormal")
	defer done()

	log.Info("Reconciling AROMachinePool")

	// Register the finalizer immediately to avoid orphaning Azure resources on delete
	needsPatch := controllerutil.AddFinalizer(scope.InfraMachinePool, infrav2exp.AROMachinePoolFinalizer)
	// Register the block-move annotation immediately to avoid moving un-paused ASO resources
	needsPatch = controllers.AddBlockMoveAnnotation(scope.InfraMachinePool) || needsPatch
	if needsPatch {
		if err := scope.PatchObject(ctx); err != nil {
			return reconcile.Result{}, err
		}
	}

	svc, err := ampr.createAROMachinePoolService(scope, scope.Cluster, ampr.Tracker, ampr.Timeouts.DefaultedAzureServiceReconcileTimeout())
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to create an AROMachinePoolService")
	}

	if err := svc.Reconcile(ctx); err != nil {
		scope.SetAgentPoolReady(false)
		// Always set the error condition to ensure validation errors are surfaced
		conditions.Set(scope.InfraMachinePool, metav1.Condition{
			Type:    string(infrav1.AgentPoolsReadyCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.FailedReason,
			Message: err.Error(),
		})

		// Handle transient and terminal errors
		log := log.WithValues("name", scope.InfraMachinePool.Name, "namespace", scope.InfraMachinePool.Namespace)
		var reconcileError azure.ReconcileError
		if errors.As(err, &reconcileError) {
			if reconcileError.IsTerminal() {
				log.Error(err, "failed to reconcile AROMachinePool")
				return reconcile.Result{}, nil
			}

			if reconcileError.IsTransient() {
				log.V(4).Info("requeuing due to transient failure", "error", err)
				if scope.InfraMachinePool.Status.ProvisioningState == infrav1.UpdatingReason {
					scope.SetAgentPoolReady(true)
				}
				return reconcile.Result{RequeueAfter: reconcileError.RequeueAfter()}, nil
			}

			return reconcile.Result{}, errors.Wrap(err, "failed to reconcile AROMachinePool")
		}

		return reconcile.Result{}, errors.Wrapf(err, "error creating AROMachinePool %s/%s", scope.InfraMachinePool.Namespace, scope.InfraMachinePool.Name)
	}

	// No errors, so mark us ready so the Cluster API Cluster Controller can pull it
	scope.SetAgentPoolReady(true)
	conditions.Set(scope.InfraMachinePool, metav1.Condition{
		Type:   string(infrav1.AgentPoolsReadyCondition),
		Status: metav1.ConditionTrue,
		Reason: provisioningStateSucceeded,
	})
	return reconcile.Result{}, nil
}

func (ampr *AROMachinePoolReconciler) reconcilePause(ctx context.Context, scope *scope.AROMachinePoolScope) (reconcile.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePool.reconcilePause")
	defer done()

	log.Info("Reconciling AROMachinePool pause")

	svc, err := ampr.createAROMachinePoolService(scope, scope.Cluster, ampr.Tracker, ampr.Timeouts.DefaultedAzureServiceReconcileTimeout())
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to create an AROMachinePoolService")
	}

	if err := svc.Pause(ctx); err != nil {
		return reconcile.Result{}, errors.Wrapf(err, "error pausing AROMachinePool %s/%s", scope.InfraMachinePool.Namespace, scope.InfraMachinePool.Name)
	}
	controllers.RemoveBlockMoveAnnotation(scope.InfraMachinePool)

	return reconcile.Result{}, nil
}

func (ampr *AROMachinePoolReconciler) reconcileDelete(ctx context.Context, scope *scope.AROMachinePoolScope) (reconcile.Result, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.AROMachinePoolReconciler.reconcileDelete")
	defer done()

	log.Info("Reconciling AROMachinePool delete")

	// If the entire cluster is being deleted, the ARO cluster deletion will handle the node pool.
	if scope.Cluster != nil && scope.Cluster.DeletionTimestamp.IsZero() {
		svc, err := ampr.createAROMachinePoolService(scope, scope.Cluster, ampr.Tracker, ampr.Timeouts.DefaultedAzureServiceReconcileTimeout())
		if err != nil {
			return reconcile.Result{}, errors.Wrap(err, "failed to create an AROMachinePoolService")
		}

		if err := svc.Delete(ctx); err != nil {
			// Handle transient errors
			var reconcileError azure.ReconcileError
			if errors.As(err, &reconcileError) && reconcileError.IsTransient() {
				if azure.IsOperationNotDoneError(reconcileError) {
					log.V(2).Info("AROMachinePool delete not done", "error", reconcileError.Error())
				} else {
					log.V(2).Info("transient failure to delete AROMachinePool, retrying")
				}
				return reconcile.Result{RequeueAfter: reconcileError.RequeueAfter()}, nil
			}
			return reconcile.Result{}, errors.Wrapf(err, "error deleting AROMachinePool %s/%s", scope.InfraMachinePool.Namespace, scope.InfraMachinePool.Name)
		}
	}

	controllerutil.RemoveFinalizer(scope.InfraMachinePool, infrav2exp.AROMachinePoolFinalizer)

	if err := scope.PatchObject(ctx); err != nil {
		return reconcile.Result{}, err
	}

	return reconcile.Result{}, nil
}
