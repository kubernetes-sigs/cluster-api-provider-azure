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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
)

// These specs run the shared pause and resume logic of ResourceReconciler against the envtest API server, to verify
// its actual server-side apply behavior. The test environment doesn't install the ASO CRDs, so ConfigMaps stand in for
// the ASO resources: ResourceReconciler handles any kind the same way.
var _ = Describe("ResourceReconciler pause and resume", func() {
	const (
		resourceName = "resource"
		otherManager = "other-manager"
	)
	var (
		ctx       context.Context
		c         client.Client
		namespace string
		owner     *infrav1.AzureASOManagedCluster
		key       client.ObjectKey
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		// Read directly from the API server: the manager's cache would make the specs depend on its sync delay.
		c, err = client.New(testEnv.Config, client.Options{Scheme: testEnv.GetScheme()})
		Expect(err).NotTo(HaveOccurred())

		namespace = "pause-" + rand.String(6)
		Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		owner = &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "owner",
				Namespace: namespace,
				UID:       "owner-uid",
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{corev1.SchemeGroupVersion.WithKind("ConfigMap")}),
				},
			},
		}
		key = client.ObjectKey{Namespace: namespace, Name: resourceName}
	})

	desired := func(annotations map[string]string) []*unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("v1")
		u.SetKind("ConfigMap")
		u.SetName(resourceName)
		u.SetAnnotations(annotations)
		u.Object["data"] = map[string]interface{}{"desired": "value"}
		return []*unstructured.Unstructured{u}
	}
	reconciler := func(cl client.Client, annotations map[string]string) *ResourceReconciler {
		return NewResourceReconciler(cl, desired(annotations), owner, &FakeWatcher{})
	}
	get := func() *corev1.ConfigMap {
		cm := &corev1.ConfigMap{}
		Expect(c.Get(ctx, key, cm)).To(Succeed())
		return cm
	}
	managerOf := func(cm *corev1.ConfigMap, field string) []string {
		var managers []string
		for _, mf := range cm.ManagedFields {
			if mf.FieldsV1 != nil && containsField(mf.FieldsV1.GetRawBytes(), field) {
				managers = append(managers, mf.Manager)
			}
		}
		return managers
	}
	// createResource creates the resource as CAPZ does and adds a field of another field manager, standing in for a
	// value ASO defaults.
	createResource := func() {
		Expect(reconciler(c, nil).Reconcile(ctx)).To(Succeed())
		cm := get()
		cm.Data["defaulted"] = "by-aso"
		Expect(c.Update(ctx, cm, client.FieldOwner(otherManager))).To(Succeed())
	}

	It("pauses and resumes without changing other fields or their ownership", func() {
		createResource()

		Expect(reconciler(c, nil).Pause(ctx)).To(Succeed())
		paused := get()
		Expect(paused.Annotations).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicySkip)))
		Expect(paused.Data).To(Equal(map[string]string{"desired": "value", "defaulted": "by-aso"}))
		Expect(managerOf(paused, `"f:defaulted"`)).To(ConsistOf(otherManager))
		Expect(managerOf(paused, `"f:desired"`)).To(ConsistOf(resourceFieldManager))
		Expect(managerOf(paused, `"f:`+asoannotations.ReconcilePolicy+`"`)).To(ConsistOf(pauseFieldManager))

		Expect(reconciler(c, nil).Reconcile(ctx)).To(Succeed())
		resumed := get()
		Expect(resumed.Annotations).NotTo(HaveKey(asoannotations.ReconcilePolicy))
		Expect(resumed.Data).To(Equal(map[string]string{"desired": "value", "defaulted": "by-aso"}))
		Expect(managerOf(resumed, `"f:defaulted"`)).To(ConsistOf(otherManager))
		Expect(isPausedByCAPZ(resumed)).To(BeFalse())
	})

	It("doesn't recreate a resource deleted between Get and Apply", func() {
		createResource()
		cl := interceptedClient(c, func(ctx context.Context) {
			Expect(c.Delete(ctx, get())).To(Succeed())
		})

		Expect(reconciler(cl, nil).Pause(ctx)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue(), "pause must not recreate the resource")
	})

	It("doesn't change a resource recreated between Get and Apply", func() {
		createResource()
		cl := interceptedClient(c, func(ctx context.Context) {
			Expect(c.Delete(ctx, get())).To(Succeed())
			Expect(c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: resourceName}})).To(Succeed())
		})

		Expect(reconciler(cl, nil).Pause(ctx)).To(Succeed())
		Expect(get().Annotations).NotTo(HaveKey(asoannotations.ReconcilePolicy), "pause must not change a recreated resource")
	})

	It("removes the skip policy before deleting a paused resource", func() {
		createResource()
		Expect(reconciler(c, nil).Pause(ctx)).To(Succeed())

		Expect(deleteAndRecordPolicy(ctx, c, reconciler, nil)).To(BeEmpty(), "the skip policy must be removed before the resource is deleted")
		Expect(apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
	})

	It("removes the skip policy of a pause by an earlier CAPZ version before deleting the resource", func() {
		// CAPZ versions before pauseFieldManager paused a resource by applying the desired spec plus the skip policy
		// as resourceFieldManager.
		Expect(reconciler(c, map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}).Reconcile(ctx)).To(Succeed())
		Expect(managerOf(get(), `"f:`+asoannotations.ReconcilePolicy+`"`)).To(ConsistOf(resourceFieldManager))

		Expect(deleteAndRecordPolicy(ctx, c, reconciler, nil)).To(BeEmpty(), "the skip policy must be removed before the resource is deleted")
	})

	It("keeps a skip policy set by the desired spec when deleting the resource", func() {
		userPolicy := map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}
		Expect(reconciler(c, userPolicy).Reconcile(ctx)).To(Succeed())

		Expect(deleteAndRecordPolicy(ctx, c, reconciler, userPolicy)).To(Equal(string(asoannotations.ReconcilePolicySkip)))
	})

	// The webhooks don't reject duplicate entries: the one setting the skip policy takes precedence, in either order.
	for _, skipFirst := range []bool{false, true} {
		It(fmt.Sprintf("keeps a skip policy set by one of duplicate entries of the desired spec when deleting the resource (skip entry first: %t)", skipFirst), func() {
			userPolicy := map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}
			Expect(reconciler(c, userPolicy).Reconcile(ctx)).To(Succeed())
			Expect(managerOf(get(), `"f:`+asoannotations.ReconcilePolicy+`"`)).To(ConsistOf(resourceFieldManager))

			entries := append(desired(nil), desired(userPolicy)...)
			if skipFirst {
				entries = append(desired(userPolicy), desired(nil)...)
			}
			policy := recordPolicyOnDelete(c, func(cl client.Client) error {
				return NewResourceReconciler(cl, entries, owner, &FakeWatcher{}).Delete(ctx)
			})
			Expect(policy).To(Equal(string(asoannotations.ReconcilePolicySkip)), "ASO must keep the Azure resource the user asked to skip")
		})
	}

	It("keeps a skip policy set by the spec when the owner controller deletes the resource", func() {
		userPolicy := map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}
		Expect(reconciler(c, userPolicy).Reconcile(ctx)).To(Succeed())
		raw, err := json.Marshal(desired(userPolicy)[0].Object)
		Expect(err).NotTo(HaveOccurred())
		owner.Spec.Resources = []runtime.RawExtension{{Raw: raw}}

		policy := recordPolicyOnDelete(c, func(cl client.Client) error {
			// The controller passes the owner's spec to the ResourceReconciler it deletes the resources with.
			controller := &AzureASOManagedClusterReconciler{
				newResourceReconciler: func(o *infrav1.AzureASOManagedCluster, resources []*unstructured.Unstructured) resourceReconciler {
					return NewResourceReconciler(cl, resources, o, &FakeWatcher{})
				},
			}
			_, err := controller.reconcileDelete(ctx, owner)
			return err
		})
		Expect(policy).To(Equal(string(asoannotations.ReconcilePolicySkip)), "ASO must keep the Azure resource the user asked to skip")
	})

	It("keeps a skip policy set by the spec when the resource is removed from the spec", func() {
		userPolicy := map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}
		Expect(reconciler(c, userPolicy).Reconcile(ctx)).To(Succeed())
		Expect(managerOf(get(), `"f:`+asoannotations.ReconcilePolicy+`"`)).To(ConsistOf(resourceFieldManager))

		// The skip policy is owned by resourceFieldManager as after a pause by an earlier CAPZ version, so CAPZ can't
		// tell who set it.
		policy := recordPolicyOnDelete(c, func(cl client.Client) error {
			return NewResourceReconciler(cl, nil, owner, &FakeWatcher{}).Reconcile(ctx)
		})
		Expect(policy).To(Equal(string(asoannotations.ReconcilePolicySkip)), "ASO must keep the Azure resource the user asked to skip")
	})

	It("keeps a skip policy when the desired spec isn't known", func() {
		Expect(reconciler(c, map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}).Reconcile(ctx)).To(Succeed())

		policy := recordPolicyOnDelete(c, func(cl client.Client) error {
			return NewResourceReconciler(cl, nil, owner, &FakeWatcher{}).Delete(ctx)
		})
		Expect(policy).To(Equal(string(asoannotations.ReconcilePolicySkip)))
	})

	It("reports a reconcile policy set by another field manager instead of taking it over", func() {
		createResource()
		cm := get()
		cm.Annotations = map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicyManage)}
		Expect(c.Update(ctx, cm, client.FieldOwner(otherManager))).To(Succeed())

		err := reconciler(c, nil).Pause(ctx)
		Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
		Expect(err).To(MatchError(ContainSubstring(`is "manage", set outside of CAPZ`)))
		Expect(get().Annotations).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicyManage)))
	})
})

// interceptedClient returns c, calling beforeApply before it passes on an Apply.
func interceptedClient(c client.Client, beforeApply func(context.Context)) client.Client {
	return interceptor.NewClient(withWatch{c}, interceptor.Funcs{
		Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			beforeApply(ctx)
			return cl.Apply(ctx, obj, opts...)
		},
	})
}

// deleteAndRecordPolicy deletes the resources of reconciler with the desired annotations, and returns the ASO
// reconcile policy the resource had when CAPZ deleted it.
func deleteAndRecordPolicy(ctx context.Context, c client.Client, reconciler func(client.Client, map[string]string) *ResourceReconciler, annotations map[string]string) string {
	return recordPolicyOnDelete(c, func(cl client.Client) error {
		return reconciler(cl, annotations).Delete(ctx)
	})
}

// recordPolicyOnDelete runs action with a client that records the ASO reconcile policy a resource has when it's
// deleted, and returns that policy. It fails if action doesn't delete a resource.
func recordPolicyOnDelete(c client.Client, action func(client.Client) error) string {
	var policy string
	deleted := false
	cl := interceptor.NewClient(withWatch{c}, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			current := &corev1.ConfigMap{}
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(obj), current)).To(Succeed())
			policy = current.Annotations[asoannotations.ReconcilePolicy]
			deleted = true
			return cl.Delete(ctx, obj, opts...)
		},
	})
	Expect(action(cl)).To(Succeed())
	Expect(deleted).To(BeTrue(), "the resource wasn't deleted")
	return policy
}

// withWatch adapts a client.Client to the client.WithWatch the interceptor wraps. The specs don't watch.
type withWatch struct {
	client.Client
}

func (withWatch) Watch(context.Context, client.ObjectList, ...client.ListOption) (watch.Interface, error) {
	return nil, errors.New("watch is not supported")
}

func containsField(fieldsV1 []byte, field string) bool {
	return strings.Contains(string(fieldsV1), field)
}
