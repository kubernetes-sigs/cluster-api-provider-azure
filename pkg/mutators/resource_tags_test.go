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
	"fmt"
	"maps"
	"testing"
	"time"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
)

const (
	testTagsClusterName = "my-cluster"
	testTagsCreatedAt   = "2026-07-30T12:00:00Z"
)

var testTagsOwnershipKey = infrav1.ClusterTagKey(testTagsClusterName)

// aroResource returns a resource of the kind in the ARO-HCP API version CAPZ uses, with an empty spec. Tags, if given,
// become its spec.tags.
func aroResource(kind string, tags ...any) *unstructured.Unstructured {
	return resourceOf(asoredhatopenshiftv2026.GroupVersion.String(), kind, tags...)
}

func resourceOf(apiVersion, kind string, tags ...any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": "test"},
	}}
	spec := map[string]interface{}{}
	if len(tags) > 0 {
		spec["tags"] = tags[0]
	}
	u.Object["spec"] = spec
	return u
}

// tagsOf returns spec.tags of the resource, nil if they're omitted or null.
func tagsOf(g *WithT, u *unstructured.Unstructured) map[string]string {
	raw, _, err := unstructured.NestedFieldNoCopy(u.UnstructuredContent(), "spec", "tags")
	g.Expect(err).NotTo(HaveOccurred())
	if raw == nil {
		return nil
	}
	g.Expect(raw).To(BeAssignableToTypeOf(map[string]interface{}{}))
	return toStringMap(raw.(map[string]interface{}))
}

// defaultTags returns the defaults the mutator sets for testTagsClusterName and testTagsCreatedAt, merged with the
// given tags.
func defaultTags(tags map[string]string) map[string]string {
	all := map[string]string{
		testTagsOwnershipKey: string(infrav1.ResourceLifecycleOwned),
		tagCreatedBy:         tagCreatedByValue,
		tagCreatedAt:         testTagsCreatedAt,
	}
	maps.Copy(all, tags)
	return all
}

// userTags returns n tags unrelated to the defaults.
func userTags(n int) map[string]interface{} {
	tags := map[string]interface{}{}
	for i := range n {
		tags[fmt.Sprintf("user-%02d", i)] = "value"
	}
	return tags
}

func toStringMap(tags map[string]interface{}) map[string]string {
	out := map[string]string{}
	for k, v := range tags {
		out[k] = v.(string)
	}
	return out
}

func TestSetHcpOpenShiftResourceTags(t *testing.T) {
	createdAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name          string
		noClusterName bool
		zeroCreatedAt bool
		resources     []*unstructured.Unstructured
		// want are the expected spec.tags of each resource, nil for none.
		want []map[string]string
	}{
		{
			name:      "sets all default tags on HcpOpenShiftCluster",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName)},
			want:      []map[string]string{defaultTags(nil)},
		},
		{
			name:      "sets all default tags on HcpOpenShiftClustersNodePool",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpNodePoolKindName)},
			want:      []map[string]string{defaultTags(nil)},
		},
		{
			name: "sets all default tags without spec, tags, with null tags and with empty tags",
			resources: []*unstructured.Unstructured{
				func() *unstructured.Unstructured {
					u := aroResource(scope.HcpClusterKindName)
					delete(u.Object, "spec")
					return u
				}(),
				aroResource(scope.HcpClusterKindName),
				aroResource(scope.HcpClusterKindName, nil),
				aroResource(scope.HcpClusterKindName, map[string]interface{}{}),
			},
			want: []map[string]string{defaultTags(nil), defaultTags(nil), defaultTags(nil), defaultTags(nil)},
		},
		{
			name:      "preserves user-defined tags",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, map[string]interface{}{"environment": "production", "team": "sre"})},
			want:      []map[string]string{defaultTags(map[string]string{"environment": "production", "team": "sre"})},
		},
		{
			name:      "preserves a user-provided createdBy",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, map[string]interface{}{tagCreatedBy: "my-custom-tool"})},
			want:      []map[string]string{defaultTags(map[string]string{tagCreatedBy: "my-custom-tool"})},
		},
		{
			name:      "preserves a user-provided createdAt",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, map[string]interface{}{tagCreatedAt: "2025-01-01T00:00:00Z"})},
			want:      []map[string]string{defaultTags(map[string]string{tagCreatedAt: "2025-01-01T00:00:00Z"})},
		},
		{
			name: "preserves user-provided default keys in another case",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, map[string]interface{}{
				"CreatedBy": "my-tool", "CREATEDAT": "2025-01-01T00:00:00Z", "SIGS.K8S.IO_CLUSTER-API-PROVIDER-AZURE_CLUSTER_MY-CLUSTER": "shared",
			})},
			want: []map[string]string{{
				"CreatedBy": "my-tool", "CREATEDAT": "2025-01-01T00:00:00Z", "SIGS.K8S.IO_CLUSTER-API-PROVIDER-AZURE_CLUSTER_MY-CLUSTER": "shared",
			}},
		},
		{
			name: "preserves all user-provided defaults, including a shared ownership",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, map[string]interface{}{
				testTagsOwnershipKey: string(infrav1.ResourceLifecycleShared), tagCreatedBy: "my-tool", tagCreatedAt: "2025-01-01T00:00:00Z",
			})},
			want: []map[string]string{{
				testTagsOwnershipKey: string(infrav1.ResourceLifecycleShared), tagCreatedBy: "my-tool", tagCreatedAt: "2025-01-01T00:00:00Z",
			}},
		},
		{
			name:      "adds all defaults to 47 user tags",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, userTags(47))},
			want:      []map[string]string{defaultTags(toStringMap(userTags(47)))},
		},
		{
			name:      "adds the ownership and createdBy defaults to 48 user tags",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, userTags(48))},
			want: []map[string]string{func() map[string]string {
				tags := defaultTags(toStringMap(userTags(48)))
				delete(tags, tagCreatedAt)
				return tags
			}()},
		},
		{
			name:      "adds no defaults to 50 user tags",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName, userTags(50))},
			want:      []map[string]string{toStringMap(userTags(50))},
		},
		{
			name:          "doesn't set createdAt for a zero time",
			zeroCreatedAt: true,
			resources:     []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName)},
			want: []map[string]string{{
				testTagsOwnershipKey: string(infrav1.ResourceLifecycleOwned), tagCreatedBy: tagCreatedByValue,
			}},
		},
		{
			name:          "doesn't set the ownership tag without a cluster name",
			noClusterName: true,
			resources:     []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName)},
			want:          []map[string]string{{tagCreatedBy: tagCreatedByValue, tagCreatedAt: testTagsCreatedAt}},
		},
		{
			name: "skips non-ARO resources and other ARO kinds",
			resources: []*unstructured.Unstructured{
				resourceOf("containerservice.azure.com/v1api20231001", "ManagedCluster"),
				aroResource("HcpOpenShiftClustersExternalAuth"),
				aroResource(scope.HcpClusterKindName),
			},
			want: []map[string]string{nil, nil, defaultTags(nil)},
		},
		{
			name: "matches by API group and kind in any API version",
			resources: []*unstructured.Unstructured{
				resourceOf(asoredhatopenshiftv2026.GroupVersion.Group+"/v1api20240610preview", scope.HcpClusterKindName),
			},
			want: []map[string]string{defaultTags(nil)},
		},
		{
			name:      "handles multiple resources",
			resources: []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName), aroResource(scope.HcpNodePoolKindName)},
			want:      []map[string]string{defaultTags(nil), defaultTags(nil)},
		},
		{
			name:      "handles empty resources list",
			resources: []*unstructured.Unstructured{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			clusterName, when := testTagsClusterName, createdAt
			if test.noClusterName {
				clusterName = ""
			}
			if test.zeroCreatedAt {
				when = time.Time{}
			}

			before := make([]*unstructured.Unstructured, len(test.resources))
			for i, u := range test.resources {
				before[i] = u.DeepCopy()
			}
			g.Expect(SetHcpOpenShiftResourceTags(clusterName, when)(t.Context(), test.resources)).To(Succeed())

			g.Expect(test.resources).To(HaveLen(len(test.want)))
			for i, u := range test.resources {
				g.Expect(tagsOf(g, u)).To(Equal(test.want[i]), "resource %d", i)
				// A resource whose tags don't change is left as is.
				if beforeTags := tagsOf(g, before[i]); beforeTags != nil && maps.Equal(beforeTags, test.want[i]) {
					g.Expect(u.Object).To(Equal(before[i].Object), "resource %d must be unchanged", i)
				}
			}
		})
	}
}

func TestSetHcpOpenShiftResourceTagsIsStable(t *testing.T) {
	g := NewWithT(t)
	createdAt := time.Date(2026, 7, 30, 14, 0, 0, 0, time.FixedZone("CEST", 2*60*60))
	us := []*unstructured.Unstructured{aroResource(scope.HcpClusterKindName)}

	mutator := SetHcpOpenShiftResourceTags(testTagsClusterName, createdAt)
	g.Expect(mutator(t.Context(), us)).To(Succeed())
	g.Expect(tagsOf(g, us[0])).To(Equal(defaultTags(nil)), "createdAt must be in UTC")

	first := us[0].DeepCopy()
	g.Expect(mutator(t.Context(), us)).To(Succeed())
	g.Expect(us[0].Object).To(Equal(first.Object))
}

func TestSetHcpOpenShiftResourceTagsErrors(t *testing.T) {
	for name, u := range map[string]*unstructured.Unstructured{
		"tags not a map":         aroResource(scope.HcpClusterKindName, "env=prod"),
		"a tag value not string": aroResource(scope.HcpClusterKindName, map[string]interface{}{"count": int64(123)}),
		"a null tag value":       aroResource(scope.HcpClusterKindName, map[string]interface{}{"owner": nil}),
		"spec not a map": func() *unstructured.Unstructured {
			u := aroResource(scope.HcpNodePoolKindName)
			u.Object["spec"] = "invalid"
			return u
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			err := SetHcpOpenShiftResourceTags(testTagsClusterName, time.Now())(t.Context(), []*unstructured.Unstructured{u})
			g.Expect(err).To(MatchError(ContainSubstring("spec.resources[0].spec")))
			g.Expect(err).To(MatchError(reconcile.TerminalError(nil)), "a spec change is required, so it isn't retried")
		})
	}
}

// TestApplyMutatorsResourceTags checks that the tags survive the JSON round trip of ApplyMutators.
func TestApplyMutatorsResourceTags(t *testing.T) {
	g := NewWithT(t)
	raw, err := aroResource(scope.HcpClusterKindName, nil).MarshalJSON()
	g.Expect(err).NotTo(HaveOccurred())
	us, err := ApplyMutators(t.Context(), []runtime.RawExtension{{Raw: raw}}, SetHcpOpenShiftResourceTags(testTagsClusterName, time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(tagsOf(g, us[0])).To(Equal(defaultTags(nil)))
}
