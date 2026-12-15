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

package scope

import (
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
)

// Azure provisioning states for ARO HCP resources.
const (
	// ProvisioningStateUpdating indicates the resource is being updated.
	ProvisioningStateUpdating = "Updating"
	// ProvisioningStateFailed indicates the resource provisioning has failed.
	ProvisioningStateFailed = "Failed"

	// HcpClusterKindName is the kind of the ASO HcpOpenShiftCluster resource.
	HcpClusterKindName = "HcpOpenShiftCluster"
	// HcpNodePoolKindName is the kind of the ASO HcpOpenShiftClustersNodePool resource.
	HcpNodePoolKindName = "HcpOpenShiftClustersNodePool"
	// HypershiftNodePoolLabelKey is the node label HyperShift sets to the name of the node pool.
	HypershiftNodePoolLabelKey = "hypershift.openshift.io/nodePool"
)

// AROControlPlaneScopeParams defines the input parameters used to create a new Scope.
type AROControlPlaneScopeParams struct {
	Client       client.Client
	Cluster      *clusterv1.Cluster
	ControlPlane *cplane.AROControlPlane
}

// NewAROControlPlaneScope creates a new Scope from the supplied parameters.
// This is meant to be called for each reconcile iteration. The scope doesn't patch the AROControlPlane: the
// controller owns the only patch helper for it.
func NewAROControlPlaneScope(params AROControlPlaneScopeParams) (*AROControlPlaneScope, error) {
	if params.ControlPlane == nil {
		return nil, errors.New("failed to generate new scope from nil AROControlPlane")
	}

	return &AROControlPlaneScope{
		Client:       params.Client,
		Cluster:      params.Cluster,
		ControlPlane: params.ControlPlane,
	}, nil
}

// AROControlPlaneScope defines the basic context for an actuator to operate upon.
type AROControlPlaneScope struct {
	Client       client.Client
	Cluster      *clusterv1.Cluster
	ControlPlane *cplane.AROControlPlane
}

// MakeEmptyKubeConfigSecret creates an empty secret object that is used for storing kubeconfig secret data.
func (s *AROControlPlaneScope) MakeEmptyKubeConfigSecret() corev1.Secret {
	return corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secret.Name(s.Cluster.Name, secret.Kubeconfig),
			Namespace: s.Cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(s.ControlPlane, cplane.GroupVersion.WithKind(cplane.AROControlPlaneKind)),
			},
			Labels: map[string]string{clusterv1.ClusterNameLabel: s.Cluster.Name},
		},
	}
}

// MakeClusterCA returns a cluster CA Secret for the managed control plane.
func (s *AROControlPlaneScope) MakeClusterCA() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secret.Name(s.Cluster.Name, secret.ClusterCA),
			Namespace: s.Cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(s.ControlPlane, cplane.GroupVersion.WithKind(cplane.AROControlPlaneKind)),
			},
		},
	}
}

// ClusterName returns the cluster name.
func (s *AROControlPlaneScope) ClusterName() string {
	return s.Cluster.Name
}

// Namespace returns the cluster namespace.
func (s *AROControlPlaneScope) Namespace() string {
	return s.Cluster.Namespace
}
