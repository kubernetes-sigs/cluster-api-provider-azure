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
	"fmt"
	"strings"
	"time"

	asoredhatopenshiftv1hub "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview/storage"
	asoconditions "github.com/Azure/azure-service-operator/v2/pkg/genruntime/conditions"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav1exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/pkg/mutators"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

const (
	// provisioningReason is used as a generic reason for resources being provisioned.
	provisioningReason = "Provisioning"
	// pauseValue is the value used for ASO pause annotations.
	pauseValue = "true"
	// hcpOpenShiftClustersExternalAuthKind is the kind name for HcpOpenShiftClustersExternalAuth resources.
	hcpOpenShiftClustersExternalAuthKind = "HcpOpenShiftClustersExternalAuth"
)

// aroControlPlaneService is the reconciler called by the AROControlPlane controller.
type aroControlPlaneService struct {
	scope                 *scope.AROControlPlaneScope
	Reconcile             func(context.Context) error
	Pause                 func(context.Context) error
	Delete                func(context.Context) error
	kubeclient            client.Client
	newResourceReconciler func(*cplane.AROControlPlane, []*unstructured.Unstructured) resourceReconciler

	// kubeconfigReady is set by Reconcile when the CAPI kubeconfig Secret was written from a usable kubeconfig.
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

// Reconcile reconciles the AROControlPlane using resources mode.
func (s *aroControlPlaneService) reconcile(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.Reconcile")
	defer done()

	log.Info("Using resources mode for AROControlPlane reconciliation")
	return s.reconcileResources(ctx)
}

// Pause pauses the AROControlPlane resources.
func (s *aroControlPlaneService) pause(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.Pause")
	defer done()

	resources, err := mutators.ToUnstructured(ctx, s.scope.ControlPlane.Spec.Resources)
	if err != nil {
		return errors.Wrap(err, "failed to convert resources to unstructured")
	}

	resourceReconciler := s.newResourceReconciler(s.scope.ControlPlane, resources)
	return resourceReconciler.Pause(ctx)
}

// Delete deletes the AROControlPlane resources.
func (s *aroControlPlaneService) delete(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.Delete")
	defer done()

	log.V(4).Info("Using resources mode for AROControlPlane deletion")
	return s.deleteResources(ctx)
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
	hasServer := false
	for name, cluster := range kubeconfig.Clusters {
		if cluster == nil || cluster.Server == "" {
			continue
		}
		hasServer = true
		if len(cluster.CertificateAuthorityData) == 0 && cluster.CertificateAuthority == "" {
			// The ARO HCP admin kubeconfig doesn't include the API server CA.
			log.V(4).Info("no CA data in the kubeconfig, setting insecure-skip-tls-verify", "cluster", name, "server", cluster.Server)
			cluster.InsecureSkipTLSVerify = true
		}
	}
	if !hasServer {
		return false, fmt.Errorf("the kubeconfig in Secret %s key %s has no cluster with an API server", sourceName, sourceKey)
	}
	if err := s.reconcileClusterCA(ctx, kubeconfig); err != nil {
		return false, err
	}

	kubeconfigData, err = clientcmd.Write(*kubeconfig)
	if err != nil {
		return false, fmt.Errorf("failed to serialize the kubeconfig: %w", err)
	}

	kubeconfigSecret := s.scope.MakeEmptyKubeConfigSecret()
	kubeconfigSecret.TypeMeta = metav1.TypeMeta{APIVersion: corev1.SchemeGroupVersion.Identifier(), Kind: "Secret"}
	kubeconfigSecret.Data = map[string][]byte{secret.KubeconfigDataName: kubeconfigData}
	unstructuredMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&kubeconfigSecret)
	if err != nil {
		return false, err
	}
	err = s.kubeclient.Apply(ctx, client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: unstructuredMap}), client.FieldOwner("capz-manager"), client.ForceOwnership)
	if err != nil {
		return false, fmt.Errorf("failed to apply the kubeconfig Secret %s: %w", kubeconfigSecret.Name, err)
	}

	log.V(4).Info("reconciled kubeconfig secret", "source", sourceName)
	return true, nil
}

// reconcileClusterCA writes the cluster CA Secret when the kubeconfig's current cluster includes CA data.
func (s *aroControlPlaneService) reconcileClusterCA(ctx context.Context, kubeconfig *clientcmdapi.Config) error {
	currentContext := kubeconfig.CurrentContext
	if currentContext == "" && len(kubeconfig.Contexts) == 1 {
		for name := range kubeconfig.Contexts {
			currentContext = name
		}
	}
	kubeContext := kubeconfig.Contexts[currentContext]
	if kubeContext == nil {
		return nil
	}
	cluster := kubeconfig.Clusters[kubeContext.Cluster]
	if cluster == nil || len(cluster.CertificateAuthorityData) == 0 {
		return nil
	}

	caSecret := s.scope.MakeClusterCA()
	_, err := controllerutil.CreateOrUpdate(ctx, s.kubeclient, caSecret, func() error {
		caSecret.Data = map[string][]byte{
			secret.TLSCrtDataName: cluster.CertificateAuthorityData,
			secret.TLSKeyDataName: []byte("placeholder"), // Required by CAPI
		}
		return nil
	})
	if err != nil {
		return errors.Wrap(err, "failed to reconcile certificate authority data secret")
	}
	return nil
}

// reconcileResources handles reconciliation when spec.resources is specified.
func (s *aroControlPlaneService) reconcileResources(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.reconcileResources")
	defer done()

	log.V(4).Info("Reconciling AROControlPlane using resources mode")

	// Wait for AROCluster infrastructure to be ready before creating HcpOpenShiftCluster
	// This ensures all networking, identities, and role assignments exist first
	infraReady, err := s.isInfrastructureReady(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to check infrastructure readiness")
	}
	if !infraReady {
		log.V(4).Info("Waiting for AROCluster infrastructure to be ready")
		return nil
	}
	log.Info("AROCluster infrastructure is ready, proceeding with HcpOpenShiftCluster creation")

	// ASO resolves ConfigMap references (for example activeKey.nameFromConfig/versionFromConfig exported by a
	// VaultKey) and retries while they are unavailable, so CAPZ applies the resources without waiting for them.
	// Apply mutators to set defaults, owner references, and resource tags.
	resources, err := mutators.ApplyMutators(
		ctx,
		s.scope.ControlPlane.Spec.Resources,
		mutators.SetHcpOpenShiftClusterDefaults(s.kubeclient, s.scope.ControlPlane, s.scope.Cluster),
	)
	if err != nil {
		return errors.Wrap(err, "failed to apply mutators")
	}

	// Check if ExternalAuth is defined in original resources (before filtering)
	hasExternalAuthInSpec := false
	for _, resource := range resources {
		if resource.GroupVersionKind().Group == asoredhatopenshiftv1hub.GroupVersion.Group &&
			resource.GroupVersionKind().Kind == hcpOpenShiftClustersExternalAuthKind {
			hasExternalAuthInSpec = true
			break
		}
	}

	// Filter out ExternalAuth resources if no node pool is ready yet
	// This prevents ASO from attempting to create ExternalAuth before node pools exist,
	// which would result in terminal Azure API errors
	var externalAuthFiltered bool
	resources, externalAuthFiltered, err = s.filterExternalAuthUntilNodePoolReady(ctx, resources)
	if err != nil {
		return errors.Wrap(err, "failed to filter ExternalAuth resources")
	}

	// Set condition if ExternalAuth was filtered out (waiting for node pool)
	if hasExternalAuthInSpec && externalAuthFiltered {
		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:    cplane.ExternalAuthReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "WaitingForNodePool",
			Message: "ExternalAuth creation deferred until at least one node pool is ready",
		})
	}

	// Use the ResourceReconciler to apply resources
	resourceReconciler := s.newResourceReconciler(s.scope.ControlPlane, resources)

	if err := resourceReconciler.Reconcile(ctx); err != nil {
		return errors.Wrap(err, "failed to reconcile ASO resources")
	}

	// Set conditions for infrastructure resources based on their ready status
	s.setInfrastructureConditions(ctx)

	// Find HcpOpenShiftCluster to extract status information
	// We need to do this BEFORE checking if all resources are ready, because:
	// 1. HcpOpenShiftClustersExternalAuth requires a ready node pool
	// 2. Node pools require control plane to be initialized first
	// 3. Control plane initialization requires HcpOpenShiftCluster API URL
	var hcpClusterName string
	for _, resource := range resources {
		if resource.GroupVersionKind().Group == asoredhatopenshiftv1hub.GroupVersion.Group &&
			resource.GroupVersionKind().Kind == scope.HcpClusterKindName {
			hcpClusterName = resource.GetName()
			break
		}
	}

	if hcpClusterName == "" {
		return errors.New("no HcpOpenShiftCluster found in resources")
	}

	// Get the HcpOpenShiftCluster to extract status
	var statusID *string
	var consoleURL *string
	var apiURL *string
	var version *string
	var statusConditions []asoconditions.Condition

	hcpCluster := &asoredhatopenshiftv1hub.HcpOpenShiftCluster{}
	err = s.kubeclient.Get(ctx, client.ObjectKey{
		Namespace: s.scope.ControlPlane.Namespace,
		Name:      hcpClusterName,
	}, hcpCluster)

	if err == nil {
		statusID = hcpCluster.Status.Id
		statusConditions = hcpCluster.Status.Conditions
		if hcpCluster.Status.Properties != nil {
			if hcpCluster.Status.Properties.Console != nil {
				consoleURL = hcpCluster.Status.Properties.Console.Url
			}
			if hcpCluster.Status.Properties.Api != nil {
				apiURL = hcpCluster.Status.Properties.Api.Url
			}
			if hcpCluster.Status.Properties.Version != nil {
				version = hcpCluster.Status.Properties.Version.Id
			}
		}
	} else if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || isSchemeError(err) {
		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:    cplane.HcpClusterReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "HcpOpenShiftClusterNotFound",
			Message: fmt.Sprintf("HcpOpenShiftCluster %s does not exist yet", hcpClusterName),
		})
		log.V(4).Info("HcpOpenShiftCluster not found yet, skipping status extraction", "name", hcpClusterName)
		return nil
	} else {
		return errors.Wrap(err, "failed to get HcpOpenShiftCluster (v20260901preview)")
	}

	// Extract status information from HcpOpenShiftCluster
	if statusID != nil {
		s.scope.ControlPlane.Status.ID = *statusID
	}

	if consoleURL != nil {
		s.scope.ControlPlane.Status.ConsoleURL = *consoleURL
	}

	if apiURL != nil {
		s.scope.ControlPlane.Status.APIURL = *apiURL
	}

	if version != nil {
		s.scope.ControlPlane.Status.Version = *version
	}

	// Mark HcpCluster condition based on Ready status from HcpOpenShiftCluster
	// Extract the actual error details if the cluster is not ready
	ready := false
	var readyCondition *asoconditions.Condition
	for i, condition := range statusConditions {
		if condition.Type == asoconditions.ConditionTypeReady {
			readyCondition = &statusConditions[i]
			if condition.Status == metav1.ConditionTrue {
				ready = true
			}
			break
		}
	}

	if ready {
		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:   cplane.HcpClusterReadyCondition,
			Status: metav1.ConditionTrue,
			Reason: scope.ProvisioningStateSucceeded,
		})
	} else {
		// Extract error details from HcpOpenShiftCluster's Ready condition
		reason := provisioningReason
		message := "HcpOpenShiftCluster is not yet ready"

		if readyCondition != nil {
			if readyCondition.Reason != "" {
				reason = readyCondition.Reason
			}
			if readyCondition.Message != "" {
				message = readyCondition.Message
			}

			// If there's an error or warning severity, prepend it to the message for visibility
			if readyCondition.Severity == asoconditions.ConditionSeverityError || readyCondition.Severity == asoconditions.ConditionSeverityWarning {
				message = fmt.Sprintf("[%s] %s", readyCondition.Severity, message)
			}
		}

		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:    cplane.HcpClusterReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: message,
		})
	}

	// Set ExternalAuth condition if ExternalAuth resource is defined in spec.resources
	// Check if any resource is an ExternalAuth
	hasExternalAuth := false
	for _, resource := range resources {
		if resource.GroupVersionKind().Group == asoredhatopenshiftv1hub.GroupVersion.Group &&
			resource.GroupVersionKind().Kind == hcpOpenShiftClustersExternalAuthKind {
			hasExternalAuth = true
			break
		}
	}
	if hasExternalAuth {
		s.setExternalAuthCondition(ctx, resources)
	}

	var hcpClusterResource *unstructured.Unstructured
	for _, resource := range resources {
		if resource.GroupVersionKind().Group == asoredhatopenshiftv1hub.GroupVersion.Group &&
			resource.GroupVersionKind().Kind == scope.HcpClusterKindName {
			hcpClusterResource = resource
			break
		}
	}
	s.kubeconfigReady, err = s.reconcileKubeconfig(ctx, hcpClusterResource)
	if err != nil {
		return errors.Wrap(err, "failed to reconcile kubeconfig")
	}

	return nil
}

// setExternalAuthCondition sets the ExternalAuthReady condition based on HcpOpenShiftClustersExternalAuth status.
func (s *aroControlPlaneService) setExternalAuthCondition(ctx context.Context, resources []*unstructured.Unstructured) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.setExternalAuthCondition")
	defer done()

	// Find HcpOpenShiftClustersExternalAuth resource
	var externalAuthName string
	for _, resource := range resources {
		if resource.GroupVersionKind().Group == asoredhatopenshiftv1hub.GroupVersion.Group &&
			resource.GroupVersionKind().Kind == hcpOpenShiftClustersExternalAuthKind {
			externalAuthName = resource.GetName()
			break
		}
	}

	if externalAuthName == "" {
		// No ExternalAuth resource defined
		return
	}

	// Get the HcpOpenShiftClustersExternalAuth to check status
	var externalAuthAnnotations map[string]string
	var externalAuthConditions []asoconditions.Condition

	externalAuth := &asoredhatopenshiftv1hub.HcpOpenShiftClustersExternalAuth{}
	err := s.kubeclient.Get(ctx, client.ObjectKey{
		Namespace: s.scope.ControlPlane.Namespace,
		Name:      externalAuthName,
	}, externalAuth)

	if err == nil {
		externalAuthAnnotations = externalAuth.GetAnnotations()
		externalAuthConditions = externalAuth.Status.Conditions
	}

	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			// Unexpected error getting the resource
			log.Error(err, "failed to get HcpOpenShiftClustersExternalAuth", "name", externalAuthName)
			conditions.Set(s.scope.ControlPlane, metav1.Condition{
				Type:    cplane.ExternalAuthReadyCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  "GetResourceFailed",
				Message: fmt.Sprintf("Failed to get ExternalAuth resource: %v", err),
			})
			return
		}
		// Resource not found yet (still being created)
		log.V(4).Info("ExternalAuth resource not found yet, will retry", "name", externalAuthName)
		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:    cplane.ExternalAuthReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "ResourceNotFound",
			Message: fmt.Sprintf("ExternalAuth resource %s not yet created", externalAuthName),
		})
		return
	}

	// Check if the resource is paused
	const pauseAnnotation = "reconcile.azure-service-operator.io/pause"
	if externalAuthAnnotations[pauseAnnotation] == pauseValue {
		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:    cplane.ExternalAuthReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "WaitingForNodePool",
			Message: "Waiting for at least one node pool to be ready before configuring external authentication",
		})
		return
	}

	// Check Ready condition from ExternalAuth
	ready := false
	var readyCondition *asoconditions.Condition
	for i, condition := range externalAuthConditions {
		if condition.Type == asoconditions.ConditionTypeReady {
			readyCondition = &externalAuthConditions[i]
			if condition.Status == metav1.ConditionTrue {
				ready = true
			}
			break
		}
	}

	if ready {
		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:   cplane.ExternalAuthReadyCondition,
			Status: metav1.ConditionTrue,
			Reason: scope.ProvisioningStateSucceeded,
		})
	} else {
		// Extract error details from ExternalAuth's Ready condition
		reason := provisioningReason
		message := "External authentication is being configured"

		if readyCondition != nil {
			if readyCondition.Reason != "" {
				reason = readyCondition.Reason
			}
			if readyCondition.Message != "" {
				message = readyCondition.Message
			}

			// If there's an error or warning severity, prepend it to the message for visibility
			if readyCondition.Severity == asoconditions.ConditionSeverityError || readyCondition.Severity == asoconditions.ConditionSeverityWarning {
				message = fmt.Sprintf("[%s] %s", readyCondition.Severity, message)
			}
		}

		conditions.Set(s.scope.ControlPlane, metav1.Condition{
			Type:    cplane.ExternalAuthReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: message,
		})
	}
}

// deleteResources handles deletion when spec.resources is specified.
func (s *aroControlPlaneService) deleteResources(ctx context.Context) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.deleteResources")
	defer done()

	log.V(4).Info("Deleting AROControlPlane using resources mode")

	// Use the ResourceReconciler to delete resources
	// Pass nil for resources to indicate all should be deleted
	resourceReconciler := s.newResourceReconciler(s.scope.ControlPlane, nil)

	if err := resourceReconciler.Delete(ctx); err != nil {
		return errors.Wrap(err, "failed to delete ASO resources")
	}

	// Check if there are still resources being deleted
	// The ResourceReconciler updates the status with resources that are still deleting
	for _, status := range s.scope.ControlPlane.Status.Resources {
		if !status.Ready {
			log.V(4).Info("waiting for resource to be deleted", "resource", status.Resource.Name)
			return azure.WithTransientError(errors.New("waiting for resources to be deleted"), 15*time.Second)
		}
	}

	return nil
}

// setInfrastructureConditions sets infrastructure-related conditions based on resource statuses.
func (s *aroControlPlaneService) setInfrastructureConditions(_ context.Context) {
	// Map resource kinds to condition types
	kindToCondition := map[string]clusterv1beta1.ConditionType{
		"ResourceGroup":          infrav1.ResourceGroupReadyCondition,
		"VirtualNetwork":         infrav1.VNetReadyCondition,
		"NetworkSecurityGroup":   infrav1.SecurityGroupsReadyCondition,
		"VirtualNetworksSubnet":  infrav1.SubnetsReadyCondition,
		"Vault":                  "VaultReady", // Custom condition for Key Vault
		"UserAssignedIdentity":   "UserAssignedIdentitiesReady",
		"RoleAssignment":         infrav1.RoleAssignmentReadyCondition,
		scope.HcpClusterKindName: clusterv1beta1.ConditionType(cplane.HcpClusterReadyCondition),
	}

	// Group resources by kind and check if all resources of each kind are ready
	resourcesByKind := make(map[string][]infrav1.ResourceStatus)
	for _, status := range s.scope.ControlPlane.Status.Resources {
		kind := status.Resource.Kind
		resourcesByKind[kind] = append(resourcesByKind[kind], status)
	}

	// Set conditions for each infrastructure component
	for kind, condType := range kindToCondition {
		resources, exists := resourcesByKind[kind]
		if !exists {
			// Skip if no resources of this kind
			continue
		}

		// Check if all resources of this kind are ready
		notReadyResources := []string{}
		for _, res := range resources {
			if !res.Ready {
				notReadyResources = append(notReadyResources, res.Resource.Name)
			}
		}

		if len(notReadyResources) == 0 {
			conditions.Set(s.scope.ControlPlane, metav1.Condition{
				Type:   string(condType),
				Status: metav1.ConditionTrue,
				Reason: scope.ProvisioningStateSucceeded,
			})
		} else {
			conditions.Set(s.scope.ControlPlane, metav1.Condition{
				Type:    string(condType),
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.CreatingReason,
				Message: fmt.Sprintf("Waiting for %s to be ready: %v", kind, notReadyResources),
			})
		}
	}
}

// isInfrastructureReady checks if the AROCluster infrastructure (networking, identities, roles) is ready
// before creating the HcpOpenShiftCluster. This prevents errors when HcpOpenShiftCluster references
// resources that don't exist yet.
func (s *aroControlPlaneService) isInfrastructureReady(ctx context.Context) (bool, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.isInfrastructureReady")
	defer done()

	// Get the AROCluster from the cluster's infrastructure ref
	aroCluster := &infrav1exp.AROCluster{}
	aroClusterKey := client.ObjectKey{
		Namespace: s.scope.Cluster.Namespace,
		Name:      s.scope.Cluster.Spec.InfrastructureRef.Name,
	}

	if err := s.kubeclient.Get(ctx, aroClusterKey, aroCluster); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return false, errors.Wrapf(err, "failed to get AROCluster %s/%s", aroClusterKey.Namespace, aroClusterKey.Name)
		}
		// AROCluster not found - can't determine readiness
		log.V(4).Info("AROCluster not found, assuming infrastructure not ready", "aroCluster", aroClusterKey.Name)
		return false, nil
	}

	// Check if AROCluster has resources to manage
	if len(aroCluster.Spec.Resources) == 0 {
		// No resources to manage, infrastructure is ready
		log.V(4).Info("AROCluster has no resources to manage, infrastructure ready")
		return true, nil
	}

	// Check the ResourcesReady condition
	for _, condition := range aroCluster.Status.Conditions {
		if condition.Type == infrav1exp.ResourcesReadyCondition {
			if condition.Status == metav1.ConditionTrue {
				log.V(4).Info("AROCluster infrastructure is ready", "aroCluster", aroClusterKey.Name)
				return true, nil
			}
			log.V(4).Info("AROCluster infrastructure not ready yet",
				"aroCluster", aroClusterKey.Name,
				"reason", condition.Reason,
				"message", condition.Message)
			return false, nil
		}
	}

	// No ResourcesReady condition found - infrastructure not ready
	log.V(4).Info("AROCluster has no ResourcesReady condition, infrastructure not ready", "aroCluster", aroClusterKey.Name)
	return false, nil
}

// Returns: filtered resources, whether ExternalAuth was filtered out, error.
func (s *aroControlPlaneService) filterExternalAuthUntilNodePoolReady(ctx context.Context, resources []*unstructured.Unstructured) ([]*unstructured.Unstructured, bool, error) {
	_, log, done := tele.StartSpanWithLogger(ctx, "controllers.aroControlPlaneService.filterExternalAuthUntilNodePoolReady")
	defer done()

	// Check if any HcpOpenShiftClustersNodePool is ready
	hasReadyNodePool := false

	nodePoolList := &asoredhatopenshiftv1hub.HcpOpenShiftClustersNodePoolList{}
	if err := s.kubeclient.List(ctx, nodePoolList, client.InNamespace(s.scope.Namespace())); err != nil {
		// Ignore NotFound, NoMatch, and scheme registration errors (when types not in scheme)
		if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) && !isSchemeError(err) {
			return nil, false, fmt.Errorf("failed to list HcpOpenShiftClustersNodePool resources (v20260901preview): %w", err)
		}
	} else {
		log.V(4).Info("Checking node pool readiness (v20260901preview)", "nodePoolCount", len(nodePoolList.Items))
		for _, nodePool := range nodePoolList.Items {
			for _, condition := range nodePool.Status.Conditions {
				if condition.Type == asoconditions.ConditionTypeReady && condition.Status == metav1.ConditionTrue {
					hasReadyNodePool = true
					log.V(4).Info("Found ready node pool (v20260901preview)", "name", nodePool.Name)
					break
				}
			}
			if hasReadyNodePool {
				break
			}
		}
	}

	// If node pool is ready, keep all resources
	if hasReadyNodePool {
		log.V(4).Info("Node pool is ready, keeping all resources including ExternalAuth")
		return resources, false, nil
	}

	// No ready node pool - check if ExternalAuth already exists in cluster
	// If it exists, we should keep it (don't delete existing working resources)
	// Only filter it out if it doesn't exist yet (prevent initial creation without node pool)
	filtered := make([]*unstructured.Unstructured, 0, len(resources))
	filteredCount := 0
	for _, resource := range resources {
		if resource.GroupVersionKind().Group == asoredhatopenshiftv1hub.GroupVersion.Group &&
			resource.GroupVersionKind().Kind == hcpOpenShiftClustersExternalAuthKind {
			// Check if this ExternalAuth resource already exists in the cluster
			existsInCluster := s.externalAuthExists(ctx, resource.GetName())

			if existsInCluster {
				// Resource already exists - keep it even though no node pool is ready
				// This prevents deletion of working ExternalAuth when node pools have transient failures
				log.V(4).Info("ExternalAuth already exists, keeping it despite no ready node pool", "name", resource.GetName())
				filtered = append(filtered, resource)
			} else {
				// Resource doesn't exist yet - filter it out until node pool is ready
				// This prevents initial creation errors
				log.V(4).Info("Filtering out ExternalAuth resource (not yet created, no ready node pool)", "name", resource.GetName())
				filteredCount++
			}
			continue
		}
		filtered = append(filtered, resource)
	}

	if filteredCount > 0 {
		log.V(4).Info("Filtered ExternalAuth resources", "filtered", filteredCount, "remaining", len(filtered))
	}

	return filtered, filteredCount > 0, nil
}

// externalAuthExists checks if an ExternalAuth resource with the given name already exists in the cluster.
// This is used to determine whether to filter out ExternalAuth when no node pool is ready:
// - If exists: keep it (don't delete working resources due to transient node pool failures).
// - If doesn't exist: filter it out (prevent initial creation without ready node pool).
func (s *aroControlPlaneService) externalAuthExists(ctx context.Context, name string) bool {
	externalAuth := &asoredhatopenshiftv1hub.HcpOpenShiftClustersExternalAuth{}
	err := s.kubeclient.Get(ctx, client.ObjectKey{
		Namespace: s.scope.ControlPlane.Namespace,
		Name:      name,
	}, externalAuth)

	if err == nil {
		return true
	}

	// Resource doesn't exist (or error accessing it - treat as not exists)
	return false
}

// isSchemeError checks if the error is due to a type not being registered in the scheme.
// This happens when trying to list/get objects whose types are not added to the controller's scheme.
func isSchemeError(err error) bool {
	if err == nil {
		return false
	}
	// Check for common scheme error messages
	errMsg := err.Error()
	return strings.Contains(errMsg, "no kind is registered for the type") ||
		strings.Contains(errMsg, "not registered in scheme")
}
