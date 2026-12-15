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

package controllers

import (
	"context"
	"errors"
	"testing"

	asoresourcesv1 "github.com/Azure/azure-service-operator/v2/api/resources/v1api20200601"
	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2 "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

const (
	testAROClusterUID        = types.UID("test-arocluster-uid")
	testOwnedKindsAnnotation = "sigs.k8s.io/cluster-api-provider-azure-owned-aso-kinds"
	testResourceGroupKind    = "ResourceGroup"
	testResourceGroupKinds   = "ResourceGroup.v1api20200601.resources.azure.com"
	testResourceGroupJSON    = `{"apiVersion":"resources.azure.com/v1api20200601","kind":"ResourceGroup","metadata":{"name":"rg1"},"spec":{"location":"eastus"}}`
)

var aroClusterRequest = reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: testAROClusterName}}

// fakeResourceReconcilers records the resource reconciler calls and sets the given resource statuses on the owner,
// so tests can drive resource readiness without dynamic watches.
type fakeResourceReconcilers struct {
	statuses       []infrav1.ResourceStatus
	deleteStatuses []infrav1.ResourceStatus
	reconciled     int
	paused         int
	deleted        int
	lastResources  []*unstructured.Unstructured
}

func (f *fakeResourceReconcilers) new(owner *infrav2.AROCluster, resources []*unstructured.Unstructured) resourceReconciler {
	f.lastResources = resources
	return &fakeResourceReconciler{f: f, owner: owner}
}

type fakeResourceReconciler struct {
	f     *fakeResourceReconcilers
	owner *infrav2.AROCluster
}

func (r *fakeResourceReconciler) Reconcile(context.Context) error {
	r.f.reconciled++
	r.owner.SetResourceStatuses(r.f.statuses)
	return nil
}

func (r *fakeResourceReconciler) Pause(context.Context) error {
	r.f.paused++
	return nil
}

func (r *fakeResourceReconciler) Delete(context.Context) error {
	r.f.deleted++
	r.owner.SetResourceStatuses(r.f.deleteStatuses)
	return nil
}

type noopWatcher struct{}

func (noopWatcher) Watch(logr.Logger, client.Object, handler.EventHandler, ...predicate.Predicate) error {
	return nil
}

func aroTestScheme(g *WithT) *runtime.Scheme {
	scheme := runtime.NewScheme()
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(infrav2.AddToScheme(scheme)).To(Succeed())
	g.Expect(cplane.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(asoresourcesv1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func newAROTestClient(g *WithT, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(aroTestScheme(g)).
		WithObjects(objs...).
		WithStatusSubresource(&infrav2.AROCluster{}, &cplane.AROControlPlane{}).
		// Like the API server, so the resource reconciler sees which field manager paused a resource.
		WithReturnManagedFields().
		Build()
}

// newTestCluster returns a Cluster that references the test AROCluster and AROControlPlane.
func newTestCluster(paused bool) *clusterv1.Cluster {
	cluster := createCluster(testClusterName, testNamespace, paused)
	cluster.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: cplane.GroupVersion.Group,
		Kind:     cplane.AROControlPlaneKind,
		Name:     testControlPlaneName,
	}
	return cluster
}

// newTestAROCluster returns an AROCluster owned by the test Cluster. Finalized AROClusters already have the
// finalizer and block-move annotation, so a reconcile goes straight to the resources and readiness.
func newTestAROCluster(finalized bool, resources ...string) *infrav2.AROCluster {
	aroCluster := &infrav2.AROCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testAROClusterName,
			Namespace: testNamespace,
			UID:       testAROClusterUID,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: clusterv1.GroupVersion.String(),
				Kind:       "Cluster",
				Name:       testClusterName,
				UID:        "test-cluster-uid",
			}},
		},
	}
	if finalized {
		aroCluster.Finalizers = []string{infrav2.AROClusterFinalizer}
		aroCluster.Annotations = map[string]string{clusterctlv1.BlockMoveAnnotation: "true"}
	}
	for _, resource := range resources {
		aroCluster.Spec.Resources = append(aroCluster.Spec.Resources, runtime.RawExtension{Raw: []byte(resource)})
	}
	return aroCluster
}

func readyAROCluster(aroCluster *infrav2.AROCluster) *infrav2.AROCluster {
	aroCluster.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "api.example.com", Port: 6443}
	aroCluster.Status.Ready = true
	aroCluster.Status.Initialization = &infrav2.AROClusterInitializationStatus{Provisioned: ptr.To(true)}
	return aroCluster
}

func newTestControlPlane(apiURL string, ready bool) *cplane.AROControlPlane {
	controlPlane := createControlPlane(testControlPlaneName, testNamespace, nil, false)
	controlPlane.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       testClusterName,
		UID:        "test-cluster-uid",
	}}
	controlPlane.Status.APIURL = apiURL
	controlPlane.Status.Ready = ready
	return controlPlane
}

// controlledByAROCluster returns a controller reference to the test AROCluster.
func controlledByAROCluster() []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion:         infrav2.GroupVersion.String(),
		Kind:               infrav2.AROClusterKind,
		Name:               testAROClusterName,
		UID:                testAROClusterUID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}}
}

func ownedResourceGroup(name string, finalizers ...string) *asoresourcesv1.ResourceGroup {
	return &asoresourcesv1.ResourceGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       testNamespace,
			OwnerReferences: controlledByAROCluster(),
			Finalizers:      finalizers,
		},
		Spec: asoresourcesv1.ResourceGroup_Spec{Location: ptr.To("eastus")},
	}
}

// withRealResourceReconciler uses the shared ASO resource reconciler, as SetupWithManager does.
func withRealResourceReconciler(c client.Client) *AROClusterReconciler {
	return &AROClusterReconciler{
		Client: c,
		newResourceReconciler: func(aroCluster *infrav2.AROCluster, resources []*unstructured.Unstructured) resourceReconciler {
			return controllers.NewResourceReconciler(c, resources, aroCluster, noopWatcher{})
		},
	}
}

func getAROCluster(g *WithT, c client.Client) *infrav2.AROCluster {
	aroCluster := &infrav2.AROCluster{}
	g.Expect(c.Get(context.Background(), aroClusterRequest.NamespacedName, aroCluster)).To(Succeed())
	return aroCluster
}

func expectReadyCondition(g *WithT, aroCluster *infrav2.AROCluster, status metav1.ConditionStatus, reason string) {
	condition := conditions.Get(aroCluster, clusterv1.ReadyCondition)
	g.Expect(condition).NotTo(BeNil())
	g.Expect(condition.Status).To(Equal(status))
	g.Expect(condition.Reason).To(Equal(reason))
}

func TestAROClusterReconcile_HappyPath(t *testing.T) {
	g := NewWithT(t)
	c := newAROTestClient(g, newTestCluster(false), newTestAROCluster(false, testResourceGroupJSON), newTestControlPlane("https://api.example.com:6443", true))
	resources := &fakeResourceReconcilers{statuses: []infrav1.ResourceStatus{{
		Resource: infrav1.StatusResource{Group: "resources.azure.com", Version: "v1api20200601", Kind: testResourceGroupKind, Name: "rg1"},
		Ready:    true,
	}}}
	r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

	result, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{Requeue: true}))
	aroCluster := getAROCluster(g, c)
	g.Expect(aroCluster.Finalizers).To(ContainElement(infrav2.AROClusterFinalizer))
	g.Expect(aroCluster.Annotations).To(HaveKeyWithValue(clusterctlv1.BlockMoveAnnotation, "true"))
	g.Expect(resources.reconciled).To(BeZero())

	result, err = r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
	aroCluster = getAROCluster(g, c)
	g.Expect(resources.reconciled).To(Equal(1))
	g.Expect(resources.lastResources).To(HaveLen(1))
	g.Expect(aroCluster.Spec.ControlPlaneEndpoint).To(Equal(clusterv1.APIEndpoint{Host: "api.example.com", Port: 6443}))
	g.Expect(conditions.IsTrue(aroCluster, infrav2.ResourcesReadyCondition)).To(BeTrue())
	expectReadyCondition(g, aroCluster, metav1.ConditionTrue, aroClusterReadyReason)
	g.Expect(aroCluster.Status.Ready).To(BeTrue())
	g.Expect(aroCluster.Status.Initialization.Provisioned).To(HaveValue(BeTrue()))
}

func TestAROClusterReconcile_ResourcesPendingThenReady(t *testing.T) {
	g := NewWithT(t)
	c := newAROTestClient(g, newTestCluster(false), newTestAROCluster(true, testResourceGroupJSON), newTestControlPlane("https://api.example.com", true))
	rg := infrav1.StatusResource{Group: "resources.azure.com", Version: "v1api20200601", Kind: testResourceGroupKind, Name: "rg1"}
	resources := &fakeResourceReconcilers{statuses: []infrav1.ResourceStatus{{Resource: rg, Ready: false}}}
	r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

	_, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	aroCluster := getAROCluster(g, c)
	g.Expect(conditions.IsFalse(aroCluster, infrav2.ResourcesReadyCondition)).To(BeTrue())
	g.Expect(conditions.GetMessage(aroCluster, infrav2.ResourcesReadyCondition)).To(ContainSubstring("ResourceGroup/rg1"))
	expectReadyCondition(g, aroCluster, metav1.ConditionFalse, aroClusterResourcesNotReadyReason)
	g.Expect(aroCluster.Status.Ready).To(BeFalse())
	g.Expect(aroCluster.Status.Initialization.Provisioned).To(HaveValue(BeFalse()))

	resources.statuses = []infrav1.ResourceStatus{{Resource: rg, Ready: true}}
	_, err = r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	aroCluster = getAROCluster(g, c)
	g.Expect(conditions.IsTrue(aroCluster, infrav2.ResourcesReadyCondition)).To(BeTrue())
	expectReadyCondition(g, aroCluster, metav1.ConditionTrue, aroClusterReadyReason)
	g.Expect(aroCluster.Spec.ControlPlaneEndpoint).To(Equal(clusterv1.APIEndpoint{Host: "api.example.com", Port: 443}))
	g.Expect(aroCluster.Status.Ready).To(BeTrue())
	g.Expect(aroCluster.Status.Initialization.Provisioned).To(HaveValue(BeTrue()))
}

func TestAROClusterReconcile_NoResourcesIsReady(t *testing.T) {
	g := NewWithT(t)
	c := newAROTestClient(g, newTestCluster(false), newTestAROCluster(true), newTestControlPlane("https://api.example.com:443", true))
	resources := &fakeResourceReconcilers{}
	r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

	_, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	aroCluster := getAROCluster(g, c)
	g.Expect(resources.reconciled).To(Equal(1), "resources must be reconciled even when spec.resources is empty")
	g.Expect(resources.lastResources).To(BeEmpty())
	g.Expect(conditions.IsTrue(aroCluster, infrav2.ResourcesReadyCondition)).To(BeTrue())
	g.Expect(aroCluster.Status.Ready).To(BeTrue())
	g.Expect(aroCluster.Status.Initialization.Provisioned).To(HaveValue(BeTrue()))
}

func TestAROClusterReconcile_PrunesLastRemovedResource(t *testing.T) {
	g := NewWithT(t)
	aroCluster := newTestAROCluster(true)
	aroCluster.Annotations[testOwnedKindsAnnotation] = testResourceGroupKinds
	c := newAROTestClient(g, newTestCluster(false), aroCluster, ownedResourceGroup("rg1"), newTestControlPlane("https://api.example.com", true))

	_, err := withRealResourceReconciler(c).Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: "rg1"}, &asoresourcesv1.ResourceGroup{}))).To(BeTrue(), "the previously owned resource must be deleted")
	aroCluster = getAROCluster(g, c)
	g.Expect(aroCluster.Status.Resources).To(BeEmpty())
	g.Expect(aroCluster.Annotations).NotTo(HaveKey(testOwnedKindsAnnotation))
	g.Expect(conditions.IsTrue(aroCluster, infrav2.ResourcesReadyCondition)).To(BeTrue())
}

func TestAROClusterReconcile_ControlPlaneAvailability(t *testing.T) {
	deleting := newTestControlPlane("https://api.example.com:6443", true)
	deleting.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}

	testcases := []struct {
		name             string
		aroCluster       *infrav2.AROCluster
		controlPlane     *cplane.AROControlPlane
		expectedEndpoint clusterv1.APIEndpoint
		expectedReason   string
		expectedMessage  string
		expectedProvided bool
	}{
		{
			name:             "control plane not found keeps the published endpoint",
			aroCluster:       readyAROCluster(newTestAROCluster(true)),
			expectedEndpoint: clusterv1.APIEndpoint{Host: "api.example.com", Port: 6443},
			expectedReason:   aroClusterWaitingForControlPlaneReason,
			expectedMessage:  "was not found",
			expectedProvided: true,
		},
		{
			name:             "API URL removal keeps the published endpoint",
			aroCluster:       readyAROCluster(newTestAROCluster(true)),
			controlPlane:     newTestControlPlane("", true),
			expectedEndpoint: clusterv1.APIEndpoint{Host: "api.example.com", Port: 6443},
			expectedReason:   aroClusterWaitingForEndpointReason,
			expectedMessage:  "has no API server URL",
			expectedProvided: true,
		},
		{
			name:             "control plane being deleted",
			aroCluster:       readyAROCluster(newTestAROCluster(true)),
			controlPlane:     deleting,
			expectedEndpoint: clusterv1.APIEndpoint{Host: "api.example.com", Port: 6443},
			expectedReason:   aroClusterWaitingForControlPlaneReason,
			expectedMessage:  "is being deleted",
			expectedProvided: true,
		},
		{
			name:             "control plane with an endpoint that is not ready yet",
			aroCluster:       newTestAROCluster(true),
			controlPlane:     newTestControlPlane("https://api.example.com:443", false),
			expectedEndpoint: clusterv1.APIEndpoint{Host: "api.example.com", Port: 443},
			expectedReason:   aroClusterWaitingForControlPlaneReason,
			expectedMessage:  "to become ready",
		},
		{
			name:             "no endpoint published yet",
			aroCluster:       newTestAROCluster(true),
			controlPlane:     newTestControlPlane("", false),
			expectedReason:   aroClusterWaitingForEndpointReason,
			expectedMessage:  "Waiting for the AROControlPlane to report its API server URL",
			expectedProvided: false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			objs := []client.Object{newTestCluster(false), tc.aroCluster}
			if tc.controlPlane != nil {
				objs = append(objs, tc.controlPlane)
			}
			c := newAROTestClient(g, objs...)
			r := &AROClusterReconciler{Client: c, newResourceReconciler: (&fakeResourceReconcilers{}).new}

			_, err := r.Reconcile(t.Context(), aroClusterRequest)
			g.Expect(err).NotTo(HaveOccurred())
			aroCluster := getAROCluster(g, c)
			g.Expect(aroCluster.Spec.ControlPlaneEndpoint).To(Equal(tc.expectedEndpoint))
			g.Expect(aroCluster.Status.Ready).To(BeFalse())
			expectReadyCondition(g, aroCluster, metav1.ConditionFalse, tc.expectedReason)
			g.Expect(conditions.GetMessage(aroCluster, clusterv1.ReadyCondition)).To(ContainSubstring(tc.expectedMessage))
			g.Expect(aroCluster.Status.Initialization.Provisioned).To(HaveValue(Equal(tc.expectedProvided)), "provisioned is never reset once true")
		})
	}
}

func TestAROClusterReconcile_KeepsReadyWithoutObservation(t *testing.T) {
	t.Run("paused cluster", func(t *testing.T) {
		g := NewWithT(t)
		c := newAROTestClient(g, newTestCluster(true), readyAROCluster(newTestAROCluster(true)))
		resources := &fakeResourceReconcilers{}
		r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

		result, err := r.Reconcile(t.Context(), aroClusterRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(resources.paused).To(Equal(1))
		g.Expect(getAROCluster(g, c).Status.Ready).To(BeTrue())
	})

	t.Run("error reading the owner cluster", func(t *testing.T) {
		g := NewWithT(t)
		c := newAROTestClient(g, readyAROCluster(newTestAROCluster(true)))
		r := &AROClusterReconciler{Client: c, newResourceReconciler: (&fakeResourceReconcilers{}).new}

		_, err := r.Reconcile(t.Context(), aroClusterRequest)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		g.Expect(getAROCluster(g, c).Status.Ready).To(BeTrue())
	})
}

func TestAROClusterReconcile_InvalidControlPlaneRef(t *testing.T) {
	testcases := []struct {
		name string
		ref  clusterv1.ContractVersionedObjectReference
	}{
		{
			name: "missing control plane reference",
		},
		{
			name: "control plane reference with another group and kind",
			ref: clusterv1.ContractVersionedObjectReference{
				APIGroup: "controlplane.cluster.x-k8s.io",
				Kind:     "KubeadmControlPlane",
				Name:     testControlPlaneName,
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cluster := newTestCluster(false)
			cluster.Spec.ControlPlaneRef = tc.ref
			c := newAROTestClient(g, cluster, newTestAROCluster(true))
			resources := &fakeResourceReconcilers{}
			r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

			_, err := r.Reconcile(t.Context(), aroClusterRequest)
			g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
			g.Expect(errors.Is(err, errInvalidControlPlaneKind)).To(BeTrue(), "expected errInvalidControlPlaneKind, got %v", err)
			g.Expect(resources.reconciled).To(BeZero())
		})
	}
}

func TestAROClusterReconcile_WithoutOwnerReference(t *testing.T) {
	g := NewWithT(t)
	aroCluster := newTestAROCluster(false)
	aroCluster.OwnerReferences = nil
	c := newAROTestClient(g, aroCluster)
	resources := &fakeResourceReconcilers{}
	r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

	result, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
	g.Expect(getAROCluster(g, c).Finalizers).To(BeEmpty())
	g.Expect(resources.reconciled).To(BeZero())
}

func TestAROClusterReconcile_NotFound(t *testing.T) {
	g := NewWithT(t)
	r := &AROClusterReconciler{Client: newAROTestClient(g)}

	result, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
}

func TestAROClusterReconcile_PauseAndResume(t *testing.T) {
	g := NewWithT(t)
	cluster := newTestCluster(true)
	aroCluster := readyAROCluster(newTestAROCluster(true, testResourceGroupJSON))
	aroCluster.Annotations[testOwnedKindsAnnotation] = testResourceGroupKinds
	c := newAROTestClient(g, cluster, aroCluster, ownedResourceGroup("rg1"), newTestControlPlane("https://api.example.com:6443", true))
	r := withRealResourceReconciler(c)
	rgKey := client.ObjectKey{Namespace: testNamespace, Name: "rg1"}

	_, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	paused := getAROCluster(g, c)
	g.Expect(paused.Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
	g.Expect(paused.Status.Ready).To(BeTrue())
	rg := &asoresourcesv1.ResourceGroup{}
	g.Expect(c.Get(t.Context(), rgKey, rg)).To(Succeed())
	g.Expect(rg.Annotations).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicySkip)))
	g.Expect(metav1.IsControlledBy(rg, paused)).To(BeTrue())

	g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
	cluster.Spec.Paused = ptr.To(false)
	g.Expect(c.Update(t.Context(), cluster)).To(Succeed())

	// The first reconcile after resuming restores the block-move annotation, the next one the resources.
	result, err := r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{Requeue: true}))
	_, err = r.Reconcile(t.Context(), aroClusterRequest)
	g.Expect(err).NotTo(HaveOccurred())

	resumed := getAROCluster(g, c)
	g.Expect(resumed.Annotations).To(HaveKeyWithValue(clusterctlv1.BlockMoveAnnotation, "true"))
	g.Expect(c.Get(t.Context(), rgKey, rg)).To(Succeed())
	g.Expect(rg.Annotations).NotTo(HaveKey(asoannotations.ReconcilePolicy), "resuming must remove ASO's skip policy without a spec edit")
	g.Expect(metav1.IsControlledBy(rg, resumed)).To(BeTrue())
}

func TestAROClusterReconcile_RejectsUnsupportedResources(t *testing.T) {
	configMap := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm1"}}`
	otherNamespace := `{"apiVersion":"resources.azure.com/v1api20200601","kind":"ResourceGroup","metadata":{"name":"rg2","namespace":"other"},"spec":{"location":"eastus"}}`

	testcases := []struct {
		name     string
		paused   bool
		resource string
		check    func(g *WithT, c client.Client)
	}{
		{
			name:     "non-ASO resource during normal reconciliation",
			resource: configMap,
			check: func(g *WithT, c client.Client) {
				g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: "cm1"}, &corev1.ConfigMap{}))).To(BeTrue())
			},
		},
		{
			name:     "non-ASO resource while paused",
			paused:   true,
			resource: configMap,
			check: func(g *WithT, c client.Client) {
				g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: "cm1"}, &corev1.ConfigMap{}))).To(BeTrue())
			},
		},
		{
			name:     "ASO resource in another namespace",
			resource: otherNamespace,
			check: func(g *WithT, c client.Client) {
				g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Namespace: "other", Name: "rg2"}, &asoresourcesv1.ResourceGroup{}))).To(BeTrue())
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			aroCluster := newTestAROCluster(true, tc.resource)
			// Even kinds that are already recorded as owned must not be written.
			aroCluster.Annotations[testOwnedKindsAnnotation] = "ConfigMap.v1.;" + testResourceGroupKinds
			c := newAROTestClient(g, newTestCluster(tc.paused), aroCluster, newTestControlPlane("https://api.example.com", true))

			_, err := withRealResourceReconciler(c).Reconcile(t.Context(), aroClusterRequest)
			g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
			g.Expect(errors.Is(err, errUnsupportedResource)).To(BeTrue(), "expected errUnsupportedResource, got %v", err)
			tc.check(g, c)
			expectReadyCondition(g, getAROCluster(g, c), metav1.ConditionFalse, aroClusterInvalidResourcesReason)
		})
	}
}

func TestAROClusterReconcile_Delete(t *testing.T) {
	t.Run("empty spec waits for a previously owned resource", func(t *testing.T) {
		g := NewWithT(t)
		aroCluster := newTestAROCluster(true)
		aroCluster.Annotations[testOwnedKindsAnnotation] = testResourceGroupKinds
		aroCluster.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
		c := newAROTestClient(g, newTestCluster(false), aroCluster, ownedResourceGroup("rg1", "test/block-delete"))
		r := withRealResourceReconciler(c)
		rgKey := client.ObjectKey{Namespace: testNamespace, Name: "rg1"}

		result, err := r.Reconcile(t.Context(), aroClusterRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: aroClusterDeleteRequeueAfter}))
		g.Expect(getAROCluster(g, c).Finalizers).To(ContainElement(infrav2.AROClusterFinalizer))
		rg := &asoresourcesv1.ResourceGroup{}
		g.Expect(c.Get(t.Context(), rgKey, rg)).To(Succeed())
		g.Expect(rg.DeletionTimestamp.IsZero()).To(BeFalse())

		rg.Finalizers = nil
		g.Expect(c.Update(t.Context(), rg)).To(Succeed())

		result, err = r.Reconcile(t.Context(), aroClusterRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(apierrors.IsNotFound(c.Get(t.Context(), aroClusterRequest.NamespacedName, &infrav2.AROCluster{}))).To(BeTrue(), "the finalizer must be removed once the owned resource is gone")
	})

	t.Run("no owned resources", func(t *testing.T) {
		g := NewWithT(t)
		aroCluster := newTestAROCluster(true)
		aroCluster.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
		c := newAROTestClient(g, newTestCluster(false), aroCluster)
		resources := &fakeResourceReconcilers{}
		r := &AROClusterReconciler{Client: c, newResourceReconciler: resources.new}

		result, err := r.Reconcile(t.Context(), aroClusterRequest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(resources.deleted).To(Equal(1))
		g.Expect(apierrors.IsNotFound(c.Get(t.Context(), aroClusterRequest.NamespacedName, &infrav2.AROCluster{}))).To(BeTrue())
	})
}

func TestAROControlPlaneToAROClusterMap(t *testing.T) {
	nonARO := newTestCluster(false)
	nonARO.Spec.InfrastructureRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: infrav1.GroupVersion.Group,
		Kind:     infrav1.AzureClusterKind,
		Name:     "azure-cluster",
	}
	withoutOwner := newTestControlPlane("https://api.example.com", true)
	withoutOwner.OwnerReferences = nil
	otherCluster := createCluster("other-cluster", "other-namespace", false)
	otherControlPlane := createControlPlane("other-cp", "other-namespace", nil, false)
	otherControlPlane.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       otherCluster.Name,
		UID:        otherCluster.UID,
	}}
	deletingWithoutURL := createControlPlane(testControlPlaneName, testNamespace, &metav1.Time{Time: metav1.Now().Time}, false)
	deletingWithoutURL.OwnerReferences = newTestControlPlane("", false).OwnerReferences

	testcases := []struct {
		name         string
		cluster      *clusterv1.Cluster
		controlPlane *cplane.AROControlPlane
		expected     []reconcile.Request
	}{
		{
			name:         "maps to the AROCluster referenced by the owner Cluster",
			cluster:      newTestCluster(false),
			controlPlane: newTestControlPlane("https://api.example.com", true),
			expected:     []reconcile.Request{aroClusterRequest},
		},
		{
			name:         "maps a deleting control plane without an API URL",
			cluster:      newTestCluster(false),
			controlPlane: deletingWithoutURL,
			expected:     []reconcile.Request{aroClusterRequest},
		},
		{
			name:         "maps through the owner Cluster by name and namespace",
			cluster:      otherCluster,
			controlPlane: otherControlPlane,
			expected:     []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "other-namespace", Name: testAROClusterName}}},
		},
		{
			name:         "control plane without an owner Cluster",
			cluster:      newTestCluster(false),
			controlPlane: withoutOwner,
		},
		{
			name:         "owner Cluster with a non-ARO infrastructure reference",
			cluster:      nonARO,
			controlPlane: newTestControlPlane("https://api.example.com", true),
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := newAROTestClient(g, tc.cluster)
			requests := aroControlPlaneToAROClusterMap(c, logr.Discard())(t.Context(), tc.controlPlane)
			if tc.expected == nil {
				g.Expect(requests).To(BeEmpty())
			} else {
				g.Expect(requests).To(Equal(tc.expected))
			}
		})
	}
}

func TestAROControlPlaneAvailabilityChanged(t *testing.T) {
	p := aroControlPlaneAvailabilityChanged()
	base := newTestControlPlane("https://api.example.com", true)

	deleting := base.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	withoutURL := base.DeepCopy()
	withoutURL.Status.APIURL = ""
	notReady := base.DeepCopy()
	notReady.Status.Ready = false
	relabeled := base.DeepCopy()
	relabeled.Labels = map[string]string{"foo": "bar"}

	g := NewWithT(t)
	g.Expect(p.Create(event.CreateEvent{Object: base})).To(BeTrue())
	g.Expect(p.Delete(event.DeleteEvent{Object: deleting})).To(BeTrue())
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: deleting})).To(BeTrue(), "setting the deletion timestamp")
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: withoutURL})).To(BeTrue(), "removing the API URL")
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: notReady})).To(BeTrue(), "losing readiness")
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: relabeled})).To(BeFalse(), "an unrelated change")
}

func TestControlPlaneEndpoint(t *testing.T) {
	testcases := []struct {
		url      string
		expected clusterv1.APIEndpoint
		wantErr  bool
	}{
		{url: "https://api.example.com", expected: clusterv1.APIEndpoint{Host: "api.example.com", Port: 443}},
		{url: "http://api.example.com", expected: clusterv1.APIEndpoint{Host: "api.example.com", Port: 80}},
		{url: "https://api.example.com:6443", expected: clusterv1.APIEndpoint{Host: "api.example.com", Port: 6443}},
		{url: "http://api.example.com:8080", expected: clusterv1.APIEndpoint{Host: "api.example.com", Port: 8080}},
		{url: "https://api.example.com:1", expected: clusterv1.APIEndpoint{Host: "api.example.com", Port: 1}},
		{url: "https://api.example.com:65535", expected: clusterv1.APIEndpoint{Host: "api.example.com", Port: 65535}},
		{url: "https://[::1]:6443", expected: clusterv1.APIEndpoint{Host: "::1", Port: 6443}},
		{url: "https://[::1]", expected: clusterv1.APIEndpoint{Host: "::1", Port: 443}},
		{url: "https://:443", wantErr: true},
		{url: "https://api.example.com:0", wantErr: true},
		{url: "https://api.example.com:65536", wantErr: true},
		{url: "ftp://api.example.com", wantErr: true},
		{url: "ftp://api.example.com:6443", wantErr: true},
		{url: "api.example.com:6443", wantErr: true},
	}

	for _, tc := range testcases {
		t.Run(tc.url, func(t *testing.T) {
			g := NewWithT(t)
			endpoint, err := controlPlaneEndpoint(tc.url)
			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(endpoint).To(Equal(tc.expected))
		})
	}
}

func TestIsSupportedAROClusterResource(t *testing.T) {
	g := NewWithT(t)
	for _, kind := range []string{
		"ResourceGroup.resources.azure.com",
		"VirtualNetwork.network.azure.com",
		"VirtualNetworksSubnet.network.azure.com",
		"NetworkSecurityGroup.network.azure.com",
		"Vault.keyvault.azure.com",
		"VaultKey.keyvault.azure.com",
		"UserAssignedIdentity.managedidentity.azure.com",
		"RoleAssignment.authorization.azure.com",
	} {
		g.Expect(isSupportedAROClusterResource(schema.ParseGroupKind(kind))).To(BeTrue(), kind)
	}
	for _, kind := range []string{
		"ConfigMap",
		"Secret",
		"ManagedCluster.containerservice.azure.com",
		"HcpOpenShiftCluster.redhatopenshift.azure.com",
		"Vault.example.com",
	} {
		g.Expect(isSupportedAROClusterResource(schema.ParseGroupKind(kind))).To(BeFalse(), kind)
	}
}

func TestMatchesAROControlPlaneAPIGroup(t *testing.T) {
	g := NewWithT(t)
	g.Expect(matchesAROControlPlaneAPIGroup(cplane.GroupVersion.Group)).To(BeTrue())
	g.Expect(matchesAROControlPlaneAPIGroup("cluster.x-k8s.io")).To(BeFalse())
	g.Expect(matchesAROControlPlaneAPIGroup("")).To(BeFalse())
}
