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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidateEmbeddedResources(t *testing.T) {
	tests := []struct {
		name       string
		raw        []byte
		wantFields []string
		wantValid  bool
	}{
		{name: "valid resource", raw: []byte(`{"apiVersion":"redhatopenshift.azure.com/v20260901preview","kind":"HcpOpenShiftCluster","metadata":{"name":"c"}}`), wantValid: true},
		{name: "nil raw", raw: nil, wantFields: []string{"spec.resources[0]"}},
		{name: "invalid JSON", raw: []byte(`{not json`), wantFields: []string{"spec.resources[0]"}},
		{name: "JSON null", raw: []byte(`null`), wantFields: []string{"spec.resources[0]"}},
		{name: "JSON array", raw: []byte(`[]`), wantFields: []string{"spec.resources[0]"}},
		{name: "missing apiVersion", raw: []byte(`{"kind":"K","metadata":{"name":"n"}}`), wantFields: []string{"spec.resources[0].apiVersion"}},
		{name: "invalid apiVersion", raw: []byte(`{"apiVersion":"a/b/c","kind":"K","metadata":{"name":"n"}}`), wantFields: []string{"spec.resources[0].apiVersion"}},
		{name: "missing kind", raw: []byte(`{"apiVersion":"g/v1","metadata":{"name":"n"}}`), wantFields: []string{"spec.resources[0].kind"}},
		{name: "missing metadata", raw: []byte(`{"apiVersion":"g/v1","kind":"K"}`), wantFields: []string{"spec.resources[0].metadata"}},
		{name: "missing metadata.name", raw: []byte(`{"apiVersion":"g/v1","kind":"K","metadata":{}}`), wantFields: []string{"spec.resources[0].metadata.name"}},
		{name: "several missing fields", raw: []byte(`{"metadata":{}}`), wantFields: []string{"spec.resources[0].apiVersion", "spec.resources[0].kind", "spec.resources[0].metadata.name"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			valid, errs := validateEmbeddedResources([]runtime.RawExtension{{Raw: tc.raw}}, field.NewPath("spec", "resources"))
			var fields []string
			for _, err := range errs {
				fields = append(fields, err.Field)
			}
			g.Expect(fields).To(ConsistOf(tc.wantFields))
			if tc.wantValid {
				g.Expect(valid).To(HaveLen(1))
				g.Expect(valid[0].gvk.Group).To(Equal(aroHCPGroup))
				g.Expect(valid[0].isARO(hcpOpenShiftClusterKind)).To(BeTrue())
			} else {
				g.Expect(valid).To(BeEmpty())
			}
		})
	}
}

func TestValidateEmbeddedResourcesIndexesErrors(t *testing.T) {
	g := NewWithT(t)
	resources := []runtime.RawExtension{
		{Raw: []byte(`{"apiVersion":"g/v1","kind":"K","metadata":{"name":"ok"}}`)},
		{Raw: []byte(`{"apiVersion":"g/v1","kind":"K"}`)},
	}
	valid, errs := validateEmbeddedResources(resources, field.NewPath("spec", "resources"))
	g.Expect(valid).To(HaveLen(1))
	g.Expect(errs).To(HaveLen(1))
	g.Expect(errs[0].Field).To(Equal("spec.resources[1].metadata"))
}
