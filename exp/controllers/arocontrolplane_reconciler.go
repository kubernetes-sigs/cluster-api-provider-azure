/*
Copyright 2019 The Kubernetes Authors.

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
	"strings"

	asoconditions "github.com/Azure/azure-service-operator/v2/pkg/genruntime/conditions"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav1exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/mutators"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

const (
	// kubeconfigFieldManager is the field manager CAPZ applies the CAPI kubeconfig Secret with.
	kubeconfigFieldManager = "capz-manager"
	// aroHCPGroup is the ASO API group of the ARO HCP resources.
	aroHCPGroup = "redhatopenshift.azure.com"
	// hcpOpenShiftClustersExternalAuthKind is the kind of the ASO HcpOpenShiftClustersExternalAuth resource.
	hcpOpenShiftClustersExternalAuthKind = "HcpOpenShiftClustersExternalAuth"
	// statusField is the status field of the ASO ARO HCP resources.
	statusField = "status"
	// hcpOpenShiftClustersNodePoolListKind is the list kind of the ASO HcpOpenShiftClustersNodePool resource.
	hcpOpenShiftClustersNodePoolListKind = "HcpOpenShiftClustersNodePoolList"

	// Reasons for the conditions of an AROControlPlane.
	provisioningReason                = "Provisioning"
	invalidResourcesReason            = "InvalidResources"
	hcpOpenShiftClusterNotFoundReason = "HcpOpenShiftClusterNotFound"
	waitingForNodePoolReason          = "WaitingForNodePool"
	externalAuthNotFoundReason        = "ResourceNotFound"
	getResourceFailedReason           = "GetResourceFailed"
	staleConditionReason              = "Reconciling"
)

var errUnsupportedControlPlaneResource = errors.New("unsupported AROControlPlane resource")

// aroControlPlaneResourceKinds are the ASO kinds an AROControlPlane may manage through spec.resources.
var aroControlPlaneResourceKinds = []schema.GroupKind{
	{Group: aroHCPGroup, Kind: scope.HcpClusterKindName},
	{Group: aroHCPGroup, Kind: hcpOpenShiftClustersExternalAuthKind},
}

// aroControlPlaneService is the reconciler called by the AROControlPlane controller.
type aroControlPlaneService struct {
	scope                 *scope.AROControlPlaneScope
	Reconcile             func(context.Context) error
	Pause                 func(context.Context) error
	Delete                func(context.Context) error
	kubeclient            client.Client
	newResourceReconciler func(*cplane.AROControlPlane, []*unstructured.Unstructured) resourceReconciler

	// The observations of the last Reconcile, in the order they gate the readiness of the control plane.

	// infrastructureReady is set when the AROCluster infrastructure is ready and the resources were applied.
	// infrastructureMessage explains why it isn't.
	infrastructureReady   bool
	infrastructureMessage string
	// hcpClusterReady is set when the HcpOpenShiftCluster reports Ready=True for its current generation.
	hcpClusterReady bool
	// kubeconfigReady is set when the CAPI kubeconfig Secret was written from a usable kubeconfig.
	kubeconfigReady bool
}

// newAROControlPlaneService populates all the services based on input scope.
func newAROControlPlaneService(scope *scope.AROControlPlaneScope) *aroControlPlaneService {
	acs := &aroControlPlaneService{
		kubeclient: scope.Client,
		scope:      scope,
		newResourceReconciler: func(controlPlane *cplane.AROControlPlane, resources []*unstructured.Unstructured) resourceReconciler {
			return controllers.NewResourceReconciler(scope.Client, resources, controlPlane, nil)
		},
	}
	acs.Reconcile = acs.reconcile
	acs.Pause = acs.pause
	acs.Delete = acs.delete

	return acs
}

// pause pauses the AROControlPlane resources.
func (s *aroControlPlaneService) pause(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.Pause")
	defer done()

	resources, err := s.validatedResources(ctx)
	if err != nil {
		return err
	}
	return s.newResourceReconciler(s.scope.ControlPlane, resources).Pause(ctx)
}

// delete deletes the AROControlPlane resources. The controller waits until Status.Resources is empty.
func (s *aroControlPlaneService) delete(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.Delete")
	defer done()

	// The resource reconciler discovers the owned resources through the recorded kinds, so it runs even when
	// spec.resources is empty. The desired resources let it distinguish a skip reconcile policy the user set, which it
	// keeps, from a pause by an earlier CAPZ version, which it removes so that ASO deletes the resource in Azure.
	// Without them, it keeps both.
	desired := controllers.DesiredResourcesForDelete(ctx, s.scope.ControlPlane.Spec.Resources)
	if err := s.newResourceReconciler(s.scope.ControlPlane, desired).Delete(ctx); err != nil {
		return fmt.Errorf("failed to delete ASO resources: %w", err)
	}
	return nil
}

// validatedResources converts spec.resources and enforces their contract before any of them is written or paused:
// each entry must be an HcpOpenShiftCluster or an HcpOpenShiftClustersExternalAuth and, if it sets a namespace, use
// the AROControlPlane's namespace. The shared resource reconciler runs with CAPZ-wide permissions, so the controller
// doesn't rely on its own RBAC to limit what it writes. A violation is reported in the AROControlPlaneValid condition
// and returned as a terminal error, as it requires a spec change.
func (s *aroControlPlaneService) validatedResources(ctx context.Context) ([]*unstructured.Unstructured, error) {
	controlPlane := s.scope.ControlPlane
	resources, err := mutators.ToUnstructured(ctx, controlPlane.Spec.Resources)
	if err != nil {
		return nil, fmt.Errorf("failed to convert resources to unstructured: %w", err)
	}

	var errs []error
	for i, resource := range resources {
		gk := resource.GroupVersionKind().GroupKind()
		if !isSupportedAROControlPlaneResource(gk) {
			errs = append(errs, fmt.Errorf("%w: spec.resources[%d] is a %s, supported kinds are %s", errUnsupportedControlPlaneResource, i, gk, supportedAROControlPlaneResourceKinds()))
			continue
		}
		if ns := resource.GetNamespace(); ns != "" && ns != controlPlane.Namespace {
			errs = append(errs, fmt.Errorf("%w: spec.resources[%d] %s %s must be in namespace %q, not %q", errUnsupportedControlPlaneResource, i, gk, resource.GetName(), controlPlane.Namespace, ns))
		}
	}
	if err := errors.Join(errs...); err != nil {
		conditions.Set(controlPlane, metav1.Condition{
			Type:    cplane.AROControlPlaneValidCondition,
			Status:  metav1.ConditionFalse,
			Reason:  invalidResourcesReason,
			Message: err.Error(),
		})
		return nil, reconcile.TerminalError(err)
	}
	conditions.Set(controlPlane, metav1.Condition{
		Type:   cplane.AROControlPlaneValidCondition,
		Status: metav1.ConditionTrue,
		Reason: scope.ProvisioningStateSucceeded,
	})
	return resources, nil
}

func isSupportedAROControlPlaneResource(gk schema.GroupKind) bool {
	for _, supported := range aroControlPlaneResourceKinds {
		if gk == supported {
			return true
		}
	}
	return false
}

func supportedAROControlPlaneResourceKinds() string {
	kinds := make([]string, 0, len(aroControlPlaneResourceKinds))
	for _, gk := range aroControlPlaneResourceKinds {
		kinds = append(kinds, gk.String())
	}
	return strings.Join(kinds, ", ")
}

// reconcile applies the resources once the AROCluster infrastructure is ready, observes the HcpOpenShiftCluster and
// its ExternalAuths, and writes the CAPI kubeconfig Secret. It records what it observed in infrastructureReady,
// hcpClusterReady and kubeconfigReady.
func (s *aroControlPlaneService) reconcile(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.Reconcile")
	defer done()

	if _, err := s.validatedResources(ctx); err != nil {
		return err
	}

	// The HcpOpenShiftCluster references the networking, identities and role assignments of the AROCluster, so it's
	// only applied once they're ready.
	var err error
	s.infrastructureReady, s.infrastructureMessage, err = s.observeInfrastructure(ctx)
	if err != nil {
		return err
	}
	if !s.infrastructureReady {
		log.V(4).Info("waiting for the AROCluster infrastructure", "reason", s.infrastructureMessage)
		return nil
	}

	// ASO resolves ConfigMap references (for example activeKey.nameFromConfig/versionFromConfig exported by a
	// VaultKey) and retries while they are unavailable, so CAPZ applies the resources without waiting for them.
	resources, err := mutators.ApplyMutators(ctx, s.scope.ControlPlane.Spec.Resources,
		mutators.SetHcpOpenShiftClusterDefaults(s.scope.Cluster),
		mutators.SetHcpOpenShiftResourceTags(s.scope.Cluster.Name, s.scope.ControlPlane.CreationTimestamp.Time),
	)
	if err != nil {
		return fmt.Errorf("failed to apply mutators: %w", err)
	}
	hcpCluster := findResource(resources, scope.HcpClusterKindName)
	if hcpCluster == nil {
		return reconcile.TerminalError(mutators.ErrNoHcpOpenShiftClusterDefined)
	}
	externalAuths := filterResources(resources, hcpOpenShiftClustersExternalAuthKind)

	// An ExternalAuth can only be created once the cluster has a ready node pool, so a new one is deferred until then.
	// One that already exists is kept, so a temporary node pool failure doesn't delete it.
	resources, deferred, err := s.deferNewExternalAuths(ctx, resources, hcpCluster)
	if err != nil {
		return err
	}

	if err := s.newResourceReconciler(s.scope.ControlPlane, resources).Reconcile(ctx); err != nil {
		return fmt.Errorf("failed to reconcile ASO resources: %w", err)
	}

	found, err := s.observeHcpOpenShiftCluster(ctx, hcpCluster)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	s.setExternalAuthCondition(ctx, externalAuths, deferred)

	s.kubeconfigReady, err = s.reconcileKubeconfig(ctx, hcpCluster)
	if err != nil {
		return fmt.Errorf("failed to reconcile kubeconfig: %w", err)
	}
	return nil
}

func findResource(resources []*unstructured.Unstructured, kind string) *unstructured.Unstructured {
	if found := filterResources(resources, kind); len(found) > 0 {
		return found[0]
	}
	return nil
}

func filterResources(resources []*unstructured.Unstructured, kind string) []*unstructured.Unstructured {
	var found []*unstructured.Unstructured
	for _, resource := range resources {
		if gk := resource.GroupVersionKind().GroupKind(); gk.Group == aroHCPGroup && gk.Kind == kind {
			found = append(found, resource)
		}
	}
	return found
}

// observeInfrastructure reports whether the AROCluster infrastructure is ready, and why not.
func (s *aroControlPlaneService) observeInfrastructure(ctx context.Context) (bool, string, error) {
	aroCluster := &infrav1exp.AROCluster{}
	key := client.ObjectKey{Namespace: s.scope.Cluster.Namespace, Name: s.scope.Cluster.Spec.InfrastructureRef.Name}
	err := s.kubeclient.Get(ctx, key, aroCluster)
	if apierrors.IsNotFound(err) {
		return false, fmt.Sprintf("AROCluster %s doesn't exist", key.Name), nil
	}
	if err != nil {
		return false, "", fmt.Errorf("failed to get AROCluster %s: %w", key, err)
	}

	// An AROCluster without resources has no infrastructure to wait for.
	if len(aroCluster.Spec.Resources) == 0 {
		return true, "", nil
	}
	condition := conditions.Get(aroCluster, infrav1exp.ResourcesReadyCondition)
	switch {
	case condition == nil:
		return false, fmt.Sprintf("AROCluster %s doesn't report %s yet", key.Name, infrav1exp.ResourcesReadyCondition), nil
	case condition.Status != metav1.ConditionTrue:
		return false, fmt.Sprintf("AROCluster %s infrastructure isn't ready: %s", key.Name, condition.Message), nil
	}
	return true, "", nil
}

// deferNewExternalAuths removes the ExternalAuths that don't exist yet from resources while the HcpOpenShiftCluster
// has no ready node pool. It reports whether it removed any.
func (s *aroControlPlaneService) deferNewExternalAuths(ctx context.Context, resources []*unstructured.Unstructured, hcpCluster *unstructured.Unstructured) ([]*unstructured.Unstructured, bool, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.deferNewExternalAuths")
	defer done()

	if len(filterResources(resources, hcpOpenShiftClustersExternalAuthKind)) == 0 {
		return resources, false, nil
	}
	ready, err := s.hasReadyNodePool(ctx, hcpCluster)
	if err != nil || ready {
		return resources, false, err
	}

	kept := make([]*unstructured.Unstructured, 0, len(resources))
	deferred := false
	for _, resource := range resources {
		if gk := resource.GroupVersionKind().GroupKind(); gk.Group != aroHCPGroup || gk.Kind != hcpOpenShiftClustersExternalAuthKind {
			kept = append(kept, resource)
			continue
		}
		exists, err := s.exists(ctx, resource)
		if err != nil {
			return nil, false, err
		}
		if exists {
			kept = append(kept, resource)
			continue
		}
		log.V(4).Info("deferring the ExternalAuth until a node pool is ready", "name", resource.GetName())
		deferred = true
	}
	return kept, deferred, nil
}

// hasReadyNodePool reports whether a node pool of the HcpOpenShiftCluster is ready. Node pools of other
// HcpOpenShiftClusters in the namespace don't count.
func (s *aroControlPlaneService) hasReadyNodePool(ctx context.Context, hcpCluster *unstructured.Unstructured) (bool, error) {
	nodePools := &unstructured.UnstructuredList{}
	nodePools.SetGroupVersionKind(hcpCluster.GroupVersionKind().GroupVersion().WithKind(hcpOpenShiftClustersNodePoolListKind))
	if err := s.kubeclient.List(ctx, nodePools, client.InNamespace(s.scope.ControlPlane.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list HcpOpenShiftClustersNodePools: %w", err)
	}
	for i := range nodePools.Items {
		nodePool := &nodePools.Items[i]
		if owner, _, _ := unstructured.NestedString(nodePool.Object, "spec", "owner", "name"); owner != hcpCluster.GetName() {
			continue
		}
		if ready, _ := asoReadyCondition(nodePool); ready {
			return true, nil
		}
	}
	return false, nil
}

// exists reports whether the resource exists. Only NotFound means it doesn't: any other error is returned.
func (s *aroControlPlaneService) exists(ctx context.Context, resource *unstructured.Unstructured) (bool, error) {
	live := &metav1.PartialObjectMetadata{}
	live.SetGroupVersionKind(resource.GroupVersionKind())
	err := s.kubeclient.Get(ctx, client.ObjectKey{Namespace: s.scope.ControlPlane.Namespace, Name: resource.GetName()}, live)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get %s %s: %w", resource.GetKind(), resource.GetName(), err)
	}
	return true, nil
}

// asoReadyCondition returns whether the ASO resource is ready and its Ready condition, if any. A Ready=True
// condition only counts when ASO observed the current generation, so a condition from a previous spec doesn't
// report success right after an update.
func asoReadyCondition(u *unstructured.Unstructured) (bool, *asoconditions.Condition) {
	statusConditions, _, _ := unstructured.NestedSlice(u.Object, statusField, "conditions")
	for _, el := range statusConditions {
		m, ok := el.(map[string]interface{})
		if !ok {
			continue
		}
		if conditionType, _, _ := unstructured.NestedString(m, "type"); conditionType != asoconditions.ConditionTypeReady {
			continue
		}
		condition := &asoconditions.Condition{Type: asoconditions.ConditionTypeReady}
		status, _, _ := unstructured.NestedString(m, "status")
		condition.Status = metav1.ConditionStatus(status)
		condition.Reason, _, _ = unstructured.NestedString(m, "reason")
		condition.Message, _, _ = unstructured.NestedString(m, "message")
		severity, _, _ := unstructured.NestedString(m, "severity")
		condition.Severity = asoconditions.ConditionSeverity(severity)
		condition.ObservedGeneration, _, _ = unstructured.NestedInt64(m, "observedGeneration")
		return condition.Status == metav1.ConditionTrue && condition.ObservedGeneration >= u.GetGeneration(), condition
	}
	return false, nil
}

// asoNotReadyCondition maps the Ready condition of an ASO resource that isn't ready to the reason and message of a
// CAPZ condition, with the severity of an ASO warning or error in the message.
func asoNotReadyCondition(u *unstructured.Unstructured, condition *asoconditions.Condition, defaultMessage string) (string, string) {
	if condition == nil {
		return provisioningReason, defaultMessage
	}
	if condition.Status == metav1.ConditionTrue {
		return staleConditionReason, fmt.Sprintf("waiting for ASO to reconcile generation %d of %s %s", u.GetGeneration(), u.GetKind(), u.GetName())
	}
	reason, message := provisioningReason, defaultMessage
	if condition.Reason != "" {
		reason = condition.Reason
	}
	if condition.Message != "" {
		message = condition.Message
	}
	if condition.Severity == asoconditions.ConditionSeverityError || condition.Severity == asoconditions.ConditionSeverityWarning {
		message = fmt.Sprintf("[%s] %s", condition.Severity, message)
	}
	return reason, message
}

// observeHcpOpenShiftCluster copies the status of the HcpOpenShiftCluster to the control plane and sets the
// HcpClusterReady condition. It reports whether the HcpOpenShiftCluster exists. A missing API for its kind is an
// error, not a missing HcpOpenShiftCluster.
func (s *aroControlPlaneService) observeHcpOpenShiftCluster(ctx context.Context, desired *unstructured.Unstructured) (bool, error) {
	controlPlane := s.scope.ControlPlane
	hcpCluster := &unstructured.Unstructured{}
	hcpCluster.SetGroupVersionKind(desired.GroupVersionKind())
	err := s.kubeclient.Get(ctx, client.ObjectKey{Namespace: controlPlane.Namespace, Name: desired.GetName()}, hcpCluster)
	if apierrors.IsNotFound(err) {
		conditions.Set(controlPlane, metav1.Condition{
			Type:    cplane.HcpClusterReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  hcpOpenShiftClusterNotFoundReason,
			Message: fmt.Sprintf("HcpOpenShiftCluster %s does not exist yet", desired.GetName()),
		})
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get HcpOpenShiftCluster %s: %w", desired.GetName(), err)
	}

	for field, path := range map[*string]string{
		&controlPlane.Status.ID:         "status.id",
		&controlPlane.Status.ConsoleURL: "status.properties.console.url",
		&controlPlane.Status.APIURL:     "status.properties.api.url",
		&controlPlane.Status.Version:    "status.properties.version.id",
	} {
		if value, found, _ := unstructured.NestedString(hcpCluster.Object, strings.Split(path, ".")...); found && value != "" {
			*field = value
		}
	}

	ready, condition := asoReadyCondition(hcpCluster)
	s.hcpClusterReady = ready
	if ready {
		conditions.Set(controlPlane, metav1.Condition{
			Type:   cplane.HcpClusterReadyCondition,
			Status: metav1.ConditionTrue,
			Reason: scope.ProvisioningStateSucceeded,
		})
		return true, nil
	}
	reason, message := asoNotReadyCondition(hcpCluster, condition, "HcpOpenShiftCluster is not yet ready")
	conditions.Set(controlPlane, metav1.Condition{
		Type:    cplane.HcpClusterReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	return true, nil
}

// setExternalAuthCondition sets the ExternalAuthReady condition from all the ExternalAuths in spec.resources, and
// removes it when there are none. deferred reports that some are deferred until a node pool is ready.
func (s *aroControlPlaneService) setExternalAuthCondition(ctx context.Context, externalAuths []*unstructured.Unstructured, deferred bool) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.setExternalAuthCondition")
	defer done()

	controlPlane := s.scope.ControlPlane
	if len(externalAuths) == 0 {
		conditions.Delete(controlPlane, cplane.ExternalAuthReadyCondition)
		return
	}
	if deferred {
		conditions.Set(controlPlane, metav1.Condition{
			Type:    cplane.ExternalAuthReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  waitingForNodePoolReason,
			Message: "ExternalAuth creation deferred until at least one node pool is ready",
		})
		return
	}

	var notReady *metav1.Condition
	for _, desired := range externalAuths {
		externalAuth := &unstructured.Unstructured{}
		externalAuth.SetGroupVersionKind(desired.GroupVersionKind())
		err := s.kubeclient.Get(ctx, client.ObjectKey{Namespace: controlPlane.Namespace, Name: desired.GetName()}, externalAuth)
		if apierrors.IsNotFound(err) {
			if notReady == nil {
				notReady = &metav1.Condition{Reason: externalAuthNotFoundReason, Message: fmt.Sprintf("ExternalAuth resource %s not yet created", desired.GetName())}
			}
			continue
		}
		if err != nil {
			log.Error(err, "failed to get HcpOpenShiftClustersExternalAuth", "name", desired.GetName())
			conditions.Set(controlPlane, metav1.Condition{
				Type:    cplane.ExternalAuthReadyCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  getResourceFailedReason,
				Message: fmt.Sprintf("Failed to get ExternalAuth resource %s: %v", desired.GetName(), err),
			})
			return
		}
		ready, condition := asoReadyCondition(externalAuth)
		if !ready && notReady == nil {
			reason, message := asoNotReadyCondition(externalAuth, condition, "External authentication is being configured")
			notReady = &metav1.Condition{Reason: reason, Message: fmt.Sprintf("%s: %s", desired.GetName(), message)}
		}
	}

	if notReady != nil {
		conditions.Set(controlPlane, metav1.Condition{
			Type:    cplane.ExternalAuthReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  notReady.Reason,
			Message: notReady.Message,
		})
		return
	}
	conditions.Set(controlPlane, metav1.Condition{
		Type:   cplane.ExternalAuthReadyCondition,
		Status: metav1.ConditionTrue,
		Reason: scope.ProvisioningStateSucceeded,
	})
}

// kubeconfigSource returns the Secret and key ASO writes the HcpOpenShiftCluster credentials to, preferring the
// admin credentials. It's the source of the CAPI kubeconfig Secret, which CAPZ writes and owns, so the two must
// differ.
func (s *aroControlPlaneService) kubeconfigSource(hcpCluster *unstructured.Unstructured) (string, string, error) {
	for _, field := range []string{"adminCredentials", "userCredentials"} {
		name, _, err := unstructured.NestedString(hcpCluster.UnstructuredContent(), "spec", "operatorSpec", "secrets", field, "name")
		if err != nil {
			return "", "", err
		}
		if name == "" {
			continue
		}
		key, _, err := unstructured.NestedString(hcpCluster.UnstructuredContent(), "spec", "operatorSpec", "secrets", field, "key")
		if err != nil {
			return "", "", err
		}
		if key == "" {
			key = secret.KubeconfigDataName
		}
		if name == secret.Name(s.scope.ClusterName(), secret.Kubeconfig) {
			return "", "", reconcile.TerminalError(fmt.Errorf("HcpOpenShiftCluster %s spec.operatorSpec.secrets.%s.name cannot be %q: CAPZ writes that Secret from the credentials ASO creates, so ASO must write them to another Secret (for example %q)",
				hcpCluster.GetName(), field, name, mutators.HcpOpenShiftClusterKubeconfigSecretName(s.scope.ClusterName())))
		}
		return name, key, nil
	}
	return "", "", reconcile.TerminalError(fmt.Errorf("HcpOpenShiftCluster %s must define spec.operatorSpec.secrets.adminCredentials or userCredentials", hcpCluster.GetName()))
}

// reconcileKubeconfig writes the CAPI kubeconfig Secret <cluster>-kubeconfig from the credentials ASO writes for the
// HcpOpenShiftCluster. It reports whether the Secret was written from a usable kubeconfig: a missing or empty
// source Secret means ASO hasn't written the credentials yet, an unparsable kubeconfig or one without an API server
// is an error.
func (s *aroControlPlaneService) reconcileKubeconfig(ctx context.Context, hcpCluster *unstructured.Unstructured) (bool, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.reconcileKubeconfig")
	defer done()

	sourceName, sourceKey, err := s.kubeconfigSource(hcpCluster)
	if err != nil {
		return false, err
	}

	source := &corev1.Secret{}
	err = s.kubeclient.Get(ctx, client.ObjectKey{Namespace: s.scope.ControlPlane.Namespace, Name: sourceName}, source)
	if apierrors.IsNotFound(err) {
		log.V(4).Info("waiting for ASO to write the HcpOpenShiftCluster credentials", "secret", sourceName)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get Secret %s with the HcpOpenShiftCluster credentials: %w", sourceName, err)
	}
	kubeconfigData := source.Data[sourceKey]
	if len(kubeconfigData) == 0 {
		log.V(4).Info("waiting for ASO to write the HcpOpenShiftCluster credentials", "secret", sourceName, "key", sourceKey)
		return false, nil
	}

	kubeconfig, err := clientcmd.Load(kubeconfigData)
	if err != nil {
		return false, fmt.Errorf("failed to parse the kubeconfig in Secret %s key %s: %w", sourceName, sourceKey, err)
	}
	// The kubeconfig is copied as it is. The ARO HCP admin kubeconfig has no CA data, because the API server
	// certificate is publicly trusted, so clients verify it with the system trust store.
	hasServer := false
	for _, cluster := range kubeconfig.Clusters {
		if cluster != nil && cluster.Server != "" {
			hasServer = true
			break
		}
	}
	if !hasServer {
		return false, fmt.Errorf("the kubeconfig in Secret %s key %s has no cluster with an API server", sourceName, sourceKey)
	}

	kubeconfigSecret := s.scope.MakeEmptyKubeConfigSecret()
	kubeconfigSecret.TypeMeta = metav1.TypeMeta{APIVersion: corev1.SchemeGroupVersion.Identifier(), Kind: "Secret"}
	kubeconfigSecret.Data = map[string][]byte{secret.KubeconfigDataName: kubeconfigData}
	unstructuredMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&kubeconfigSecret)
	if err != nil {
		return false, err
	}
	err = s.kubeclient.Apply(ctx, client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: unstructuredMap}), client.FieldOwner(kubeconfigFieldManager), client.ForceOwnership)
	if err != nil {
		return false, fmt.Errorf("failed to apply the kubeconfig Secret %s: %w", kubeconfigSecret.Name, err)
	}

	log.V(4).Info("reconciled kubeconfig secret", "source", sourceName)
	return true, nil
}
