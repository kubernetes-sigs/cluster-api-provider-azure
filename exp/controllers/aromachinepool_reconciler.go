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
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/mutators"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

// Reasons for the conditions of an AROMachinePool.
const (
	waitingForControlPlaneReason = "WaitingForControlPlane"
	invalidControlPlaneReason    = "InvalidControlPlane"
	nodePoolNotFoundReason       = "NodePoolNotFound"
	waitingForNodesReason        = "WaitingForNodes"
	waitingForResourcesReason    = "WaitingForResources"
)

const (
	// aroMachinePoolNodesRequeueAfter is how often the workload cluster nodes are observed while they don't match the
	// node pool yet.
	aroMachinePoolNodesRequeueAfter = 15 * time.Second
	// aroMachinePoolResyncInterval is how often the workload cluster nodes of a ready machine pool are observed. Nothing
	// CAPZ watches changes when ARO autoscaling adds or removes nodes: ASO doesn't report the replica count of an
	// autoscaled node pool.
	aroMachinePoolResyncInterval = time.Minute
)

var (
	errUnsupportedMachinePoolResource = errors.New("unsupported AROMachinePool resource")
	errNoHcpOpenShiftClusterInSpec    = errors.New("the AROControlPlane has no " + aroHCPGroup + " " + scope.HcpClusterKindName + " in spec.resources")
)

// machinePoolService reconciles the ASO resources of an AROMachinePool.
type machinePoolService interface {
	// Reconcile applies the resources once the HcpOpenShiftCluster of controlPlane is ready, and observes the node
	// pool and its workload cluster nodes. It returns when to observe the nodes again, or zero when a watched object
	// changes first.
	Reconcile(ctx context.Context, controlPlane *cplane.AROControlPlane) (time.Duration, error)
	// Pause stops ASO from reconciling the resources.
	Pause(ctx context.Context) error
	// Delete deletes the resources. The controller waits until Status.Resources is empty.
	Delete(ctx context.Context) error
}

// aroMachinePoolService is the machinePoolService of the AROMachinePool controller.
type aroMachinePoolService struct {
	scope                 *scope.AROMachinePoolScope
	kubeclient            client.Client
	tracker               controllers.ClusterTracker
	newResourceReconciler func(*infrav2exp.AROMachinePool, []*unstructured.Unstructured) resourceReconciler
}

// newAROMachinePoolService returns the service for the AROMachinePool of scope.
func newAROMachinePoolService(scope *scope.AROMachinePoolScope, tracker controllers.ClusterTracker) *aroMachinePoolService {
	return &aroMachinePoolService{
		scope:      scope,
		kubeclient: scope.Client,
		tracker:    tracker,
		newResourceReconciler: func(machinePool *infrav2exp.AROMachinePool, resources []*unstructured.Unstructured) resourceReconciler {
			return controllers.NewResourceReconciler(scope.Client, resources, machinePool, nil)
		},
	}
}

// Reconcile implements machinePoolService.
func (s *aroMachinePoolService) Reconcile(ctx context.Context, controlPlane *cplane.AROControlPlane) (time.Duration, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.Reconcile")
	defer done()

	machinePool := s.scope.InfraMachinePool
	desiredNodePool, err := s.validatedNodePool(ctx)
	if err != nil {
		return 0, err
	}
	hcpCluster, err := desiredHcpOpenShiftCluster(ctx, controlPlane)
	if errors.Is(err, errNoHcpOpenShiftClusterInSpec) {
		setMachinePoolNotReady(machinePool, invalidControlPlaneReason, err.Error())
		return 0, reconcile.TerminalError(err)
	}
	if err != nil {
		return 0, err
	}

	// The node pool is created once the HcpOpenShiftCluster is ready. An existing node pool keeps being reconciled.
	if !hcpClusterReady(controlPlane) {
		exists, err := s.exists(ctx, desiredNodePool)
		if err != nil {
			return 0, err
		}
		if !exists {
			log.V(4).Info("waiting for the HcpOpenShiftCluster to be ready before creating the node pool", "hcpOpenShiftCluster", hcpCluster.GetName())
			setMachinePoolNotReady(machinePool, waitingForControlPlaneReason, fmt.Sprintf("Waiting for HcpOpenShiftCluster %s to be ready", hcpCluster.GetName()))
			return 0, nil
		}
	}

	resources, err := mutators.ApplyMutators(ctx, machinePool.Spec.Resources,
		// The tags are set first: SetHcpOpenShiftNodePoolDefaults changes the MachinePool, which the controller
		// persists even when a later mutator rejects the node pool.
		mutators.SetHcpOpenShiftResourceTags(s.scope.Cluster.Name, s.scope.InfraMachinePool.CreationTimestamp.Time),
		mutators.SetHcpOpenShiftNodePoolDefaults(hcpCluster.GetName(), s.scope.MachinePool),
	)
	if err != nil {
		if errors.As(err, &mutators.Incompatible{}) || errors.Is(err, reconcile.TerminalError(nil)) {
			setMachinePoolNotReady(machinePool, invalidResourcesReason, err.Error())
		}
		return 0, fmt.Errorf("failed to apply mutators: %w", err)
	}
	if err := s.newResourceReconciler(machinePool, resources).Reconcile(ctx); err != nil {
		return 0, fmt.Errorf("failed to reconcile ASO resources: %w", err)
	}

	// The node pool and the ASO resources are watched, so a change of their readiness triggers a reconcile.
	nodePool, err := s.observeNodePool(ctx, desiredNodePool)
	if err != nil {
		return 0, err
	}
	if nodePool == nil {
		// observeNodePool explains why in the NodePoolReady condition.
		condition := conditions.Get(machinePool, infrav2exp.NodePoolReadyCondition)
		setMachinePoolNotReady(machinePool, condition.Reason, condition.Message)
		return 0, nil
	}
	if !resourcesReady(machinePool) {
		setMachinePoolNotReady(machinePool, waitingForResourcesReason, "Waiting for the ASO resources to be ready")
		return 0, nil
	}

	// The workload cluster nodes aren't watched, so they're observed again after a while.
	nodesComplete, err := s.observeNodes(ctx, nodePool, hcpCluster)
	if err != nil {
		return 0, err
	}
	if !nodesComplete {
		return aroMachinePoolNodesRequeueAfter, nil
	}

	machinePool.Status.Ready = true
	// Per the CAPI v1beta2 contract, Provisioned stays true once the machine pool was provisioned.
	machinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(true)}
	conditions.Set(machinePool, metav1.Condition{
		Type:   infrav2exp.AROMachinePoolReadyCondition,
		Status: metav1.ConditionTrue,
		Reason: scope.ProvisioningStateSucceeded,
	})
	return aroMachinePoolResyncInterval, nil
}

// Pause implements machinePoolService.
func (s *aroMachinePoolService) Pause(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.Pause")
	defer done()

	nodePool, err := s.validatedNodePool(ctx)
	if err != nil {
		return err
	}
	if err := s.newResourceReconciler(s.scope.InfraMachinePool, []*unstructured.Unstructured{nodePool}).Pause(ctx); err != nil {
		return fmt.Errorf("failed to pause ASO resources: %w", err)
	}
	return nil
}

// Delete implements machinePoolService.
func (s *aroMachinePoolService) Delete(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.Delete")
	defer done()

	// The resource reconciler discovers the owned resources through the recorded kinds, so it runs even when
	// spec.resources is empty. It gets the desired resources only to keep a skip reconcile policy the user set.
	desired := controllers.DesiredResourcesForDelete(ctx, s.scope.InfraMachinePool.Spec.Resources)
	if err := s.newResourceReconciler(s.scope.InfraMachinePool, desired).Delete(ctx); err != nil {
		return fmt.Errorf("failed to delete ASO resources: %w", err)
	}
	return nil
}

// validatedNodePool converts spec.resources and enforces their contract before any of them is written or paused: it
// must be exactly one HcpOpenShiftClustersNodePool that, if it sets a namespace, uses the AROMachinePool's namespace.
// The shared resource reconciler runs with CAPZ-wide permissions, so the controller doesn't rely on its own RBAC to
// limit what it writes. A violation is reported in the AROMachinePoolReady condition and returned as a terminal error,
// as it requires a spec change.
func (s *aroMachinePoolService) validatedNodePool(ctx context.Context) (*unstructured.Unstructured, error) {
	machinePool := s.scope.InfraMachinePool
	resources, err := mutators.ToUnstructured(ctx, machinePool.Spec.Resources)
	if err != nil {
		return nil, fmt.Errorf("failed to convert resources to unstructured: %w", err)
	}

	var errs []error
	if len(resources) != 1 {
		errs = append(errs, fmt.Errorf("%w: spec.resources must contain exactly one %s %s, found %d resources", errUnsupportedMachinePoolResource, aroHCPGroup, scope.HcpNodePoolKindName, len(resources)))
	}
	for i, resource := range resources {
		if gk := resource.GroupVersionKind().GroupKind(); gk.Group != aroHCPGroup || gk.Kind != scope.HcpNodePoolKindName {
			errs = append(errs, fmt.Errorf("%w: spec.resources[%d] is a %s, the supported kind is %s.%s", errUnsupportedMachinePoolResource, i, gk, scope.HcpNodePoolKindName, aroHCPGroup))
			continue
		}
		if ns := resource.GetNamespace(); ns != "" && ns != machinePool.Namespace {
			errs = append(errs, fmt.Errorf("%w: spec.resources[%d] %s %s must be in namespace %q, not %q", errUnsupportedMachinePoolResource, i, scope.HcpNodePoolKindName, resource.GetName(), machinePool.Namespace, ns))
		}
	}
	if err := errors.Join(errs...); err != nil {
		setMachinePoolNotReady(machinePool, invalidResourcesReason, err.Error())
		return nil, reconcile.TerminalError(err)
	}
	return resources[0], nil
}

// desiredHcpOpenShiftCluster returns the HcpOpenShiftCluster in the spec.resources of controlPlane. Its name, not the
// CAPI Cluster name, is the owner of the node pool. Without one, it returns errNoHcpOpenShiftClusterInSpec.
func desiredHcpOpenShiftCluster(ctx context.Context, controlPlane *cplane.AROControlPlane) (*unstructured.Unstructured, error) {
	resources, err := mutators.ToUnstructured(ctx, controlPlane.Spec.Resources)
	if err != nil {
		return nil, fmt.Errorf("failed to convert the AROControlPlane resources to unstructured: %w", err)
	}
	if hcpCluster := findResource(resources, scope.HcpClusterKindName); hcpCluster != nil {
		return hcpCluster, nil
	}
	return nil, errNoHcpOpenShiftClusterInSpec
}

// hcpClusterReady reports whether the HcpClusterReady condition of the control plane is true for its current
// generation. A condition of an earlier generation may describe an HcpOpenShiftCluster that is being updated.
func hcpClusterReady(controlPlane *cplane.AROControlPlane) bool {
	condition := conditions.Get(controlPlane, cplane.HcpClusterReadyCondition)
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration >= controlPlane.Generation
}

// setMachinePoolNotReady marks the machine pool not ready, explaining why in the AROMachinePoolReady condition.
// Provisioned is initialized to false but never reset once true.
func setMachinePoolNotReady(machinePool *infrav2exp.AROMachinePool, reason, message string) {
	machinePool.Status.Ready = false
	if machinePool.Status.Initialization == nil {
		machinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{}
	}
	if machinePool.Status.Initialization.Provisioned == nil {
		machinePool.Status.Initialization.Provisioned = ptr.To(false)
	}
	conditions.Set(machinePool, metav1.Condition{
		Type:    infrav2exp.AROMachinePoolReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// exists reports whether the resource exists. Only NotFound means it doesn't: any other error is returned.
func (s *aroMachinePoolService) exists(ctx context.Context, resource *unstructured.Unstructured) (bool, error) {
	live := &metav1.PartialObjectMetadata{}
	live.SetGroupVersionKind(resource.GroupVersionKind())
	err := s.kubeclient.Get(ctx, client.ObjectKey{Namespace: s.scope.InfraMachinePool.Namespace, Name: resource.GetName()}, live)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get %s %s: %w", resource.GetKind(), resource.GetName(), err)
	}
	return true, nil
}

// resourcesReady reports whether all the ASO resources of the machine pool are ready.
func resourcesReady(machinePool *infrav2exp.AROMachinePool) bool {
	for _, status := range machinePool.Status.Resources {
		if !status.Ready {
			return false
		}
	}
	return true
}

// observeNodePool copies the status of the node pool to the machine pool and sets the NodePoolReady condition. It
// returns the node pool if it's ready for its current generation, nil otherwise. A missing API for its kind is an
// error, not a missing node pool.
func (s *aroMachinePoolService) observeNodePool(ctx context.Context, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	machinePool := s.scope.InfraMachinePool
	nodePool := &unstructured.Unstructured{}
	nodePool.SetGroupVersionKind(desired.GroupVersionKind())
	err := s.kubeclient.Get(ctx, client.ObjectKey{Namespace: machinePool.Namespace, Name: desired.GetName()}, nodePool)
	if apierrors.IsNotFound(err) {
		conditions.Set(machinePool, metav1.Condition{
			Type:    infrav2exp.NodePoolReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  nodePoolNotFoundReason,
			Message: fmt.Sprintf("HcpOpenShiftClustersNodePool %s does not exist yet", desired.GetName()),
		})
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get HcpOpenShiftClustersNodePool %s: %w", desired.GetName(), err)
	}

	if id, _, _ := unstructured.NestedString(nodePool.Object, statusField, "id"); id != "" {
		machinePool.Status.ID = id
	}
	if version, _, _ := unstructured.NestedString(nodePool.Object, statusField, "properties", "version", "id"); version != "" {
		machinePool.Status.Version = version
	}
	if state, _, _ := unstructured.NestedString(nodePool.Object, statusField, "properties", "provisioningState"); state != "" {
		machinePool.Status.ProvisioningState = state
	}

	ready, condition := asoReadyCondition(nodePool)
	if !ready {
		reason, message := asoNotReadyCondition(nodePool, condition, "HcpOpenShiftClustersNodePool is not yet ready")
		conditions.Set(machinePool, metav1.Condition{
			Type:    infrav2exp.NodePoolReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: message,
		})
		return nil, nil
	}
	conditions.Set(machinePool, metav1.Condition{
		Type:   infrav2exp.NodePoolReadyCondition,
		Status: metav1.ConditionTrue,
		Reason: scope.ProvisioningStateSucceeded,
	})
	return nodePool, nil
}

// observeNodes sets the provider IDs and the replica count of the machine pool from the workload cluster nodes of the
// ready node pool. HyperShift labels them with <baseDomainPrefix>-<azureName> of the node pool. It reports whether
// the observation is complete: every node has a provider ID and, unless ARO autoscales the node pool, the node count
// matches the MachinePool replicas. An incomplete observation is reported in the AROMachinePoolReady condition and
// changes neither the provider IDs nor the replica counts. With ARO autoscaling, the MachinePool replicas follow the
// nodes, down to zero.
func (s *aroMachinePoolService) observeNodes(ctx context.Context, nodePool, hcpCluster *unstructured.Unstructured) (bool, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.observeNodes")
	defer done()

	machinePool := s.scope.InfraMachinePool
	clusterClient, err := s.tracker.GetClient(ctx, util.ObjectKey(s.scope.Cluster))
	if err != nil {
		return false, fmt.Errorf("failed to get the workload cluster client: %w", err)
	}

	azureName, _, _ := unstructured.NestedString(nodePool.Object, "spec", "azureName")
	if azureName == "" {
		azureName = nodePool.GetName()
	}
	prefix, err := s.baseDomainPrefix(ctx, hcpCluster)
	if err != nil {
		return false, err
	}
	hypershiftNodePoolName := prefix + "-" + azureName

	nodes := &corev1.NodeList{}
	if err := clusterClient.List(ctx, nodes, client.MatchingLabels(expectedNodeLabels(hypershiftNodePoolName))); err != nil {
		return false, fmt.Errorf("failed to list the nodes of HyperShift NodePool %s: %w", hypershiftNodePoolName, err)
	}
	providerIDs := make([]string, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		if node.Spec.ProviderID != "" {
			providerIDs = append(providerIDs, node.Spec.ProviderID)
		}
	}
	if pending := len(nodes.Items) - len(providerIDs); pending > 0 {
		log.V(4).Info("waiting for the provider IDs of nodes", "hypershiftNodePool", hypershiftNodePoolName, "pending", pending)
		setMachinePoolNotReady(machinePool, waitingForNodesReason,
			fmt.Sprintf("%d of %d nodes of HyperShift NodePool %s have no provider ID yet", pending, len(nodes.Items), hypershiftNodePoolName))
		return false, nil
	}

	// Prevent a different order from updating the spec.
	slices.Sort(providerIDs)
	machinePool.Spec.ProviderIDList = providerIDs
	replicas := int32(len(providerIDs))
	machinePool.Status.Replicas = replicas
	log.V(4).Info("observed workload cluster nodes", "hypershiftNodePool", hypershiftNodePoolName, "replicas", replicas)

	if s.scope.MachinePool.Annotations[clusterv1.ReplicasManagedByAnnotation] == infrav2exp.ReplicasManagedByARO {
		// ARO autoscales the node pool, so the MachinePool replicas follow the nodes.
		s.scope.MachinePool.Spec.Replicas = ptr.To(replicas)
		return true, nil
	}
	if desired := s.scope.MachinePool.Spec.Replicas; desired != nil && *desired != replicas {
		setMachinePoolNotReady(machinePool, waitingForNodesReason,
			fmt.Sprintf("HyperShift NodePool %s has %d of %d nodes", hypershiftNodePoolName, replicas, *desired))
		return false, nil
	}
	return true, nil
}

// baseDomainPrefix returns the baseDomainPrefix of the HcpOpenShiftCluster, which may differ from its Azure name when
// set in spec.properties.dns. It falls back to the Azure name until the HcpOpenShiftCluster reports it.
func (s *aroMachinePoolService) baseDomainPrefix(ctx context.Context, desired *unstructured.Unstructured) (string, error) {
	azureName, _, _ := unstructured.NestedString(desired.Object, "spec", "azureName")
	if azureName == "" {
		azureName = desired.GetName()
	}
	hcpCluster := &unstructured.Unstructured{}
	hcpCluster.SetGroupVersionKind(desired.GroupVersionKind())
	err := s.kubeclient.Get(ctx, client.ObjectKey{Namespace: s.scope.InfraMachinePool.Namespace, Name: desired.GetName()}, hcpCluster)
	if apierrors.IsNotFound(err) {
		return azureName, nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get HcpOpenShiftCluster %s: %w", desired.GetName(), err)
	}
	if prefix, _, _ := unstructured.NestedString(hcpCluster.Object, statusField, "properties", "dns", "baseDomainPrefix"); prefix != "" {
		return prefix, nil
	}
	return azureName, nil
}

// expectedNodeLabels returns the labels used to match workload cluster nodes to an ARO-HCP node pool. The
// nodePoolName is the HyperShift NodePool name, <baseDomainPrefix>-<azureName>, which HyperShift truncates to the
// maximum length of a label value.
func expectedNodeLabels(nodePoolName string) map[string]string {
	if len(nodePoolName) > validation.LabelValueMaxLength {
		nodePoolName = nodePoolName[:validation.LabelValueMaxLength]
	}
	return map[string]string{
		scope.HypershiftNodePoolLabelKey: nodePoolName,
	}
}
