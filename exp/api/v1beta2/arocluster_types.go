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

package v1beta2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
)

// AROClusterSpec defines the desired state of AROCluster.
type AROClusterSpec struct {
	// ControlPlaneEndpoint represents the endpoint used to communicate with the control plane.
	// It is set from the AROControlPlane's API server URL and kept when that URL is temporarily unavailable.
	// +optional
	ControlPlaneEndpoint clusterv1.APIEndpoint `json:"controlPlaneEndpoint,omitempty,omitzero"`

	// Resources are embedded ASO resources to be managed by this AROCluster, in the AROCluster's namespace.
	// The supported kinds are ResourceGroup, VirtualNetwork, VirtualNetworksSubnet, NetworkSecurityGroup,
	// Vault (Key Vault), VaultKey (Key Vault key), UserAssignedIdentity and RoleAssignment.
	// +optional
	Resources []runtime.RawExtension `json:"resources,omitempty"`
}

// AROClusterStatus defines the observed state of AROCluster.
type AROClusterStatus struct {
	// Ready is true when all resources in spec.resources are ready (the ResourcesReady condition is true), the
	// control plane endpoint is set and the AROControlPlane is ready. The Ready condition explains why it is false.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// FailureDomains specifies the availability zones that can be used.
	// +optional
	FailureDomains []clusterv1.FailureDomain `json:"failureDomains,omitempty"`

	// Conditions define the current service state of the AROCluster: ResourcesReady reports on the resources in
	// spec.resources and Ready on the overall readiness described for the ready field.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// initialization provides observations of the AROCluster initialization process.
	// NOTE: Fields in this struct are part of the Cluster API contract and are used to orchestrate initial Machine provisioning.
	// +optional
	Initialization *AROClusterInitializationStatus `json:"initialization,omitempty"`

	// Resources represents the status of ASO resources managed by this AROCluster.
	// This is populated when using the Resources field in the spec.
	// +optional
	Resources []infrav1.ResourceStatus `json:"resources,omitempty"`
}

// AROClusterInitializationStatus provides observations of the AROCluster initialization process.
type AROClusterInitializationStatus struct {
	// provisioned is true when the AROCluster provider reports that the infra cluster is provisioned;
	// it is set to true the first time the AROCluster is ready and is not reset afterwards.
	// NOTE: this field is part of the Cluster API contract, and it is used to orchestrate initial Machine provisioning.
	// +optional
	Provisioned *bool `json:"provisioned,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=aroclusters,scope=Namespaced,categories=cluster-api,shortName=aroc
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=".metadata.labels.cluster\\.x-k8s\\.io/cluster-name",description="Cluster to which this AROCluster belongs"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.ready",description="Cluster infrastructure is ready"
// +kubebuilder:printcolumn:name="Provisioned",type="boolean",JSONPath=".status.initialization.provisioned",description="Cluster infrastructure is provisioned"
// +kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".spec.controlPlaneEndpoint.host",description="API Endpoint",priority=1

// AROCluster is the Schema for the AROClusters API.
type AROCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AROClusterSpec   `json:"spec,omitempty"`
	Status AROClusterStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions for the AROCluster.
func (ac *AROCluster) GetConditions() []metav1.Condition {
	return ac.Status.Conditions
}

// SetConditions sets the conditions for the AROCluster.
func (ac *AROCluster) SetConditions(conditions []metav1.Condition) {
	ac.Status.Conditions = conditions
}

// GetResourceStatuses returns the status of resources.
func (ac *AROCluster) GetResourceStatuses() []infrav1.ResourceStatus {
	return ac.Status.Resources
}

// SetResourceStatuses sets the status of resources.
func (ac *AROCluster) SetResourceStatuses(r []infrav1.ResourceStatus) {
	ac.Status.Resources = r
}

const (
	// AROClusterKind is the kind for AROCluster.
	AROClusterKind = "AROCluster"

	// AROClusterFinalizer is the finalizer added to AROClusters.
	AROClusterFinalizer = "arocluster.infrastructure.cluster.x-k8s.io"

	// ResourcesReadyCondition means all ASO resources managed by the ARO cluster exist and are ready to be used.
	ResourcesReadyCondition string = "ResourcesReady"
)

// +kubebuilder:object:root=true

// AROClusterList contains a list of AROCluster.
type AROClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AROCluster `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &AROCluster{}, &AROClusterList{})
}
