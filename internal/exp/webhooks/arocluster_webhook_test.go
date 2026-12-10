/*
Copyright 2026 The Kubernetes Authors.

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

func TestAROClusterWebhook(t *testing.T) {
	validResource := runtime.RawExtension{Raw: []byte(`{"apiVersion":"resources.azure.com/v1api20200601","kind":"ResourceGroup","metadata":{"name":"rg"}}`)}
	malformedResource := runtime.RawExtension{Raw: []byte(`{"apiVersion":"resources.azure.com/v1api20200601","kind":"ResourceGroup"}`)}
	newCluster := func(resources ...runtime.RawExtension) *infrav1exp.AROCluster {
		return &infrav1exp.AROCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"},
			Spec:       infrav1exp.AROClusterSpec{Resources: resources},
		}
	}

	t.Run("create is rejected when the ARO feature gate is disabled", func(t *testing.T) {
		g := NewWithT(t)
		utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, false)
		_, err := (&AROClusterWebhook{}).ValidateCreate(t.Context(), newCluster(validResource))
		g.Expect(err).To(MatchError(ContainSubstring("ARO feature flag is enabled")))
	})

	tests := []struct {
		name    string
		cluster *infrav1exp.AROCluster
		wantErr string
	}{
		{name: "omitted resources", cluster: newCluster()},
		{name: "valid resource", cluster: newCluster(validResource)},
		{name: "malformed resource", cluster: newCluster(validResource, malformedResource), wantErr: "spec.resources[1].metadata"},
	}
	for _, tc := range tests {
		t.Run("create: "+tc.name, func(t *testing.T) {
			g := NewWithT(t)
			utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, true)
			_, err := (&AROClusterWebhook{}).ValidateCreate(t.Context(), tc.cluster)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
		t.Run("update: "+tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := (&AROClusterWebhook{}).ValidateUpdate(t.Context(), newCluster(), tc.cluster)
			if tc.wantErr != "" && len(tc.cluster.Spec.Resources) > 0 {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}

	t.Run("update that only changes metadata is allowed for an invalid spec", func(t *testing.T) {
		g := NewWithT(t)
		oldObj := newCluster(malformedResource)
		newObj := oldObj.DeepCopy()
		newObj.Finalizers = nil
		_, err := (&AROClusterWebhook{}).ValidateUpdate(t.Context(), oldObj, newObj)
		g.Expect(err).NotTo(HaveOccurred())
	})
}
