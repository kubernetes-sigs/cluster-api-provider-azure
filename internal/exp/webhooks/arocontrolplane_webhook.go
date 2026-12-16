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
	"context"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	controlplanev1beta2 "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

// SetupWebhookWithManager sets up and registers the webhook with the manager.
func (mw *AROControlPlaneWebhook) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &controlplanev1beta2.AROControlPlane{}).
		WithValidator(mw).
		Complete()
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-controlplane-cluster-x-k8s-io-v1beta2-arocontrolplane,mutating=false,failurePolicy=fail,groups=controlplane.cluster.x-k8s.io,resources=arocontrolplanes,versions=v1beta2,name=validation.arocontrolplanes.controlplane.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// AROControlPlaneWebhook implements a validating webhook for AROControlPlane.
// It is registered regardless of the ARO feature gate so the installed webhook configuration always has a
// handler: creates are rejected while the gate is disabled, and existing objects can still be updated and deleted.
type AROControlPlaneWebhook struct{}

var _ admission.Validator[*controlplanev1beta2.AROControlPlane] = &AROControlPlaneWebhook{}

// ValidateCreate implements admission.Validator.
func (mw *AROControlPlaneWebhook) ValidateCreate(_ context.Context, m *controlplanev1beta2.AROControlPlane) (admission.Warnings, error) {
	if !feature.Gates.Enabled(feature.ARO) {
		return nil, aroFeatureDisabledError()
	}
	return nil, validateAROControlPlane(m)
}

// ValidateUpdate implements admission.Validator.
func (mw *AROControlPlaneWebhook) ValidateUpdate(_ context.Context, oldObj, newObj *controlplanev1beta2.AROControlPlane) (admission.Warnings, error) {
	// Metadata and status changes, such as finalizer removal during cleanup, are always allowed.
	if reflect.DeepEqual(oldObj.Spec, newObj.Spec) {
		return nil, nil
	}
	return nil, validateAROControlPlane(newObj)
}

// ValidateDelete implements admission.Validator.
func (mw *AROControlPlaneWebhook) ValidateDelete(_ context.Context, _ *controlplanev1beta2.AROControlPlane) (admission.Warnings, error) {
	return nil, nil
}

// validateAROControlPlane validates the identity reference and the embedded resources of an AROControlPlane.
func validateAROControlPlane(m *controlplanev1beta2.AROControlPlane) error {
	resourcesPath := field.NewPath("spec", "resources")
	if len(m.Spec.Resources) == 0 {
		return field.ErrorList{field.Required(resourcesPath, "at least one resource must be specified")}.ToAggregate()
	}

	var allErrs field.ErrorList
	if m.Spec.IdentityRef != nil && m.Spec.IdentityRef.Name == "" {
		allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "identityRef", "name"), m.Spec.IdentityRef.Name, "cannot be empty"))
	}

	resources, errs := validateEmbeddedResources(m.Spec.Resources, resourcesPath)
	allErrs = append(allErrs, errs...)
	hasCluster := false
	for _, r := range resources {
		// An AROControlPlane manages only the HcpOpenShiftCluster and its ExternalAuths, in its own namespace. The
		// AROCluster manages the infrastructure they reference, and the AROMachinePools the node pools.
		if !r.isARO(hcpOpenShiftClusterKind) && !r.isARO(hcpOpenShiftClustersExternalAuthKind) {
			allErrs = append(allErrs, field.NotSupported(r.path.Child("kind"), r.gvk.GroupKind().String(),
				[]string{hcpOpenShiftClusterKind + "." + aroHCPGroup, hcpOpenShiftClustersExternalAuthKind + "." + aroHCPGroup}))
			continue
		}
		if ns := r.obj.GetNamespace(); ns != "" && ns != m.Namespace {
			allErrs = append(allErrs, field.Invalid(r.path.Child("metadata", "namespace"), ns,
				"must be empty or the namespace of the AROControlPlane, "+m.Namespace))
		}
		if !r.isARO(hcpOpenShiftClusterKind) {
			continue
		}
		hasCluster = true
		allErrs = append(allErrs, validateHcpOpenShiftClusterName(r)...)
		// CAPZ does not create the KMS key, so the key name and version must be set directly or imported from a
		// ConfigMap, for example one written by an ASO VaultKey.
		allErrs = append(allErrs, validateEncryptionKey(r)...)
	}
	// A malformed entry is reported above and may be the intended cluster, so only require one when all entries parse.
	if !hasCluster && len(errs) == 0 {
		allErrs = append(allErrs, field.Required(resourcesPath,
			"at least one "+hcpOpenShiftClusterKind+" resource from the "+aroHCPGroup+" group must be specified"))
	}
	return allErrs.ToAggregate()
}

// validateHcpOpenShiftClusterName rejects Azure cluster names containing the reserved words "microsoft" or
// "windows". The Azure name is spec.azureName, or metadata.name when azureName is not set.
func validateHcpOpenShiftClusterName(r embeddedResource) field.ErrorList {
	name, path := r.obj.GetName(), r.path.Child("metadata", "name")
	if azureName, _, _ := unstructured.NestedString(r.obj.Object, "spec", "azureName"); azureName != "" {
		name, path = azureName, r.path.Child("spec", "azureName")
	}
	if lName := strings.ToLower(name); strings.Contains(lName, "microsoft") || strings.Contains(lName, "windows") {
		return field.ErrorList{field.Invalid(path, name,
			"cluster name is invalid because 'MICROSOFT' and 'WINDOWS' can't be used as either a whole word or a substring in the name")}
	}
	return nil
}

const (
	activeKeyNameField    = "name"
	activeKeyVersionField = "version"
)

// validateEncryptionKey requires the name and version of
// spec.properties.etcd.dataEncryption.customerManaged.kms.activeKey when KMS encryption is configured on an
// HcpOpenShiftCluster. Each may be set directly (name, version) or imported from a ConfigMap
// (nameFromConfig, versionFromConfig).
func validateEncryptionKey(r embeddedResource) field.ErrorList {
	kmsFields := []string{"spec", "properties", "etcd", "dataEncryption", "customerManaged", "kms"}
	kms, found, _ := unstructured.NestedMap(r.obj.Object, kmsFields...)
	if !found || kms == nil {
		return nil
	}

	activeKeyPath := r.path.Child(kmsFields[0], kmsFields[1:]...).Child("activeKey")
	activeKey, ok := kms["activeKey"].(map[string]any)
	if !ok {
		return field.ErrorList{field.Required(activeKeyPath, "activeKey is required when KMS encryption is configured")}
	}
	var allErrs field.ErrorList
	for _, f := range []string{activeKeyNameField, activeKeyVersionField} {
		if !hasValueOrConfigRef(activeKey, f) {
			allErrs = append(allErrs, field.Required(activeKeyPath.Child(f),
				"activeKey."+f+" or a complete activeKey."+f+"FromConfig reference (name and key) is required when KMS encryption is configured"))
		}
	}
	return allErrs
}

// hasValueOrConfigRef reports whether m sets field to a non-empty string or sets fieldFromConfig to a ConfigMap
// reference with a non-empty name and key.
func hasValueOrConfigRef(m map[string]any, field string) bool {
	if v, _ := m[field].(string); strings.TrimSpace(v) != "" {
		return true
	}
	ref, _ := m[field+"FromConfig"].(map[string]any)
	name, _ := ref["name"].(string)
	key, _ := ref["key"].(string)
	return strings.TrimSpace(name) != "" && strings.TrimSpace(key) != ""
}
