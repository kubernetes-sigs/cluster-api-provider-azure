/*
Copyright 2024 The Kubernetes Authors.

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
	"errors"
	"testing"

	asoresourcesv1 "github.com/Azure/azure-service-operator/v2/api/resources/v1api20200601"
	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	"github.com/Azure/azure-service-operator/v2/pkg/genruntime/conditions"
	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/onsi/gomega/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
)

type FakeWatcher struct {
	watching map[string]struct{}
}

func (w *FakeWatcher) Watch(_ logr.Logger, obj client.Object, _ handler.EventHandler, _ ...predicate.Predicate) error {
	if w.watching == nil {
		w.watching = make(map[string]struct{})
	}
	w.watching[obj.GetObjectKind().GroupVersionKind().GroupKind().String()] = struct{}{}
	return nil
}

func TestResourceReconcilerReconcile(t *testing.T) {
	ctx := t.Context()

	s := runtime.NewScheme()
	sb := runtime.NewSchemeBuilder(
		infrav1.AddToScheme,
		asoresourcesv1.AddToScheme,
	)
	NewGomegaWithT(t).Expect(sb.AddToScheme(s)).To(Succeed())

	fakeClientBuilder := func() *fakeclient.ClientBuilder {
		return fakeclient.NewClientBuilder().
			WithScheme(s).
			WithStatusSubresource(&infrav1.AzureASOManagedCluster{})
	}

	t.Run("empty resources", func(t *testing.T) {
		g := NewGomegaWithT(t)

		r := &ResourceReconciler{
			resources: []*unstructured.Unstructured{},
			owner:     &infrav1.AzureASOManagedCluster{},
		}
		err := r.Reconcile(ctx)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("acknowledge new types", func(t *testing.T) {
		g := NewGomegaWithT(t)

		w := &FakeWatcher{}

		asoManagedCluster := &infrav1.AzureASOManagedCluster{}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().Build(),
			resources: []*unstructured.Unstructured{
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg1",
					},
				}),
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg2",
					},
				}),
			},
			owner:   asoManagedCluster,
			watcher: w,
		}

		err := r.Reconcile(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(w.watching).To(BeEmpty())
		g.Expect(asoManagedCluster.Annotations).To(HaveKeyWithValue(ownedKindsAnnotation, getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")})))

		resourcesStatuses := asoManagedCluster.Status.Resources
		g.Expect(resourcesStatuses).To(HaveLen(2))
		g.Expect(resourcesStatuses[0].Resource.Name).To(Equal("rg1"))
		g.Expect(resourcesStatuses[0].Ready).To(BeFalse())
		g.Expect(resourcesStatuses[1].Resource.Name).To(Equal("rg2"))
		g.Expect(resourcesStatuses[1].Ready).To(BeFalse())

		resourceGroups := new(asoresourcesv1.ResourceGroupList)
		g.Expect(r.List(ctx, resourceGroups)).To(Succeed())
		g.Expect(resourceGroups.Items).To(BeEmpty(), "Resources should not have been created")
	})

	t.Run("create resources with acknowledged types", func(t *testing.T) {
		g := NewGomegaWithT(t)

		asoManagedCluster := &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
				},
			},
		}

		w := &FakeWatcher{}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().Build(),
			resources: []*unstructured.Unstructured{
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg1",
					},
					// Status normally wouldn't be defined here. This simulates the server response after a PATCH.
					Status: asoresourcesv1.ResourceGroup_STATUS{
						Conditions: []conditions.Condition{
							{
								Type:   conditions.ConditionTypeReady,
								Status: metav1.ConditionTrue,
							},
						},
					},
				}),
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg2",
					},
					Status: asoresourcesv1.ResourceGroup_STATUS{
						Conditions: []conditions.Condition{
							{
								Type:   conditions.ConditionTypeReady,
								Status: metav1.ConditionFalse,
							},
						},
					},
				}),
			},
			owner:   asoManagedCluster,
			watcher: w,
		}

		err := r.Reconcile(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(w.watching).To(HaveKey("ResourceGroup.resources.azure.com"))
		g.Expect(asoManagedCluster.Annotations).To(HaveKeyWithValue(ownedKindsAnnotation, getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")})))

		resourcesStatuses := asoManagedCluster.Status.Resources
		g.Expect(resourcesStatuses).To(HaveLen(2))
		g.Expect(resourcesStatuses[0].Resource.Name).To(Equal("rg1"))
		g.Expect(resourcesStatuses[0].Ready).To(BeTrue())
		g.Expect(resourcesStatuses[1].Resource.Name).To(Equal("rg2"))
		g.Expect(resourcesStatuses[1].Ready).To(BeFalse())

		resourceGroups := new(asoresourcesv1.ResourceGroupList)
		g.Expect(r.List(ctx, resourceGroups)).To(Succeed())
		g.Expect(resourceGroups.Items).To(ConsistOf(
			HaveField("Name", "rg1"),
			HaveField("Name", "rg2"),
		), "Expected ResourceGroups should have been created")
	})

	t.Run("delete stale resources", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
				},
			},
		}
		ownerGVK, err := apiutil.GVKForObject(owner, s)
		g.Expect(err).NotTo(HaveOccurred())
		controlledByOwner := []metav1.OwnerReference{
			*metav1.NewControllerRef(owner, ownerGVK),
		}

		objs := []client.Object{
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "rg0",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "rg1",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "rg2",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "rg3",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledByOwner,
					Finalizers:      []string{"still deleting"},
				},
			},
		}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().
				WithObjects(objs...).
				Build(),
			resources: []*unstructured.Unstructured{
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg1",
					},
				}),
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg2",
					},
				}),
			},
			owner:   owner,
			watcher: &FakeWatcher{},
		}

		err = r.Reconcile(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(owner.Annotations).To(HaveKeyWithValue(ownedKindsAnnotation, getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")})))

		resourcesStatuses := owner.Status.Resources
		g.Expect(resourcesStatuses).To(HaveLen(3))
		// rg0 should be deleted and gone
		g.Expect(resourcesStatuses[0].Resource.Name).To(Equal("rg1"))
		g.Expect(resourcesStatuses[1].Resource.Name).To(Equal("rg2"))
		g.Expect(resourcesStatuses[2].Resource.Name).To(Equal("rg3"))

		err = r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "rg0"}, &asoresourcesv1.ResourceGroup{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "err is not a NotFound error")

		err = r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "rg1"}, &asoresourcesv1.ResourceGroup{})
		g.Expect(err).NotTo(HaveOccurred())

		err = r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "rg2"}, &asoresourcesv1.ResourceGroup{})
		g.Expect(err).NotTo(HaveOccurred())

		rg3 := &asoresourcesv1.ResourceGroup{}
		err = r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "rg3"}, rg3)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(rg3.GetDeletionTimestamp().IsZero()).To(BeFalse(), "resource does not have expected deletion timestamp")
	})
}

func TestResourceReconcilerPause(t *testing.T) {
	ctx := t.Context()

	s := runtime.NewScheme()
	sb := runtime.NewSchemeBuilder(
		infrav1.AddToScheme,
		asoresourcesv1.AddToScheme,
	)
	NewGomegaWithT(t).Expect(sb.AddToScheme(s)).To(Succeed())

	fakeClientBuilder := func() *fakeclient.ClientBuilder {
		return fakeclient.NewClientBuilder().
			WithScheme(s).
			WithStatusSubresource(&infrav1.AzureASOManagedCluster{}).
			WithReturnManagedFields()
	}

	t.Run("empty resources", func(t *testing.T) {
		g := NewGomegaWithT(t)

		r := &ResourceReconciler{
			resources: []*unstructured.Unstructured{},
			owner:     &infrav1.AzureASOManagedCluster{},
		}

		g.Expect(r.Pause(ctx)).To(Succeed())
	})

	t.Run("pause several resources", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
				},
			},
		}

		objs := []client.Object{
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "rg1",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "rg2",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "deleted from spec",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
					Finalizers:      []string{"still deleting"},
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "not-owned",
					Namespace: owner.Namespace,
				},
			},
		}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().
				WithObjects(objs...).
				Build(),
			resources: []*unstructured.Unstructured{
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg1",
					},
				}),
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rg2",
					},
				}),
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "not-yet-created",
					},
				}),
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name: "not-owned",
					},
				}),
			},
			owner: owner,
		}

		g.Expect(r.Pause(ctx)).To(Succeed())

		haveNameAndAnnotations := func(name string, haveAnnotations types.GomegaMatcher) types.GomegaMatcher {
			return gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name":        Equal(name),
					"Annotations": haveAnnotations,
				}),
			})
		}

		resourceGroups := new(asoresourcesv1.ResourceGroupList)
		g.Expect(r.List(ctx, resourceGroups)).To(Succeed())
		g.Expect(resourceGroups.Items).To(ConsistOf(
			haveNameAndAnnotations("deleted from spec", BeEmpty()),
			haveNameAndAnnotations("not-owned", BeEmpty()),
			haveNameAndAnnotations("rg1", HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicySkip))),
			haveNameAndAnnotations("rg2", HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicySkip))),
		), "Pause should update only existing resources controlled by the owner and never create one")
		for _, rg := range resourceGroups.Items {
			if rg.Name == "rg1" || rg.Name == "rg2" {
				g.Expect(metav1.IsControlledBy(&rg, owner)).To(BeTrue(), "pause must keep the controller reference of %s", rg.Name)
			}
		}
	})

	t.Run("pause does not apply pending spec changes", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				UID:       "owner-uid",
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
				},
			},
		}
		live := &asoresourcesv1.ResourceGroup{
			TypeMeta: rgTypeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:            "rg",
				Namespace:       owner.Namespace,
				OwnerReferences: controlledBy(g, s, owner),
				Labels:          map[string]string{"live-label": "live"},
				Annotations:     map[string]string{"live-annotation": "live"},
			},
			Spec: asoresourcesv1.ResourceGroup_Spec{
				Location: ptr.To("westus"),
				Tags:     map[string]string{"tag": "live"},
			},
		}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().WithObjects(live).Build(),
			resources: []*unstructured.Unstructured{
				rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "rg",
						Labels: map[string]string{"desired-label": "desired"},
					},
					Spec: asoresourcesv1.ResourceGroup_Spec{
						Location: ptr.To("eastus"),
						Tags:     map[string]string{"tag": "desired"},
					},
				}),
			},
			owner: owner,
		}

		g.Expect(r.Pause(ctx)).To(Succeed())

		paused := &asoresourcesv1.ResourceGroup{}
		g.Expect(r.Get(ctx, client.ObjectKeyFromObject(live), paused)).To(Succeed())
		g.Expect(paused.Spec).To(Equal(live.Spec), "pause must not apply the desired spec")
		g.Expect(paused.Labels).To(Equal(live.Labels))
		g.Expect(paused.Annotations).To(Equal(map[string]string{
			"live-annotation":              "live",
			asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip),
		}))
		g.Expect(metav1.IsControlledBy(paused, owner)).To(BeTrue())
		g.Expect(managersOf(paused)).To(ContainElement(pauseFieldManager))
		g.Expect(managersOf(paused)).NotTo(ContainElement(resourceFieldManager), "pausing must not apply with the resource field manager")
	})

	t.Run("pause skips a resource deleted before the apply", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := pausedTestOwner()
		live := pausedTestResourceGroup(g, s, owner)
		r := &ResourceReconciler{
			Client: fakeClientBuilder().WithObjects(live).WithInterceptorFuncs(interceptor.Funcs{
				Apply: func(ctx context.Context, c client.WithWatch, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
					// The resource is deleted between Get and Apply, and the API server rejects the apply because of
					// the UID precondition.
					g.Expect(c.Delete(ctx, live.DeepCopy())).To(Succeed())
					return apierrors.NewConflict(schema.GroupResource{Group: asoresourcesv1.GroupVersion.Group, Resource: "resourcegroups"}, live.Name, errors.New("uid mismatch"))
				},
			}).Build(),
			resources: []*unstructured.Unstructured{rgJSON(g, s, &asoresourcesv1.ResourceGroup{ObjectMeta: metav1.ObjectMeta{Name: live.Name}})},
			owner:     owner,
		}

		g.Expect(r.Pause(ctx)).To(Succeed())
		err := r.Get(ctx, client.ObjectKeyFromObject(live), &asoresourcesv1.ResourceGroup{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "pause must not recreate a deleted resource")
	})

	t.Run("pause returns apply errors of an existing resource", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := pausedTestOwner()
		live := pausedTestResourceGroup(g, s, owner)
		r := &ResourceReconciler{
			Client: fakeClientBuilder().WithObjects(live).WithInterceptorFuncs(interceptor.Funcs{
				Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
					return errors.New("apply failed")
				},
			}).Build(),
			resources: []*unstructured.Unstructured{rgJSON(g, s, &asoresourcesv1.ResourceGroup{ObjectMeta: metav1.ObjectMeta{Name: live.Name}})},
			owner:     owner,
		}

		g.Expect(r.Pause(ctx)).To(MatchError(ContainSubstring("apply failed")))
	})
}

func TestPausePolicy(t *testing.T) {
	g := NewGomegaWithT(t)

	live := &metav1.PartialObjectMetadata{
		TypeMeta:   rgTypeMeta,
		ObjectMeta: metav1.ObjectMeta{Name: "rg", Namespace: "ns", UID: "live-uid", Labels: map[string]string{"l": "v"}},
	}

	paused := pausePolicy(live, true)
	g.Expect(paused.GetUID()).To(Equal(k8stypes.UID("live-uid")), "the apply must carry the live UID as a precondition")
	g.Expect(paused.GroupVersionKind()).To(Equal(asoresourcesv1.GroupVersion.WithKind("ResourceGroup")))
	g.Expect(paused.GetName()).To(Equal("rg"))
	g.Expect(paused.GetNamespace()).To(Equal("ns"))
	g.Expect(paused.GetAnnotations()).To(Equal(map[string]string{asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip)}))
	g.Expect(paused.Object).To(HaveLen(3), "only apiVersion, kind and metadata may be applied")
	g.Expect(paused.Object).NotTo(HaveKey("spec"))
	g.Expect(paused.GetLabels()).To(BeEmpty())
	g.Expect(paused.GetOwnerReferences()).To(BeEmpty())

	resumed := pausePolicy(live, false)
	g.Expect(resumed.GetUID()).To(Equal(k8stypes.UID("live-uid")))
	g.Expect(resumed.GetAnnotations()).To(BeEmpty())
}

func TestResourceReconcilerResume(t *testing.T) {
	ctx := t.Context()

	s := runtime.NewScheme()
	g := NewGomegaWithT(t)
	sb := runtime.NewSchemeBuilder(infrav1.AddToScheme, asoresourcesv1.AddToScheme)
	g.Expect(sb.AddToScheme(s)).To(Succeed())

	for _, deleting := range []bool{false, true} {
		name := "reconcile removes the pause annotation"
		if deleting {
			name = "delete removes the pause annotation before deleting"
		}
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			owner := pausedTestOwner()
			live := pausedTestResourceGroup(g, s, owner)
			var applyManagers []string
			deletedWhilePaused := false
			c := fakeclient.NewClientBuilder().
				WithScheme(s).
				WithStatusSubresource(&infrav1.AzureASOManagedCluster{}).
				WithReturnManagedFields().
				WithObjects(live).
				WithInterceptorFuncs(interceptor.Funcs{
					Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
						applyManagers = append(applyManagers, (&client.ApplyOptions{}).ApplyOptions(opts).FieldManager)
						return c.Apply(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						current := &asoresourcesv1.ResourceGroup{}
						g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), current)).To(Succeed())
						deletedWhilePaused = current.Annotations[asoannotations.ReconcilePolicy] == string(asoannotations.ReconcilePolicySkip)
						return c.Delete(ctx, obj, opts...)
					},
				}).
				Build()
			// Controllers build the desired resources for every reconciliation, and Pause mutates them.
			desired := func() []*unstructured.Unstructured {
				return []*unstructured.Unstructured{rgJSON(g, s, &asoresourcesv1.ResourceGroup{
					ObjectMeta: metav1.ObjectMeta{Name: live.Name},
					Spec:       asoresourcesv1.ResourceGroup_Spec{Location: ptr.To("westus")},
				})}
			}

			r := &ResourceReconciler{Client: c, resources: desired(), owner: owner, watcher: &FakeWatcher{}}
			g.Expect(r.Pause(ctx)).To(Succeed())
			paused := &asoresourcesv1.ResourceGroup{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(live), paused)).To(Succeed())
			g.Expect(paused.Annotations).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicySkip)))
			g.Expect(isPausedByCAPZ(paused)).To(BeTrue())

			applyManagers = nil
			r = &ResourceReconciler{Client: c, resources: desired(), owner: owner, watcher: &FakeWatcher{}}
			if deleting {
				g.Expect(r.Delete(ctx)).To(Succeed())
				g.Expect(applyManagers).To(Equal([]string{pauseFieldManager}))
				g.Expect(deletedWhilePaused).To(BeFalse(), "the skip policy must be removed before the resource is deleted")
				return
			}
			g.Expect(r.Reconcile(ctx)).To(Succeed())
			g.Expect(applyManagers).To(Equal([]string{pauseFieldManager, resourceFieldManager}))
			resumed := &asoresourcesv1.ResourceGroup{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(live), resumed)).To(Succeed())
			g.Expect(resumed.Annotations).NotTo(HaveKey(asoannotations.ReconcilePolicy))
			g.Expect(isPausedByCAPZ(resumed)).To(BeFalse())

			// A paused resource is resumed only once.
			applyManagers = nil
			r = &ResourceReconciler{Client: c, resources: desired(), owner: owner, watcher: &FakeWatcher{}}
			g.Expect(r.Reconcile(ctx)).To(Succeed())
			g.Expect(applyManagers).To(Equal([]string{resourceFieldManager}))
		})
	}
}

// pausedTestOwner returns an owner that has already recorded the ResourceGroup kind.
func pausedTestOwner() *infrav1.AzureASOManagedCluster {
	return &infrav1.AzureASOManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			UID:       "owner-uid",
			Annotations: map[string]string{
				ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
			},
		},
	}
}

// pausedTestResourceGroup returns a live ResourceGroup controlled by owner.
func pausedTestResourceGroup(g *GomegaWithT, s *runtime.Scheme, owner client.Object) *asoresourcesv1.ResourceGroup {
	return &asoresourcesv1.ResourceGroup{
		TypeMeta: rgTypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Name:            "rg",
			Namespace:       owner.GetNamespace(),
			UID:             "rg-uid",
			OwnerReferences: controlledBy(g, s, owner),
		},
		Spec: asoresourcesv1.ResourceGroup_Spec{Location: ptr.To("westus")},
	}
}

func managersOf(obj metav1.Object) []string {
	var managers []string
	for _, mf := range obj.GetManagedFields() {
		managers = append(managers, mf.Manager)
	}
	return managers
}

func TestResourceReconcilerDelete(t *testing.T) {
	ctx := t.Context()

	s := runtime.NewScheme()
	sb := runtime.NewSchemeBuilder(
		infrav1.AddToScheme,
		asoresourcesv1.AddToScheme,
	)
	NewGomegaWithT(t).Expect(sb.AddToScheme(s)).To(Succeed())

	fakeClientBuilder := func() *fakeclient.ClientBuilder {
		return fakeclient.NewClientBuilder().
			WithScheme(s).
			WithStatusSubresource(&infrav1.AzureASOManagedCluster{})
	}

	t.Run("empty resources", func(t *testing.T) {
		g := NewGomegaWithT(t)

		r := &ResourceReconciler{
			resources: []*unstructured.Unstructured{},
			owner:     &infrav1.AzureASOManagedCluster{},
		}

		g.Expect(r.Delete(ctx)).To(Succeed())
	})

	t.Run("delete several resources", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
				},
			},
		}

		objs := []client.Object{
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "still-deleting",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
					Finalizers: []string{
						"ASO finalizer",
					},
				},
			},
			&asoresourcesv1.ResourceGroup{
				TypeMeta: rgTypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:            "just-deleted",
					Namespace:       owner.Namespace,
					OwnerReferences: controlledBy(g, s, owner),
				},
			},
		}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().
				WithObjects(objs...).
				Build(),
			owner: owner,
		}

		g.Expect(r.Delete(ctx)).To(Succeed())
		g.Expect(owner.Annotations).To(HaveKeyWithValue(ownedKindsAnnotation, getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")})))
		g.Expect(apierrors.IsNotFound(r.Client.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: "just-deleted"}, &asoresourcesv1.ResourceGroup{}))).To(BeTrue())
		stillDeleting := &asoresourcesv1.ResourceGroup{}
		g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: "still-deleting"}, stillDeleting)).To(Succeed())
		g.Expect(stillDeleting.GetDeletionTimestamp().IsZero()).To(BeFalse())

		g.Expect(owner.Status.Resources).To(HaveLen(1))
		g.Expect(owner.Status.Resources[0].Resource.Name).To(Equal("still-deleting"))
		g.Expect(owner.Status.Resources[0].Ready).To(BeFalse())
	})

	t.Run("done deleting", func(t *testing.T) {
		g := NewGomegaWithT(t)

		owner := &infrav1.AzureASOManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Annotations: map[string]string{
					ownedKindsAnnotation: getOwnedKindsValue([]schema.GroupVersionKind{asoresourcesv1.GroupVersion.WithKind("ResourceGroup")}),
				},
			},
		}

		r := &ResourceReconciler{
			Client: fakeClientBuilder().Build(),
			owner:  owner,
		}

		g.Expect(r.Delete(ctx)).To(Succeed())

		g.Expect(owner.Annotations).NotTo(HaveKey(ownedKindsAnnotation))
		g.Expect(owner.Status.Resources).To(BeEmpty())
	})
}

func TestReadyStatus(t *testing.T) {
	ctx := t.Context()

	t.Run("unstructured", func(t *testing.T) {
		tests := []struct {
			name          string
			object        *unstructured.Unstructured
			expectedReady bool
		}{
			{
				name:          "empty object",
				object:        &unstructured.Unstructured{Object: make(map[string]any)},
				expectedReady: false,
			},
			{
				name: "empty status.conditions",
				object: &unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"conditions": []any{},
					},
				}},
				expectedReady: false,
			},
			{
				name: "status.conditions wrong type",
				object: &unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"conditions": []any{
							int64(0),
						},
					},
				}},
				expectedReady: false,
			},
			{
				name: "non-Ready type status.conditions",
				object: &unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"conditions": []any{
							map[string]any{
								"type": "not" + conditions.ConditionTypeReady,
							},
						},
					},
				}},
				expectedReady: false,
			},
			{
				name: "observedGeneration not up to date",
				object: &unstructured.Unstructured{Object: map[string]any{
					"metadata": map[string]any{
						"generation": int64(1),
					},
					"status": map[string]any{
						"conditions": []any{
							map[string]any{
								"type":               conditions.ConditionTypeReady,
								"observedGeneration": int64(0),
							},
						},
					},
				}},
				expectedReady: false,
			},
			{
				name: "status is not defined",
				object: &unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"conditions": []any{
							map[string]any{
								"type":    conditions.ConditionTypeReady,
								"message": "a message",
							},
						},
					},
				}},
				expectedReady: false,
			},
			{
				name: "status is not True",
				object: &unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"conditions": []any{
							map[string]any{
								"type":    conditions.ConditionTypeReady,
								"status":  "not-" + string(metav1.ConditionTrue),
								"message": "a message",
							},
						},
					},
				}},
				expectedReady: false,
			},
			{
				name: "status is True",
				object: &unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"conditions": []any{
							map[string]any{
								"type":   "not-" + conditions.ConditionTypeReady,
								"status": "not-" + string(metav1.ConditionTrue),
							},
							map[string]any{
								"type":   conditions.ConditionTypeReady,
								"status": string(metav1.ConditionTrue),
							},
							map[string]any{
								"type":   "not-" + conditions.ConditionTypeReady,
								"status": "not-" + string(metav1.ConditionTrue),
							},
						},
					},
				}},
				expectedReady: true,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				g := NewGomegaWithT(t)

				ready, err := readyStatus(ctx, test.object)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ready).To(Equal(test.expectedReady))
			})
		}
	})

	// These tests verify readyStatus() on an actual ASO typed object to ensure the unstructured assertions
	// work on the actual structure of ASO objects.
	t.Run("ResourceGroup", func(t *testing.T) {
		tests := []struct {
			name          string
			conditions    conditions.Conditions
			expectedReady bool
		}{
			{
				name:          "empty conditions",
				conditions:    nil,
				expectedReady: false,
			},
			{
				name: "not ready conditions",
				conditions: conditions.Conditions{
					{
						Type:    conditions.ConditionTypeReady,
						Status:  metav1.ConditionFalse,
						Message: "a message",
					},
					{
						Type:    "not-" + conditions.ConditionTypeReady,
						Status:  metav1.ConditionTrue,
						Message: "another message",
					},
				},
				expectedReady: false,
			},
			{
				name: "ready conditions",
				conditions: conditions.Conditions{
					{
						Type:    "not-" + conditions.ConditionTypeReady,
						Status:  metav1.ConditionTrue,
						Message: "another message",
					},
					{
						Type:    conditions.ConditionTypeReady,
						Status:  metav1.ConditionTrue,
						Message: "a message",
					},
					{
						Type:    "not-" + conditions.ConditionTypeReady,
						Status:  metav1.ConditionTrue,
						Message: "another message",
					},
				},
				expectedReady: true,
			},
		}

		s := runtime.NewScheme()
		NewGomegaWithT(t).Expect(asoresourcesv1.AddToScheme(s)).To(Succeed())

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				g := NewGomegaWithT(t)

				rg := &asoresourcesv1.ResourceGroup{
					Status: asoresourcesv1.ResourceGroup_STATUS{
						Conditions: test.conditions,
					},
				}
				u := &unstructured.Unstructured{}
				g.Expect(s.Convert(rg, u, nil)).To(Succeed())

				ready, err := readyStatus(ctx, u)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ready).To(Equal(test.expectedReady))
			})
		}
	})
}

func controlledBy(g *GomegaWithT, s *runtime.Scheme, owner client.Object) []metav1.OwnerReference {
	ownerGVK, err := apiutil.GVKForObject(owner, s)
	g.Expect(err).NotTo(HaveOccurred())
	return []metav1.OwnerReference{
		*metav1.NewControllerRef(owner, ownerGVK),
	}
}

var rgTypeMeta = metav1.TypeMeta{
	APIVersion: asoresourcesv1.GroupVersion.Identifier(),
	Kind:       "ResourceGroup",
}

func rgJSON(g Gomega, scheme *runtime.Scheme, rg *asoresourcesv1.ResourceGroup) *unstructured.Unstructured {
	rg.SetGroupVersionKind(asoresourcesv1.GroupVersion.WithKind("ResourceGroup"))
	u := &unstructured.Unstructured{}
	g.Expect(scheme.Convert(rg, u, nil)).To(Succeed())
	return u
}
