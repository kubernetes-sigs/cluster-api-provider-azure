/*
Copyright The Kubernetes Authors.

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
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
)

func validateAzureClusterIdentity(old, c *infrav1.AzureClusterIdentity) (admission.Warnings, error) {
	var allErrs field.ErrorList
	var warnings admission.Warnings
	if c.Spec.Type != infrav1.UserAssignedMSI && c.Spec.ResourceID != "" { //nolint:staticcheck
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "resourceID"), c.Spec.ResourceID)) //nolint:staticcheck
	}
	if c.Spec.Type != infrav1.UserAssignedIdentityCredential && (c.Spec.UserAssignedIdentityCredentialsPath != "" || c.Spec.UserAssignedIdentityCredentialsCloudType != "") {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "userAssignedIdentityCredentialsPath"), fmt.Sprintf("%s can only be set when AzureClusterIdentity is of type UserAssignedIdentityCredential", c.Spec.UserAssignedIdentityCredentialsPath)))
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "userAssignedIdentityCredentialsCloudType"), fmt.Sprintf("%s can only be set when AzureClusterIdentity is of type UserAssignedIdentityCredential ", c.Spec.UserAssignedIdentityCredentialsCloudType)))
	}
	if c.Spec.Type == infrav1.AzureCLI {
		if c.Spec.ClientSecret.Name != "" {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "clientSecret"), "cannot be set when type is AzureCLI"))
		}
		if c.Spec.CertPath != "" {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "certPath"), "cannot be set when type is AzureCLI"))
		}
	}
	if c.Spec.Type != infrav1.AzureCLI && c.Spec.CertPath != "" {
		if err := azure.ValidateIdentityCertPath(c.Spec.CertPath); err != nil {
			// Reject new or changed paths. An unchanged path stored before this
			// check existed only warns, so the object can still be edited, for
			// example to switch to spec.clientSecret. The controllers refuse to
			// read it either way.
			if old != nil && old.Spec.CertPath == c.Spec.CertPath {
				warnings = append(warnings, fmt.Sprintf("spec.certPath: %v; the controller will not read this file", err))
			} else {
				allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "certPath"), c.Spec.CertPath, err.Error()))
			}
		}
	}
	if c.Spec.Type == infrav1.UserAssignedIdentityCredential {
		if err := azure.ValidateIdentityCredentialsPath(c.Spec.UserAssignedIdentityCredentialsPath); err != nil {
			// As for certPath: reject new or changed paths, and only warn about
			// an unchanged one stored before this check existed, so the object
			// can still be edited, for example to move the path into an allowed
			// directory. The controllers refuse to read it either way.
			if old != nil && old.Spec.UserAssignedIdentityCredentialsPath == c.Spec.UserAssignedIdentityCredentialsPath {
				warnings = append(warnings, fmt.Sprintf("spec.userAssignedIdentityCredentialsPath: %v; the controller will not read this file", err))
			} else {
				allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "userAssignedIdentityCredentialsPath"), c.Spec.UserAssignedIdentityCredentialsPath, err.Error()))
			}
		}
	}
	if len(allErrs) == 0 {
		return warnings, nil
	}
	return warnings, apierrors.NewInvalid(infrav1.GroupVersion.WithKind(infrav1.AzureClusterIdentityKind).GroupKind(), c.Name, allErrs)
}

// validateClientSecretNamespace rejects a spec.clientSecret reference to a
// Secret outside the identity's own namespace. The controllers enforce the
// same rule before every Secret read, so objects stored before this check
// existed cannot use such a reference either.
func validateClientSecretNamespace(old, c *infrav1.AzureClusterIdentity) (admission.Warnings, *field.Error) {
	if infrav1.IsClientSecretNamespaceAllowed(c.Spec.ClientSecret.Namespace, c.Namespace) {
		return nil, nil
	}
	if old != nil && old.Spec.ClientSecret == c.Spec.ClientSecret {
		return admission.Warnings{fmt.Sprintf(
			"spec.clientSecret.namespace %q does not match the AzureClusterIdentity namespace %q; CAPZ will not read this Secret until the reference is fixed",
			c.Spec.ClientSecret.Namespace, c.Namespace)}, nil
	}
	return nil, field.Invalid(field.NewPath("spec", "clientSecret", "namespace"), c.Spec.ClientSecret.Namespace,
		fmt.Sprintf("must be empty or match the AzureClusterIdentity namespace %q; cross-namespace Secret references are not allowed", c.Namespace))
}
