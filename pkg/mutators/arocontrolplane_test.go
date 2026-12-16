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

package mutators

import (
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testHcpAPIVersion = "redhatopenshift.azure.com/v20260901preview"

func hcpUnstructured(kind, name string, spec map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(testHcpAPIVersion)
	u.SetKind(kind)
	u.SetName(name)
	if spec != nil {
		u.Object["spec"] = spec
	}
	return u
}

func hcpOpenShiftClusterUnstructured(spec map[string]interface{}) *unstructured.Unstructured {
	return hcpUnstructured("HcpOpenShiftCluster", "hcp", spec)
}

func externalAuthUnstructured(spec map[string]interface{}) *unstructured.Unstructured {
	return hcpUnstructured("HcpOpenShiftClustersExternalAuth", "test-external-auth", spec)
}

func credentials(name, key string) map[string]interface{} {
	return map[string]interface{}{"name": name, secretKeyField: key}
}

func TestHcpOpenShiftClusterKubeconfigSecretName(t *testing.T) {
	g := NewWithT(t)
	g.Expect(HcpOpenShiftClusterKubeconfigSecretName("test-cluster")).To(Equal("test-cluster-admin-kubeconfig"))
}

func TestSetHcpOpenShiftClusterDefaults(t *testing.T) {
	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-ns"}}
	defaultSecrets := map[string]interface{}{
		adminCredentialsField: credentials("test-cluster-admin-kubeconfig", "value"),
	}

	testcases := []struct {
		name            string
		resources       []*unstructured.Unstructured
		expectedSecrets map[string]interface{}
		expectedOwner   map[string]interface{}
		expectErr       func(*WithT, error)
	}{
		{
			name:      "no HcpOpenShiftCluster",
			resources: []*unstructured.Unstructured{externalAuthUnstructured(nil)},
			expectErr: func(g *WithT, err error) {
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
				g.Expect(errors.Is(err, ErrNoHcpOpenShiftClusterDefined)).To(BeTrue())
			},
		},
		{
			name:            "defaults the admin credentials to a Secret other than the CAPI kubeconfig",
			resources:       []*unstructured.Unstructured{hcpOpenShiftClusterUnstructured(map[string]interface{}{})},
			expectedSecrets: defaultSecrets,
		},
		{
			name: "defaults only the admin credentials, keeping other Secret exports",
			resources: []*unstructured.Unstructured{hcpOpenShiftClusterUnstructured(map[string]interface{}{
				"operatorSpec": map[string]interface{}{"secrets": map[string]interface{}{
					"otherExport": credentials("other", "value"),
				}},
			})},
			expectedSecrets: map[string]interface{}{
				adminCredentialsField: credentials("test-cluster-admin-kubeconfig", "value"),
				"otherExport":         credentials("other", "value"),
			},
		},
		{
			name: "keeps user defined admin credentials",
			resources: []*unstructured.Unstructured{hcpOpenShiftClusterUnstructured(map[string]interface{}{
				"operatorSpec": map[string]interface{}{"secrets": map[string]interface{}{
					adminCredentialsField: credentials("custom", "kubeconfig"),
				}},
			})},
			expectedSecrets: map[string]interface{}{
				adminCredentialsField: credentials("custom", "kubeconfig"),
			},
		},
		{
			name: "keeps user defined user credentials",
			resources: []*unstructured.Unstructured{hcpOpenShiftClusterUnstructured(map[string]interface{}{
				"operatorSpec": map[string]interface{}{"secrets": map[string]interface{}{
					"userCredentials": credentials("custom-user", "value"),
				}},
			})},
			expectedSecrets: map[string]interface{}{
				"userCredentials": credentials("custom-user", "value"),
			},
		},
		{
			name: "sets the ExternalAuth owner to the HcpOpenShiftCluster",
			resources: []*unstructured.Unstructured{
				hcpOpenShiftClusterUnstructured(map[string]interface{}{}),
				externalAuthUnstructured(map[string]interface{}{}),
			},
			expectedSecrets: defaultSecrets,
			expectedOwner:   map[string]interface{}{"name": "hcp"},
		},
		{
			name: "rejects an ExternalAuth owned by another HcpOpenShiftCluster",
			resources: []*unstructured.Unstructured{
				hcpOpenShiftClusterUnstructured(map[string]interface{}{}),
				externalAuthUnstructured(map[string]interface{}{"owner": map[string]interface{}{"name": "other"}}),
			},
			expectErr: func(g *WithT, err error) {
				g.Expect(errors.As(err, &Incompatible{})).To(BeTrue())
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			err := SetHcpOpenShiftClusterDefaults(nil, nil, cluster)(t.Context(), tc.resources)
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				tc.expectErr(g, err)
				return
			}
			g.Expect(err).NotTo(HaveOccurred())

			secrets, found, err := unstructured.NestedMap(tc.resources[0].Object, "spec", "operatorSpec", "secrets")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(found).To(BeTrue())
			g.Expect(secrets).To(Equal(tc.expectedSecrets))

			if tc.expectedOwner != nil {
				owner, found, err := unstructured.NestedMap(tc.resources[1].Object, "spec", "owner")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(BeTrue())
				g.Expect(owner).To(Equal(tc.expectedOwner))
			}
		})
	}
}
