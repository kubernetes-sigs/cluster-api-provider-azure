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
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

const (
	// aroHCPGroup is the ASO API group of the ARO HCP resources.
	aroHCPGroup = "redhatopenshift.azure.com"

	hcpOpenShiftClusterKind              = "HcpOpenShiftCluster"
	hcpOpenShiftClustersExternalAuthKind = "HcpOpenShiftClustersExternalAuth"
	hcpOpenShiftClustersNodePoolKind     = "HcpOpenShiftClustersNodePool"
)

// aroFeatureDisabledError rejects the creation of an ARO resource while the ARO feature gate is disabled.
func aroFeatureDisabledError() error {
	return field.Forbidden(
		field.NewPath("spec"),
		fmt.Sprintf("can be set only if the %s feature flag is enabled", feature.ARO),
	)
}

// embeddedResource is an embedded ASO resource whose envelope passed validation.
type embeddedResource struct {
	obj  *unstructured.Unstructured
	gvk  schema.GroupVersionKind
	path *field.Path
}

// validateEmbeddedResources checks that every embedded resource is a JSON object with apiVersion, kind and
// metadata.name. It returns the resources that passed these checks, for kind-specific validation by the caller.
func validateEmbeddedResources(resources []runtime.RawExtension, basePath *field.Path) ([]embeddedResource, field.ErrorList) {
	var valid []embeddedResource
	var allErrs field.ErrorList

	for i := range resources {
		resourcePath := basePath.Index(i)
		raw := resources[i].Raw
		if raw == nil {
			allErrs = append(allErrs, field.Required(resourcePath, "resource cannot be empty"))
			continue
		}

		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			allErrs = append(allErrs, field.Invalid(resourcePath, string(raw), fmt.Sprintf("resource must be a valid JSON object: %v", err)))
			continue
		}
		if obj == nil {
			allErrs = append(allErrs, field.Invalid(resourcePath, string(raw), "resource must be a JSON object"))
			continue
		}

		var resourceErrs field.ErrorList
		apiVersion, _ := obj["apiVersion"].(string)
		var gv schema.GroupVersion
		if apiVersion == "" {
			resourceErrs = append(resourceErrs, field.Required(resourcePath.Child("apiVersion"), "resource must have apiVersion"))
		} else {
			var err error
			if gv, err = schema.ParseGroupVersion(apiVersion); err != nil {
				resourceErrs = append(resourceErrs, field.Invalid(resourcePath.Child("apiVersion"), apiVersion, err.Error()))
			}
		}

		kind, _ := obj["kind"].(string)
		if kind == "" {
			resourceErrs = append(resourceErrs, field.Required(resourcePath.Child("kind"), "resource must have kind"))
		}

		if metadata, ok := obj["metadata"].(map[string]any); !ok {
			resourceErrs = append(resourceErrs, field.Required(resourcePath.Child("metadata"), "resource must have metadata"))
		} else if name, _ := metadata["name"].(string); name == "" {
			resourceErrs = append(resourceErrs, field.Required(resourcePath.Child("metadata", "name"), "resource must have metadata.name"))
		}

		if len(resourceErrs) > 0 {
			allErrs = append(allErrs, resourceErrs...)
			continue
		}
		valid = append(valid, embeddedResource{
			obj:  &unstructured.Unstructured{Object: obj},
			gvk:  gv.WithKind(kind),
			path: resourcePath,
		})
	}

	return valid, allErrs
}

// isARO reports whether the resource is the given kind from the ARO HCP API group.
func (r embeddedResource) isARO(kind string) bool {
	return r.gvk.Group == aroHCPGroup && r.gvk.Kind == kind
}
