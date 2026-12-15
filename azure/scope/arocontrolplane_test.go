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
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
)

func newTestAROControlPlaneScope() *AROControlPlaneScope {
	return &AROControlPlaneScope{
		Cluster: &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns"},
		},
		ControlPlane: &cplane.AROControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cp", Namespace: "test-ns", UID: "test-cp-uid"},
		},
	}
}

func expectControlledByAROControlPlane(g *WithT, refs []metav1.OwnerReference) {
	g.Expect(refs).To(ConsistOf(metav1.OwnerReference{
		APIVersion:         cplane.GroupVersion.String(),
		Kind:               cplane.AROControlPlaneKind,
		Name:               "test-cp",
		UID:                "test-cp-uid",
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}))
}

func TestNewAROControlPlaneScope(t *testing.T) {
	g := NewWithT(t)

	_, err := NewAROControlPlaneScope(AROControlPlaneScopeParams{})
	g.Expect(err).To(HaveOccurred())

	controlPlane := &cplane.AROControlPlane{}
	cluster := &clusterv1.Cluster{}
	s, err := NewAROControlPlaneScope(AROControlPlaneScopeParams{Cluster: cluster, ControlPlane: controlPlane})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(s.ControlPlane).To(BeIdenticalTo(controlPlane))
	g.Expect(s.Cluster).To(BeIdenticalTo(cluster))

	// The owner Cluster can be gone while the AROControlPlane is being deleted.
	s, err = NewAROControlPlaneScope(AROControlPlaneScopeParams{ControlPlane: controlPlane})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(s.Cluster).To(BeNil())
}

func TestAROControlPlaneScope_MakeEmptyKubeConfigSecret(t *testing.T) {
	g := NewWithT(t)
	s := newTestAROControlPlaneScope()

	kubeconfigSecret := s.MakeEmptyKubeConfigSecret()
	g.Expect(kubeconfigSecret.Name).To(Equal("test-cluster-kubeconfig"))
	g.Expect(kubeconfigSecret.Namespace).To(Equal("test-ns"))
	g.Expect(kubeconfigSecret.Labels).To(HaveKeyWithValue(clusterv1.ClusterNameLabel, "test-cluster"))
	expectControlledByAROControlPlane(g, kubeconfigSecret.OwnerReferences)
}

func TestAROControlPlaneScope_MakeClusterCA(t *testing.T) {
	g := NewWithT(t)
	s := newTestAROControlPlaneScope()

	caSecret := s.MakeClusterCA()
	g.Expect(caSecret.Name).To(Equal("test-cluster-ca"))
	g.Expect(caSecret.Namespace).To(Equal("test-ns"))
	expectControlledByAROControlPlane(g, caSecret.OwnerReferences)
}

func TestAROControlPlaneScope_ClusterNameAndNamespace(t *testing.T) {
	g := NewWithT(t)
	s := newTestAROControlPlaneScope()

	g.Expect(s.ClusterName()).To(Equal("test-cluster"))
	g.Expect(s.Namespace()).To(Equal("test-ns"))
}
