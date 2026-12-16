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
	"time"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

// serviceState is what the fake service observes in Reconcile.
type serviceState struct {
	infrastructureReady, hcpClusterReady, kubeconfigReady bool
}

var (
	waitingForInfrastructure = serviceState{}
	waitingForHcpCluster     = serviceState{infrastructureReady: true}
	waitingForKubeconfig     = serviceState{infrastructureReady: true, hcpClusterReady: true}
	controlPlaneReady        = serviceState{infrastructureReady: true, hcpClusterReady: true, kubeconfigReady: true}
)

// fakeServiceCalls records the calls of the fake service.
type fakeServiceCalls struct {
	reconciled, paused, deleted int
}

// fakeAROControlPlaneService returns a service factory whose Reconcile reports state or returns reconcileErr, and
// whose Delete leaves remainingResources in the control plane status.
func fakeAROControlPlaneService(state serviceState, reconcileErr error, calls *fakeServiceCalls, remainingResources ...infrav1.ResourceStatus) func(*scope.AROControlPlaneScope) *aroControlPlaneService {
	if calls == nil {
		calls = &fakeServiceCalls{}
	}
	return func(aroScope *scope.AROControlPlaneScope) *aroControlPlaneService {
		svc := &aroControlPlaneService{}
		svc.Reconcile = func(context.Context) error {
			calls.reconciled++
			if reconcileErr != nil {
				return reconcileErr
			}
			svc.infrastructureReady = state.infrastructureReady
			svc.infrastructureMessage = "infrastructure isn't ready"
			svc.hcpClusterReady = state.hcpClusterReady
			svc.kubeconfigReady = state.kubeconfigReady
			return nil
		}
		svc.Pause = func(context.Context) error {
			calls.paused++
			return nil
		}
		svc.Delete = func(context.Context) error {
			calls.deleted++
			aroScope.ControlPlane.Status.Resources = remainingResources
			return nil
		}
		return svc
	}
}

// newAROControlPlaneTestClient returns a fake client with the objects, the control plane owned by the cluster.
func newAROControlPlaneTestClient(cluster *clusterv1.Cluster, controlPlane *cplane.AROControlPlane) client.Client {
	var objs []client.Object
	if cluster != nil {
		objs = append(objs, cluster)
		controlPlane.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Cluster",
			Name:       cluster.Name,
			UID:        cluster.UID,
		}}
	}
	if controlPlane != nil {
		objs = append(objs, controlPlane)
	}
	return fake.NewClientBuilder().
		WithScheme(aroControlPlaneTestScheme()).
		WithObjects(objs...).
		WithStatusSubresource(&cplane.AROControlPlane{}).
		Build()
}

func reconcileAROControlPlane(t *testing.T, c client.Client, newService func(*scope.AROControlPlaneScope) *aroControlPlaneService) (ctrl.Result, error) {
	t.Helper()
	reconciler := &AROControlPlaneReconciler{Client: c, getNewAROControlPlaneReconciler: newService}
	return reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: testControlPlaneName, Namespace: testNamespace}})
}

func getAROControlPlane(g *WithT, c client.Client) *cplane.AROControlPlane {
	cp := &cplane.AROControlPlane{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: testControlPlaneName, Namespace: testNamespace}, cp)).To(Succeed())
	return cp
}

func TestAROControlPlaneReconciler_Reconcile(t *testing.T) {
	readyBefore := func() *cplane.AROControlPlane {
		cp := createControlPlane(testControlPlaneName, testNamespace, nil, false)
		cp.Status.Ready = true
		cp.Status.Initialization = &cplane.AROControlPlaneInitializationStatus{ControlPlaneInitialized: ptr.To(true)}
		return cp
	}
	withoutResources := createControlPlane(testControlPlaneName, testNamespace, nil, false)
	withoutResources.Spec.Resources = nil

	terminal := func(g *WithT, err error) {
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
	}

	testCases := []struct {
		name               string
		aroControlPlane    *cplane.AROControlPlane
		cluster            *clusterv1.Cluster
		state              serviceState
		reconcileErr       error
		expectedResult     ctrl.Result
		expectErr          func(*WithT, error)
		expectReady        bool
		expectInitialized  bool
		expectReadyReason  string
		expectNotReconcile bool
	}{
		{
			name:              "waiting for the infrastructure",
			aroControlPlane:   createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:           createCluster(testClusterName, testNamespace, false),
			state:             waitingForInfrastructure,
			expectReadyReason: aroControlPlaneWaitingForInfraReason,
		},
		{
			name:              "infrastructure no longer ready after the control plane was ready",
			aroControlPlane:   readyBefore(),
			cluster:           createCluster(testClusterName, testNamespace, false),
			state:             waitingForInfrastructure,
			expectInitialized: true,
			expectReadyReason: aroControlPlaneWaitingForInfraReason,
		},
		{
			name:              "HcpOpenShiftCluster not ready",
			aroControlPlane:   createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:           createCluster(testClusterName, testNamespace, false),
			state:             waitingForHcpCluster,
			expectReadyReason: aroControlPlaneWaitingForHcpReason,
		},
		{
			name:              "HcpOpenShiftCluster no longer ready after the control plane was ready",
			aroControlPlane:   readyBefore(),
			cluster:           createCluster(testClusterName, testNamespace, false),
			state:             waitingForHcpCluster,
			expectInitialized: true,
			expectReadyReason: aroControlPlaneWaitingForHcpReason,
		},
		{
			name:              "HcpOpenShiftCluster ready, waiting for the kubeconfig",
			aroControlPlane:   createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:           createCluster(testClusterName, testNamespace, false),
			state:             waitingForKubeconfig,
			expectedResult:    ctrl.Result{RequeueAfter: aroControlPlaneKubeconfigRequeueAfter},
			expectReadyReason: aroControlPlaneWaitingForKubeconfReason,
		},
		{
			name:              "ready",
			aroControlPlane:   createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:           createCluster(testClusterName, testNamespace, false),
			state:             controlPlaneReady,
			expectReady:       true,
			expectInitialized: true,
			expectReadyReason: aroControlPlaneReadyReason,
		},
		{
			name:            "terminal reconcile error stays terminal",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			reconcileErr:    reconcile.TerminalError(errors.New("invalid")),
			expectErr:       terminal,
		},
		{
			name:            "reconcile error",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			reconcileErr:    errors.New("boom"),
			expectErr: func(g *WithT, err error) {
				g.Expect(err).To(MatchError(ContainSubstring("boom")))
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeFalse())
			},
		},
		{
			name:            "invalid cluster kind",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace, UID: "test-cluster-uid"},
				Spec: clusterv1.ClusterSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "invalid",
						Kind:     "InvalidCluster",
						Name:     "invalid-cluster",
					},
				},
			},
			expectErr:          terminal,
			expectNotReconcile: true,
		},
		{
			name:               "no resources",
			aroControlPlane:    withoutResources,
			cluster:            createCluster(testClusterName, testNamespace, false),
			expectErr:          terminal,
			expectNotReconcile: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := newAROControlPlaneTestClient(tc.cluster, tc.aroControlPlane)
			calls := &fakeServiceCalls{}

			result, err := reconcileAROControlPlane(t, c, fakeAROControlPlaneService(tc.state, tc.reconcileErr, calls))
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				tc.expectErr(g, err)
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result).To(Equal(tc.expectedResult))
			}
			if tc.expectNotReconcile {
				g.Expect(calls.reconciled).To(BeZero())
			}
			if tc.expectReadyReason == "" {
				return
			}

			cp := getAROControlPlane(g, c)
			g.Expect(cp.Status.Ready).To(Equal(tc.expectReady))
			g.Expect(cp.Status.Initialization.ControlPlaneInitialized).To(HaveValue(Equal(tc.expectInitialized)))
			condition := conditions.Get(cp, cplane.AROControlPlaneReadyCondition)
			g.Expect(condition).NotTo(BeNil())
			expectedStatus := metav1.ConditionFalse
			if tc.expectReady {
				expectedStatus = metav1.ConditionTrue
			}
			g.Expect(condition.Status).To(Equal(expectedStatus))
			g.Expect(condition.Reason).To(Equal(tc.expectReadyReason))
		})
	}
}

func TestAROControlPlaneReconciler_ReconcileNotFound(t *testing.T) {
	g := NewWithT(t)
	result, err := reconcileAROControlPlane(t, newAROControlPlaneTestClient(nil, nil), nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
}

func TestAROControlPlaneReconciler_InitialReconcile(t *testing.T) {
	newControlPlane := func() *cplane.AROControlPlane {
		cp := createControlPlane(testControlPlaneName, testNamespace, nil, false)
		cp.Finalizers = nil
		delete(cp.Annotations, clusterctlv1.BlockMoveAnnotation)
		return cp
	}

	t.Run("waits for the owner reference without adding the finalizer and block-move annotation", func(t *testing.T) {
		g := NewWithT(t)
		c := newAROControlPlaneTestClient(nil, newControlPlane())
		calls := &fakeServiceCalls{}

		result, err := reconcileAROControlPlane(t, c, fakeAROControlPlaneService(controlPlaneReady, nil, calls))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		cp := getAROControlPlane(g, c)
		g.Expect(cp.Finalizers).To(BeEmpty())
		g.Expect(cp.Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
		g.Expect(calls.reconciled).To(BeZero())
	})

	t.Run("persists the finalizer and block-move annotation first", func(t *testing.T) {
		g := NewWithT(t)
		c := newAROControlPlaneTestClient(createCluster(testClusterName, testNamespace, false), newControlPlane())
		calls := &fakeServiceCalls{}

		result, err := reconcileAROControlPlane(t, c, fakeAROControlPlaneService(controlPlaneReady, nil, calls))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{Requeue: true}))
		cp := getAROControlPlane(g, c)
		g.Expect(cp.Finalizers).To(ContainElement(cplane.AROControlPlaneFinalizer))
		g.Expect(cp.Annotations).To(HaveKeyWithValue(clusterctlv1.BlockMoveAnnotation, "true"))
		g.Expect(calls.reconciled).To(BeZero(), "the resources must not be applied before the finalizer is persisted")
	})
}

func TestAROControlPlaneReconciler_Pause(t *testing.T) {
	testCases := []struct {
		name            string
		pausedCluster   bool
		pauseAnnotation bool
	}{
		{name: "paused cluster", pausedCluster: true},
		{name: "pause annotation", pauseAnnotation: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cp := createControlPlane(testControlPlaneName, testNamespace, nil, tc.pauseAnnotation)
			cp.Status.Ready = true
			c := newAROControlPlaneTestClient(createCluster(testClusterName, testNamespace, tc.pausedCluster), cp)
			calls := &fakeServiceCalls{}

			result, err := reconcileAROControlPlane(t, c, fakeAROControlPlaneService(waitingForInfrastructure, nil, calls))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(ctrl.Result{}))
			g.Expect(calls.paused).To(Equal(1))
			g.Expect(calls.reconciled).To(BeZero())

			paused := getAROControlPlane(g, c)
			g.Expect(paused.Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
			g.Expect(paused.Status.Ready).To(BeTrue(), "pausing must not change the readiness")
		})
	}
}

func TestAROControlPlaneReconciler_Delete(t *testing.T) {
	g := NewWithT(t)
	cp := createControlPlane(testControlPlaneName, testNamespace, &metav1.Time{Time: time.Now()}, false)
	c := newAROControlPlaneTestClient(createCluster(testClusterName, testNamespace, false), cp)
	pending := infrav1.ResourceStatus{Resource: infrav1.StatusResource{Group: aroHCPGroup, Version: "v20260901preview", Kind: scope.HcpClusterKindName, Name: "test-hcp-cluster"}}

	// An owned resource is still being deleted.
	result, err := reconcileAROControlPlane(t, c, fakeAROControlPlaneService(serviceState{}, nil, nil, pending))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: aroControlPlaneDeleteRequeueAfter}))
	deleting := getAROControlPlane(g, c)
	g.Expect(deleting.Finalizers).To(ContainElement(cplane.AROControlPlaneFinalizer))
	g.Expect(deleting.Status.Resources).To(ConsistOf(pending))

	// The resources are gone, so the finalizer is removed and the control plane deleted.
	result, err = reconcileAROControlPlane(t, c, fakeAROControlPlaneService(serviceState{}, nil, nil))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
	err = c.Get(t.Context(), client.ObjectKey{Name: testControlPlaneName, Namespace: testNamespace}, &cplane.AROControlPlane{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the finalizer removal must be persisted, got %v", err)
}

func TestAROControlPlaneReconciler_DeleteError(t *testing.T) {
	g := NewWithT(t)
	cp := createControlPlane(testControlPlaneName, testNamespace, &metav1.Time{Time: time.Now()}, false)
	c := newAROControlPlaneTestClient(createCluster(testClusterName, testNamespace, false), cp)
	newService := func(*scope.AROControlPlaneScope) *aroControlPlaneService {
		return &aroControlPlaneService{Delete: func(context.Context) error { return errors.New("delete error") }}
	}

	_, err := reconcileAROControlPlane(t, c, newService)
	g.Expect(err).To(MatchError(ContainSubstring("delete error")))
	g.Expect(getAROControlPlane(g, c).Finalizers).To(ContainElement(cplane.AROControlPlaneFinalizer))
}

func TestAROControlPlaneReconciler_clusterToAROControlPlane(t *testing.T) {
	testCases := []struct {
		name             string
		cluster          *clusterv1.Cluster
		expectedRequests []ctrl.Request
	}{
		{
			name:             "cluster with ARO control plane",
			cluster:          clusterWithAROControlPlane(),
			expectedRequests: myControlPlaneRequest,
		},
		{
			name:    "cluster without control plane ref",
			cluster: &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "test-ns"}},
		},
		{
			name: "cluster with different control plane kind",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "test-ns"},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: infrav1.GroupVersion.Group,
						Kind:     "AzureManagedControlPlane",
						Name:     "my-control-plane",
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(clusterToAROControlPlane(t.Context(), tc.cluster)).To(Equal(tc.expectedRequests))
		})
	}
}

// clusterWithAROControlPlane returns a Cluster in namespace "test-ns" whose name differs from its AROControlPlane's.
func clusterWithAROControlPlane() *clusterv1.Cluster {
	return &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "test-ns"},
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: cplane.GroupVersion.Group,
				Kind:     cplane.AROControlPlaneKind,
				Name:     "my-control-plane",
			},
		},
	}
}

var myControlPlaneRequest = []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: "test-ns", Name: "my-control-plane"}}}

func TestAROControlPlaneReconciler_aroMachinePoolToAROControlPlane(t *testing.T) {
	reconciler := &AROControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(aroControlPlaneTestScheme()).WithObjects(clusterWithAROControlPlane()).Build(),
	}

	testCases := []struct {
		name             string
		aroMachinePool   *infrav2exp.AROMachinePool
		expectedRequests []ctrl.Request
	}{
		{
			name: "machine pool with cluster label",
			aroMachinePool: &infrav2exp.AROMachinePool{ObjectMeta: metav1.ObjectMeta{
				Name: "test-mp", Namespace: "test-ns", Labels: map[string]string{clusterv1.ClusterNameLabel: "my-cluster"},
			}},
			expectedRequests: myControlPlaneRequest,
		},
		{
			name:           "machine pool without cluster label",
			aroMachinePool: &infrav2exp.AROMachinePool{ObjectMeta: metav1.ObjectMeta{Name: "test-mp", Namespace: "test-ns"}},
		},
		{
			name: "machine pool of a missing cluster",
			aroMachinePool: &infrav2exp.AROMachinePool{ObjectMeta: metav1.ObjectMeta{
				Name: "test-mp", Namespace: "test-ns", Labels: map[string]string{clusterv1.ClusterNameLabel: "other"},
			}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(reconciler.aroMachinePoolToAROControlPlane(t.Context(), tc.aroMachinePool)).To(Equal(tc.expectedRequests))
		})
	}
}

func TestAROControlPlaneReconciler_aroClusterToAROControlPlane(t *testing.T) {
	reconciler := &AROControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(aroControlPlaneTestScheme()).WithObjects(clusterWithAROControlPlane()).Build(),
	}

	testCases := []struct {
		name             string
		aroCluster       *infrav2exp.AROCluster
		expectedRequests []ctrl.Request
	}{
		{
			name: "AROCluster named differently from its Cluster and AROControlPlane",
			aroCluster: &infrav2exp.AROCluster{ObjectMeta: metav1.ObjectMeta{
				Name: "my-infra", Namespace: "test-ns", Labels: map[string]string{clusterv1.ClusterNameLabel: "my-cluster"},
			}},
			expectedRequests: myControlPlaneRequest,
		},
		{
			name:       "AROCluster without cluster label",
			aroCluster: &infrav2exp.AROCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-infra", Namespace: "test-ns"}},
		},
		{
			name: "AROCluster of a missing cluster",
			aroCluster: &infrav2exp.AROCluster{ObjectMeta: metav1.ObjectMeta{
				Name: "my-infra", Namespace: "test-ns", Labels: map[string]string{clusterv1.ClusterNameLabel: "other"},
			}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(reconciler.aroClusterToAROControlPlane(t.Context(), tc.aroCluster)).To(Equal(tc.expectedRequests))
		})
	}
}

func TestAROControlPlaneReconciler_hcpOpenShiftClusterSecretToAROControlPlane(t *testing.T) {
	hcpAPIVersion := asoredhatopenshiftv2026.GroupVersion.String()
	hcpCluster := func(name string, owner *metav1.OwnerReference) *asoredhatopenshiftv2026.HcpOpenShiftCluster {
		hcp := &asoredhatopenshiftv2026.HcpOpenShiftCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"}}
		if owner != nil {
			hcp.OwnerReferences = []metav1.OwnerReference{*owner}
		}
		return hcp
	}
	secretOwnedBy := func(apiVersion, kind, name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "my-cluster-admin-kubeconfig", Namespace: "test-ns",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: name, UID: "hcp-uid"}},
		}}
	}

	reconciler := &AROControlPlaneReconciler{
		Client: fake.NewClientBuilder().WithScheme(aroControlPlaneTestScheme()).WithObjects(
			hcpCluster("my-hcp", &metav1.OwnerReference{
				APIVersion: cplane.GroupVersion.String(), Kind: cplane.AROControlPlaneKind, Name: "my-control-plane", UID: "cp-uid", Controller: ptr.To(true),
			}),
			hcpCluster("unowned-hcp", nil),
			hcpCluster("other-owner-hcp", &metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "x", Controller: ptr.To(true)}),
		).Build(),
	}

	testCases := []struct {
		name             string
		secret           *corev1.Secret
		expectedRequests []ctrl.Request
	}{
		{
			name:             "Secret written by ASO for an AROControlPlane's HcpOpenShiftCluster",
			secret:           secretOwnedBy(hcpAPIVersion, scope.HcpClusterKindName, "my-hcp"),
			expectedRequests: myControlPlaneRequest,
		},
		{
			name:   "Secret without owner",
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "test-ns"}},
		},
		{
			name:   "Secret owned by another kind",
			secret: secretOwnedBy("v1", "ConfigMap", "my-hcp"),
		},
		{
			name:   "HcpOpenShiftCluster not found",
			secret: secretOwnedBy(hcpAPIVersion, scope.HcpClusterKindName, "missing-hcp"),
		},
		{
			name:   "HcpOpenShiftCluster without controller",
			secret: secretOwnedBy(hcpAPIVersion, scope.HcpClusterKindName, "unowned-hcp"),
		},
		{
			name:   "HcpOpenShiftCluster controlled by something else",
			secret: secretOwnedBy(hcpAPIVersion, scope.HcpClusterKindName, "other-owner-hcp"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(reconciler.hcpOpenShiftClusterSecretToAROControlPlane(t.Context(), tc.secret)).To(Equal(tc.expectedRequests))
		})
	}
}
