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

package controllers

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
)

// TestNamespaceNotAllowedByIdentityConditions walks an owner from Ready through a denial and back.
func TestNamespaceNotAllowedByIdentityConditions(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	ref := &corev1.ObjectReference{Name: "identity", Namespace: "identity-ns"}
	owners := map[string]func() v1beta1conditions.Setter{
		infrav1.AzureClusterKind: func() v1beta1conditions.Setter {
			return &infrav1.AzureCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       infrav1.AzureClusterSpec{AzureClusterClassSpec: infrav1.AzureClusterClassSpec{IdentityRef: ref}},
			}
		},
		infrav1.AzureManagedControlPlaneKind: func() v1beta1conditions.Setter {
			cp := &infrav1.AzureManagedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"}}
			cp.Spec.IdentityRef = ref
			return cp
		},
	}

	for kind, newOwner := range owners {
		t.Run(kind, func(t *testing.T) {
			g := NewWithT(t)
			owner := newOwner()
			v1beta1conditions.MarkTrue(owner, clusterv1beta1.ReadyCondition)
			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace},
				Spec:       infrav1.AzureClusterIdentitySpec{AllowedNamespaces: &infrav1.AllowedNamespaces{NamespaceList: []string{"other"}}},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner, identity).
				WithStatusSubresource(&infrav1.AzureCluster{}, &infrav1.AzureManagedControlPlane{}).Build()

			// Denied: scope creation fails and the condition is patched directly onto the owner as read.
			current := newOwner()
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(owner), current)).To(Succeed())
			markNamespaceNotAllowedByIdentity(t.Context(), c, current, errors.WithStack(scope.ErrNamespaceNotAllowedByIdentity))
			denied := newOwner()
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(owner), denied)).To(Succeed())
			g.Expect(v1beta1conditions.GetReason(denied, infrav1.NetworkInfrastructureReadyCondition)).To(Equal(infrav1.NamespaceNotAllowedByIdentity))
			g.Expect(v1beta1conditions.IsFalse(denied, clusterv1beta1.ReadyCondition)).To(BeTrue(), "Ready must not stay True while denied")

			// Allowed again: EnsureClusterIdentity clears the failure, and the scope recomputes Ready when it patches.
			identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
			g.Expect(c.Update(t.Context(), identity)).To(Succeed())
			g.Expect(EnsureClusterIdentity(t.Context(), c, denied, ref, "test")).To(Succeed())
			g.Expect(v1beta1conditions.Has(denied, infrav1.NetworkInfrastructureReadyCondition)).To(BeFalse())
			v1beta1conditions.SetSummary(denied)
			g.Expect(v1beta1conditions.IsFalse(denied, clusterv1beta1.ReadyCondition)).To(BeFalse(), "Ready must not stay False once access is restored")

			// With another condition present, Ready is summarized from it again.
			v1beta1conditions.MarkTrue(denied, infrav1.ResourceGroupReadyCondition)
			v1beta1conditions.SetSummary(denied)
			g.Expect(v1beta1conditions.IsTrue(denied, clusterv1beta1.ReadyCondition)).To(BeTrue())
		})
	}
}

// TestEnsureClusterIdentityTransientError checks that a failure to evaluate allowedNamespaces is returned
// as is, and isn't reported as a denial.
func TestEnsureClusterIdentityTransientError(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	owner := &infrav1.AzureCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "default"}}
	identity := &infrav1.AzureClusterIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: "identity-ns"},
		Spec: infrav1.AzureClusterIdentitySpec{AllowedNamespaces: &infrav1.AllowedNamespaces{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}},
		}},
	}
	namespaceGets := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner, identity).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				namespaceGets++
				return errors.New("get failed")
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()

	err := EnsureClusterIdentity(t.Context(), c, owner, &corev1.ObjectReference{Name: identity.Name, Namespace: identity.Namespace}, "test")
	g.Expect(err).To(MatchError(ContainSubstring("get failed")))
	g.Expect(errors.Is(err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeFalse())
	g.Expect(namespaceGets).To(Equal(1))
	g.Expect(v1beta1conditions.Has(owner, infrav1.NetworkInfrastructureReadyCondition)).To(BeFalse())
}

// TestAzureClusterIdentityNotFoundCondition checks that a deleted identity is reported and cleared too.
func TestAzureClusterIdentityNotFoundCondition(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)

	owner := &infrav1.AzureCluster{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"}}
	v1beta1conditions.MarkTrue(owner, clusterv1beta1.ReadyCondition)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner).WithStatusSubresource(&infrav1.AzureCluster{}).Build()
	current := &infrav1.AzureCluster{}
	g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(owner), current)).To(Succeed())

	_, err := scope.GetAllowedClusterIdentity(t.Context(), c, &corev1.ObjectReference{Name: "gone", Namespace: "identity-ns"}, "default")
	markNamespaceNotAllowedByIdentity(t.Context(), c, current, err)
	g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(owner), current)).To(Succeed())
	g.Expect(v1beta1conditions.GetReason(current, infrav1.NetworkInfrastructureReadyCondition)).To(Equal(azureClusterIdentityNotFoundReason))
	g.Expect(v1beta1conditions.IsFalse(current, clusterv1beta1.ReadyCondition)).To(BeTrue())

	clearNamespaceNotAllowedByIdentity(current)
	g.Expect(v1beta1conditions.Has(current, infrav1.NetworkInfrastructureReadyCondition)).To(BeFalse())
	g.Expect(v1beta1conditions.IsFalse(current, clusterv1beta1.ReadyCondition)).To(BeFalse())

	// Other NotFound errors, such as a missing client secret, aren't reported as a missing identity.
	markNamespaceNotAllowedByIdentity(t.Context(), c, current, errors.Wrap(apierrors.NewNotFound(corev1.Resource("secrets"), "fooSecret"), "Unable to fetch ClientSecret"))
	g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(owner), current)).To(Succeed())
	g.Expect(v1beta1conditions.GetReason(current, infrav1.NetworkInfrastructureReadyCondition)).To(Equal(azureClusterIdentityNotFoundReason), "unchanged by the unrelated error")
}
