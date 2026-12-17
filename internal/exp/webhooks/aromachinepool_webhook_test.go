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

package webhooks

import (
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/component-base/featuregate/testing"

	infrav1exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

var (
	nodePoolResource = runtime.RawExtension{Raw: []byte(`{"apiVersion":"redhatopenshift.azure.com/v20260901preview","kind":"HcpOpenShiftClustersNodePool","metadata":{"name":"np"}}`)}
	vnetResource     = runtime.RawExtension{Raw: []byte(`{"apiVersion":"network.azure.com/v1api20201101","kind":"VirtualNetwork","metadata":{"name":"vnet"}}`)}
	// otherGroupNodePool has the right kind but comes from a different API group.
	otherGroupNodePool = runtime.RawExtension{Raw: []byte(`{"apiVersion":"example.com/v1","kind":"HcpOpenShiftClustersNodePool","metadata":{"name":"np"}}`)}
	// nodePoolInSameNamespace and nodePoolInOtherNamespace set the namespace explicitly.
	nodePoolInSameNamespace  = runtime.RawExtension{Raw: []byte(`{"apiVersion":"redhatopenshift.azure.com/v20260901preview","kind":"HcpOpenShiftClustersNodePool","metadata":{"name":"np","namespace":"default"}}`)}
	nodePoolInOtherNamespace = runtime.RawExtension{Raw: []byte(`{"apiVersion":"redhatopenshift.azure.com/v20260901preview","kind":"HcpOpenShiftClustersNodePool","metadata":{"name":"np","namespace":"other"}}`)}
)

func newAROMachinePool(resources ...runtime.RawExtension) *infrav1exp.AROMachinePool {
	return &infrav1exp.AROMachinePool{
		ObjectMeta: metav1.ObjectMeta{Name: "mp", Namespace: "default"},
		Spec:       infrav1exp.AROMachinePoolSpec{Resources: resources},
	}
}

func TestAROMachinePoolWebhook_FeatureGate(t *testing.T) {
	g := NewWithT(t)
	utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, false)
	_, err := (&AROMachinePoolWebhook{}).ValidateCreate(t.Context(), newAROMachinePool(nodePoolResource))
	g.Expect(err).To(MatchError(ContainSubstring("ARO feature flag is enabled")))
}

func TestAROMachinePoolWebhook_ValidateCreate(t *testing.T) {
	tests := []struct {
		name    string
		mp      *infrav1exp.AROMachinePool
		wantErr string
	}{
		{name: "node pool", mp: newAROMachinePool(nodePoolResource)},
		{name: "node pool in the namespace of the machine pool", mp: newAROMachinePool(nodePoolInSameNamespace)},
		{name: "node pool in another namespace", mp: newAROMachinePool(nodePoolInOtherNamespace), wantErr: "spec.resources[0].metadata.namespace"},
		{name: "node pool with a companion resource", mp: newAROMachinePool(vnetResource, nodePoolResource), wantErr: "exactly one HcpOpenShiftClustersNodePool"},
		{name: "two node pools", mp: newAROMachinePool(nodePoolResource, nodePoolResource), wantErr: "exactly one HcpOpenShiftClustersNodePool"},
		{name: "omitted resources", mp: newAROMachinePool(), wantErr: "exactly one HcpOpenShiftClustersNodePool"},
		{name: "explicit empty resources", mp: newAROMachinePool([]runtime.RawExtension{}...), wantErr: "exactly one HcpOpenShiftClustersNodePool"},
		{name: "wrong kind only", mp: newAROMachinePool(vnetResource), wantErr: `spec.resources[0].kind: Unsupported value: "VirtualNetwork.network.azure.com"`},
		{name: "node pool kind from another group", mp: newAROMachinePool(otherGroupNodePool), wantErr: `Unsupported value: "HcpOpenShiftClustersNodePool.example.com"`},
		{
			name:    "malformed resource",
			mp:      newAROMachinePool(runtime.RawExtension{Raw: []byte(`{"apiVersion":"g/v1","kind":"K"}`)}),
			wantErr: "spec.resources[0].metadata",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, true)
			_, err := (&AROMachinePoolWebhook{}).ValidateCreate(t.Context(), tc.mp)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestAROMachinePoolWebhook_ValidateUpdate(t *testing.T) {
	tests := []struct {
		name    string
		oldMP   *infrav1exp.AROMachinePool
		newMP   *infrav1exp.AROMachinePool
		wantErr string
	}{
		{
			name:  "change the node pool",
			oldMP: newAROMachinePool(nodePoolResource),
			newMP: newAROMachinePool(nodePoolInSameNamespace),
		},
		{
			name:    "add a companion resource",
			oldMP:   newAROMachinePool(nodePoolResource),
			newMP:   newAROMachinePool(nodePoolResource, vnetResource),
			wantErr: "exactly one HcpOpenShiftClustersNodePool",
		},
		{
			name:    "replace the node pool by another kind",
			oldMP:   newAROMachinePool(nodePoolResource),
			newMP:   newAROMachinePool(vnetResource),
			wantErr: "Unsupported value",
		},
		{
			name:    "remove all resources",
			oldMP:   newAROMachinePool(nodePoolResource),
			newMP:   newAROMachinePool(),
			wantErr: "exactly one HcpOpenShiftClustersNodePool",
		},
		{
			name:  "metadata-only change of an object without a node pool",
			oldMP: newAROMachinePool(vnetResource),
			newMP: func() *infrav1exp.AROMachinePool {
				mp := newAROMachinePool(vnetResource)
				mp.Finalizers = []string{"x"}
				return mp
			}(),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := (&AROMachinePoolWebhook{}).ValidateUpdate(t.Context(), tc.oldMP, tc.newMP)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestAROMachinePoolWebhook_ValidateDelete(t *testing.T) {
	g := NewWithT(t)
	_, err := (&AROMachinePoolWebhook{}).ValidateDelete(t.Context(), newAROMachinePool(nodePoolResource))
	g.Expect(err).NotTo(HaveOccurred())
}
