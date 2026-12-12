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

	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

// SetupWebhookWithManager sets up and registers the webhook with the manager.
func (w *AROClusterWebhook) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &infrav1exp.AROCluster{}).
		WithValidator(w).
		Complete()
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1beta2-arocluster,mutating=false,failurePolicy=fail,groups=infrastructure.cluster.x-k8s.io,resources=aroclusters,versions=v1beta2,name=validation.aroclusters.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// AROClusterWebhook implements a validating webhook for AROCluster.
// It is registered regardless of the ARO feature gate so the installed webhook configuration always has a
// handler: creates are rejected while the gate is disabled, and existing objects can still be updated and deleted.
type AROClusterWebhook struct{}

var _ admission.Validator[*infrav1exp.AROCluster] = &AROClusterWebhook{}

// ValidateCreate implements admission.Validator.
func (w *AROClusterWebhook) ValidateCreate(_ context.Context, c *infrav1exp.AROCluster) (admission.Warnings, error) {
	if !feature.Gates.Enabled(feature.ARO) {
		return nil, aroFeatureDisabledError()
	}
	return nil, validateAROCluster(c)
}

// ValidateUpdate implements admission.Validator.
func (w *AROClusterWebhook) ValidateUpdate(_ context.Context, oldObj, newObj *infrav1exp.AROCluster) (admission.Warnings, error) {
	// Metadata and status changes, such as finalizer removal during cleanup, are always allowed.
	if reflect.DeepEqual(oldObj.Spec, newObj.Spec) {
		return nil, nil
	}
	return nil, validateAROCluster(newObj)
}

// ValidateDelete implements admission.Validator.
func (w *AROClusterWebhook) ValidateDelete(_ context.Context, _ *infrav1exp.AROCluster) (admission.Warnings, error) {
	return nil, nil
}

// validateAROCluster validates the optional embedded resources of an AROCluster.
func validateAROCluster(c *infrav1exp.AROCluster) error {
	_, allErrs := validateEmbeddedResources(c.Spec.Resources, field.NewPath("spec", "resources"))
	return allErrs.ToAggregate()
}
