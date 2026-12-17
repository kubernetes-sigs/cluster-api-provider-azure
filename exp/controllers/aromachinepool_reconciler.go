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
	nodePoolNotFoundReason       = "NodePoolNotFound"
	waitingForResourcesReason    = "WaitingForResources"
)

var (
	errUnsupportedMachinePoolResource = errors.New("unsupported AROMachinePool resource")
	errNoHcpOpenShiftClusterInSpec    = errors.New("the AROControlPlane has no " + aroHCPGroup + " " + scope.HcpClusterKindName + " in spec.resources")
)

// machinePoolService reconciles the ASO resources of an AROMachinePool.
type machinePoolService interface {
	// Reconcile applies the resources once the HcpOpenShiftCluster of controlPlane is ready, and observes the node pool.
	Reconcile(ctx context.Context, controlPlane *cplane.AROControlPlane) error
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
func (s *aroMachinePoolService) Reconcile(ctx context.Context, controlPlane *cplane.AROControlPlane) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.Reconcile")
	defer done()

	desiredNodePool, err := s.validatedNodePool(ctx)
	if err != nil {
		return err
	}
	hcpCluster, err := desiredHcpOpenShiftCluster(ctx, controlPlane)
	if err != nil {
		return err
	}

	// The node pool is created once the HcpOpenShiftCluster is ready. An existing node pool keeps being reconciled.
	if !conditions.IsTrue(controlPlane, cplane.HcpClusterReadyCondition) {
		exists, err := s.exists(ctx, desiredNodePool)
		if err != nil {
			return err
		}
		if !exists {
			log.V(4).Info("waiting for the HcpOpenShiftCluster to be ready before creating the node pool", "hcpOpenShiftCluster", hcpCluster.GetName())
			s.setNotReady(waitingForControlPlaneReason, fmt.Sprintf("Waiting for HcpOpenShiftCluster %s to be ready", hcpCluster.GetName()))
			return nil
		}
	}

	resources, err := mutators.ApplyMutators(ctx, s.scope.InfraMachinePool.Spec.Resources,
		mutators.SetHcpOpenShiftNodePoolDefaults(hcpCluster.GetName(), s.scope.MachinePool),
		mutators.SetResourceTags(s.scope.Cluster.Name, s.scope.InfraMachinePool.CreationTimestamp.Time),
	)
	if err != nil {
		return fmt.Errorf("failed to apply mutators: %w", err)
	}
	if err := s.newResourceReconciler(s.scope.InfraMachinePool, resources).Reconcile(ctx); err != nil {
		return fmt.Errorf("failed to reconcile ASO resources: %w", err)
	}

	nodePoolReady, err := s.observeNodePool(ctx, desiredNodePool, hcpCluster)
	if err != nil {
		return err
	}

	switch {
	case !nodePoolReady:
		// observeNodePool explains why in the NodePoolReady condition.
		condition := conditions.Get(s.scope.InfraMachinePool, infrav2exp.NodePoolReadyCondition)
		s.setNotReady(condition.Reason, condition.Message)
	case !resourcesReady(s.scope.InfraMachinePool):
		s.setNotReady(waitingForResourcesReason, "Waiting for the ASO resources to be ready")
	default:
		s.scope.InfraMachinePool.Status.Ready = true
		// Per the CAPI v1beta2 contract, Provisioned stays true once the machine pool was provisioned.
		s.scope.InfraMachinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(true)}
		conditions.Set(s.scope.InfraMachinePool, metav1.Condition{
			Type:   infrav2exp.AROMachinePoolReadyCondition,
			Status: metav1.ConditionTrue,
			Reason: scope.ProvisioningStateSucceeded,
		})
	}
	return nil
}

// Pause implements machinePoolService.
func (s *aroMachinePoolService) Pause(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.Pause")
	defer done()

	if _, err := s.validatedNodePool(ctx); err != nil {
		return err
	}
	resources, err := mutators.ToUnstructured(ctx, s.scope.InfraMachinePool.Spec.Resources)
	if err != nil {
		return fmt.Errorf("failed to convert resources to unstructured: %w", err)
	}
	if err := s.newResourceReconciler(s.scope.InfraMachinePool, resources).Pause(ctx); err != nil {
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
		s.setNotReady(invalidResourcesReason, err.Error())
		return nil, reconcile.TerminalError(err)
	}
	return resources[0], nil
}

// desiredHcpOpenShiftCluster returns the HcpOpenShiftCluster in the spec.resources of controlPlane. Its name, not the
// CAPI Cluster name, is the owner of the node pool.
func desiredHcpOpenShiftCluster(ctx context.Context, controlPlane *cplane.AROControlPlane) (*unstructured.Unstructured, error) {
	resources, err := mutators.ToUnstructured(ctx, controlPlane.Spec.Resources)
	if err != nil {
		return nil, fmt.Errorf("failed to convert the AROControlPlane resources to unstructured: %w", err)
	}
	if hcpCluster := findResource(resources, scope.HcpClusterKindName); hcpCluster != nil {
		return hcpCluster, nil
	}
	return nil, reconcile.TerminalError(errNoHcpOpenShiftClusterInSpec)
}

// setNotReady marks the machine pool not ready, explaining why in the AROMachinePoolReady condition.
func (s *aroMachinePoolService) setNotReady(reason, message string) {
	machinePool := s.scope.InfraMachinePool
	machinePool.Status.Ready = false
	if machinePool.Status.Initialization == nil {
		machinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(false)}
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

// observeNodePool copies the status of the node pool to the machine pool, populates the provider IDs from the
// workload cluster nodes and sets the NodePoolReady condition. It reports whether the node pool is ready for its
// current generation. A missing API for its kind is an error, not a missing node pool.
func (s *aroMachinePoolService) observeNodePool(ctx context.Context, desired, hcpCluster *unstructured.Unstructured) (bool, error) {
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
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get HcpOpenShiftClustersNodePool %s: %w", desired.GetName(), err)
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
	// With ARO autoscaling, the node pool status has no replica count, so the MachinePool replicas are used until
	// the nodes are counted below.
	if replicas, found, _ := unstructured.NestedInt64(nodePool.Object, statusField, "properties", "replicas"); found {
		machinePool.Status.Replicas = int32(replicas)
	} else if s.scope.MachinePool.Spec.Replicas != nil {
		machinePool.Status.Replicas = *s.scope.MachinePool.Spec.Replicas
	}

	if err := s.observeNodes(ctx, nodePool, hcpCluster); err != nil {
		return false, err
	}

	ready, condition := asoReadyCondition(nodePool)
	if ready {
		conditions.Set(machinePool, metav1.Condition{
			Type:   infrav2exp.NodePoolReadyCondition,
			Status: metav1.ConditionTrue,
			Reason: scope.ProvisioningStateSucceeded,
		})
		return true, nil
	}
	reason, message := asoNotReadyCondition(nodePool, condition, "HcpOpenShiftClustersNodePool is not yet ready")
	conditions.Set(machinePool, metav1.Condition{
		Type:    infrav2exp.NodePoolReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	return false, nil
}

// observeNodes sets the provider IDs and the replica count of the machine pool from the workload cluster nodes of the
// node pool. HyperShift labels them with <baseDomainPrefix>-<azureName> of the node pool. The workload cluster isn't
// reachable before the control plane is ready, so failing to reach it or to list its nodes isn't an error.
func (s *aroMachinePoolService) observeNodes(ctx context.Context, nodePool, hcpCluster *unstructured.Unstructured) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroMachinePoolService.observeNodes")
	defer done()

	clusterClient, err := s.tracker.GetClient(ctx, util.ObjectKey(s.scope.Cluster))
	if err != nil {
		log.V(4).Info("failed to get workload cluster client", "error", err)
		return nil
	}

	azureName, _, _ := unstructured.NestedString(nodePool.Object, "spec", "azureName")
	if azureName == "" {
		azureName = nodePool.GetName()
	}
	prefix, err := s.baseDomainPrefix(ctx, hcpCluster)
	if err != nil {
		return err
	}
	hypershiftNodePoolName := prefix + "-" + azureName

	nodes := &corev1.NodeList{}
	if err := clusterClient.List(ctx, nodes, client.MatchingLabels(expectedNodeLabels(hypershiftNodePoolName))); err != nil {
		log.V(4).Info("failed to list nodes in workload cluster", "error", err)
		return nil
	}
	providerIDs := make([]string, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		if node.Spec.ProviderID == "" {
			log.V(4).Info("node does not have a providerID yet", "nodeName", node.Name)
			continue
		}
		providerIDs = append(providerIDs, node.Spec.ProviderID)
	}
	// Prevent a different order from updating the spec.
	slices.Sort(providerIDs)
	s.scope.InfraMachinePool.Spec.ProviderIDList = providerIDs

	if currentReplicas := int32(len(providerIDs)); currentReplicas > 0 {
		s.scope.InfraMachinePool.Status.Replicas = currentReplicas
		// With ARO autoscaling, the MachinePool replicas follow the nodes, so CAPI doesn't report scaling.
		if _, autoscaling := s.scope.MachinePool.Annotations[clusterv1.ReplicasManagedByAnnotation]; autoscaling {
			s.scope.MachinePool.Spec.Replicas = &currentReplicas
		}
	}
	log.V(4).Info("populated providerIDList from workload cluster nodes", "hypershiftNodePool", hypershiftNodePoolName, "providerIDCount", len(providerIDs))
	return nil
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
// nodePoolName is the HyperShift NodePool name, <baseDomainPrefix>-<azureName>.
func expectedNodeLabels(nodePoolName string) map[string]string {
	if len(nodePoolName) > validation.LabelValueMaxLength {
		nodePoolName = nodePoolName[:validation.LabelValueMaxLength]
	}
	return map[string]string{
		scope.HypershiftNodePoolLabelKey: nodePoolName,
	}
}
