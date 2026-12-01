//go:build e2e
// +build e2e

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

package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
)

func TestProbeCAPZWebhooks(t *testing.T) {
	identityRef := field.NewPath("spec", "identityRef")
	missingIdentity := field.Required(identityRef, "")
	invalid := func(causes ...*field.Error) *apierrors.StatusError {
		return apierrors.NewInvalid(infrav1.GroupVersion.WithKind(infrav1.AzureClusterKind).GroupKind(), "probe", causes)
	}
	denied := func(name string, status *apierrors.StatusError) error {
		status.ErrStatus.Message = fmt.Sprintf("admission webhook %q denied the request: %s", name, status.ErrStatus.Message)
		return status
	}
	callFailed := func(name string) error {
		return apierrors.NewInternalError(fmt.Errorf("failed calling webhook %q: connection refused", name))
	}

	for _, tc := range []struct {
		name        string
		createErr   error
		wantReady   bool
		wantRefresh bool
	}{
		{name: "dry run succeeds with no webhooks registered"},
		{name: "validator alone returns 500", createErr: denied(azureClusterValidatingWebhook, apierrors.NewInternalError(errors.New("recovered panic")))},
		{name: "both webhooks registered and CAPZ returns the expected denial", createErr: denied(azureClusterValidatingWebhook, invalid(missingIdentity)), wantReady: true},
		{name: "schema requires the same field", createErr: invalid(missingIdentity)},
		{name: "another webhook requires the same field", createErr: denied("other.example.com", invalid(missingIdentity))},
		{name: "CAPZ requires a different field", createErr: denied(azureClusterValidatingWebhook, invalid(field.Required(field.NewPath("spec", "location"), "")))},
		{name: "CAPZ rejects identityRef for a different reason", createErr: denied(azureClusterValidatingWebhook, invalid(field.Forbidden(identityRef, "")))},
		{name: "mutator call failed", createErr: callFailed(azureClusterMutatingWebhook), wantRefresh: true},
		{name: "validator call failed", createErr: callFailed(azureClusterValidatingWebhook), wantRefresh: true},
		{name: "unrelated webhook call failed", createErr: callFailed("other.example.com")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					g.Expect(obj).To(BeAssignableToTypeOf(&infrav1.AzureCluster{}))
					g.Expect((&client.CreateOptions{}).ApplyOptions(opts).DryRun).To(Equal([]string{metav1.DryRunAll}))
					return tc.createErr
				},
			}).Build()
			err := probeCAPZWebhooks(t.Context(), c)
			if tc.wantReady {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
			}
			g.Expect(isCAPZWebhookCallError(err)).To(Equal(tc.wantRefresh))
		})
	}
}

func TestRefreshWebhookConfigurations(t *testing.T) {
	for _, kind := range []client.Object{&admissionregistrationv1.MutatingWebhookConfiguration{}, &admissionregistrationv1.ValidatingWebhookConfiguration{}} {
		for _, tc := range []struct {
			name      string
			provider  string
			injected  bool
			wantPatch bool
		}{
			{name: "capz-injected", provider: "infrastructure-azure", injected: true, wantPatch: true},
			{name: "capz-without-injection", provider: "infrastructure-azure"},
			{name: "other-provider", provider: "cluster-api", injected: true},
			{name: "unlabelled", injected: true},
		} {
			t.Run(fmt.Sprintf("%T/%s", kind, tc.name), func(t *testing.T) {
				g := NewWithT(t)
				obj := kind.DeepCopyObject().(client.Object)
				obj.SetName(tc.name)
				if tc.provider != "" {
					obj.SetLabels(map[string]string{clusterv1.ProviderNameLabel: tc.provider})
				}
				if tc.injected {
					obj.SetAnnotations(map[string]string{caInjectionAnnotation: "system/serving-cert"})
				}
				c := fake.NewClientBuilder().WithObjects(obj).Build()
				g.Expect(refreshWebhookConfigurations(t.Context(), c)).To(Succeed())
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				_, patched := obj.GetAnnotations()[webhookRefreshAnnotation]
				g.Expect(patched).To(Equal(tc.wantPatch))
			})
		}
	}
}
