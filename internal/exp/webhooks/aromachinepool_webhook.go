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
func (mw *AROMachinePoolWebhook) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &infrav1exp.AROMachinePool{}).
		WithValidator(mw).
		Complete()
}

//+kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1beta2-aromachinepool,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=aromachinepools,versions=v1beta2,name=validation.aromachinepools.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// AROMachinePoolWebhook implements a validating webhook for AROMachinePool.
// It is registered regardless of the ARO feature gate so the installed webhook configuration always has a
// handler: creates are rejected while the gate is disabled, and existing objects can still be updated and deleted.
type AROMachinePoolWebhook struct{}

var _ admission.Validator[*infrav1exp.AROMachinePool] = &AROMachinePoolWebhook{}

// ValidateCreate implements admission.Validator.
func (mw *AROMachinePoolWebhook) ValidateCreate(_ context.Context, m *infrav1exp.AROMachinePool) (admission.Warnings, error) {
	if !feature.Gates.Enabled(feature.ARO) {
		return nil, aroFeatureDisabledError()
	}
	return nil, validateAROMachinePool(m)
}

// ValidateUpdate implements admission.Validator.
func (mw *AROMachinePoolWebhook) ValidateUpdate(_ context.Context, oldObj, newObj *infrav1exp.AROMachinePool) (admission.Warnings, error) {
	// Metadata and status changes, such as finalizer removal during cleanup, are always allowed.
	if reflect.DeepEqual(oldObj.Spec, newObj.Spec) {
		return nil, nil
	}
	return nil, validateAROMachinePool(newObj)
}

// ValidateDelete implements admission.Validator.
func (mw *AROMachinePoolWebhook) ValidateDelete(_ context.Context, _ *infrav1exp.AROMachinePool) (admission.Warnings, error) {
	return nil, nil
}

// validateAROMachinePool requires exactly one HcpOpenShiftClustersNodePool among the embedded resources, in the
// namespace of the AROMachinePool. An AROMachinePool manages only its node pool: the AROCluster manages the
// infrastructure it references, and the AROControlPlane the HcpOpenShiftCluster.
func validateAROMachinePool(m *infrav1exp.AROMachinePool) error {
	resourcesPath := field.NewPath("spec", "resources")
	if len(m.Spec.Resources) != 1 {
		return field.ErrorList{field.Invalid(resourcesPath, len(m.Spec.Resources),
			"exactly one "+hcpOpenShiftClustersNodePoolKind+" resource from the "+aroHCPGroup+" group must be specified")}.ToAggregate()
	}

	resources, allErrs := validateEmbeddedResources(m.Spec.Resources, resourcesPath)
	for _, r := range resources {
		if !r.isARO(hcpOpenShiftClustersNodePoolKind) {
			allErrs = append(allErrs, field.NotSupported(r.path.Child("kind"), r.gvk.GroupKind().String(),
				[]string{hcpOpenShiftClustersNodePoolKind + "." + aroHCPGroup}))
			continue
		}
		if ns := r.obj.GetNamespace(); ns != "" && ns != m.Namespace {
			allErrs = append(allErrs, field.Invalid(r.path.Child("metadata", "namespace"), ns,
				"must be empty or the namespace of the AROMachinePool, "+m.Namespace))
		}
	}
	return allErrs.ToAggregate()
}
