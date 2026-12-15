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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

// fakeAROControlPlaneService returns a service factory whose Reconcile sets the HcpClusterReady condition to
// hcpReady and reports kubeconfigReady, or returns reconcileErr.
func fakeAROControlPlaneService(hcpReady, kubeconfigReady bool, reconcileErr error) func(*scope.AROControlPlaneScope) *aroControlPlaneService {
	return func(aroScope *scope.AROControlPlaneScope) *aroControlPlaneService {
		svc := &aroControlPlaneService{
			Pause:  func(context.Context) error { return nil },
			Delete: func(context.Context) error { return nil },
		}
		svc.Reconcile = func(context.Context) error {
			if reconcileErr != nil {
				return reconcileErr
			}
			status := metav1.ConditionFalse
			if hcpReady {
				status = metav1.ConditionTrue
			}
			conditions.Set(aroScope.ControlPlane, metav1.Condition{Type: cplane.HcpClusterReadyCondition, Status: status, Reason: "Test"})
			svc.kubeconfigReady = kubeconfigReady
			return nil
		}
		return svc
	}
}

func TestAROControlPlaneReconciler_Reconcile(t *testing.T) {
	initialized := createControlPlane(testControlPlaneName, testNamespace, nil, false)
	initialized.Status.Initialization = &cplane.AROControlPlaneInitializationStatus{ControlPlaneInitialized: ptr.To(true)}

	withoutResources := createControlPlane(testControlPlaneName, testNamespace, nil, false)
	withoutResources.Spec.Resources = nil

	terminal := func(g *WithT, err error) {
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
	}

	testCases := []struct {
		name            string
		aroControlPlane *cplane.AROControlPlane
		cluster         *clusterv1.Cluster
		newService      func(*scope.AROControlPlaneScope) *aroControlPlaneService
		expectedResult  ctrl.Result
		expectErr       func(*WithT, error)
		validateResult  func(*WithT, *cplane.AROControlPlane)
	}{
		{
			name:           "control plane not found",
			expectedResult: ctrl.Result{},
		},
		{
			name:            "HcpOpenShiftCluster not ready",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(false, false, nil),
			expectedResult:  ctrl.Result{},
			validateResult: func(g *WithT, cp *cplane.AROControlPlane) {
				g.Expect(cp.Status.Ready).To(BeFalse())
				g.Expect(cp.Status.Initialization.ControlPlaneInitialized).To(HaveValue(BeFalse()))
			},
		},
		{
			name:            "HcpOpenShiftCluster ready, waiting for the kubeconfig",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(true, false, nil),
			expectedResult:  ctrl.Result{RequeueAfter: aroControlPlaneKubeconfigRequeueAfter},
			validateResult: func(g *WithT, cp *cplane.AROControlPlane) {
				g.Expect(cp.Status.Ready).To(BeFalse())
				g.Expect(cp.Status.Initialization.ControlPlaneInitialized).To(HaveValue(BeFalse()))
			},
		},
		{
			name:            "HcpOpenShiftCluster ready with the kubeconfig",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(true, true, nil),
			expectedResult:  ctrl.Result{},
			validateResult: func(g *WithT, cp *cplane.AROControlPlane) {
				g.Expect(cp.Status.Ready).To(BeTrue())
				g.Expect(cp.Status.Initialization.ControlPlaneInitialized).To(HaveValue(BeTrue()))
			},
		},
		{
			name:            "ControlPlaneInitialized stays true when the control plane is no longer ready",
			aroControlPlane: initialized,
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(false, false, nil),
			expectedResult:  ctrl.Result{},
			validateResult: func(g *WithT, cp *cplane.AROControlPlane) {
				g.Expect(cp.Status.Ready).To(BeFalse())
				g.Expect(cp.Status.Initialization.ControlPlaneInitialized).To(HaveValue(BeTrue()))
			},
		},
		{
			name:            "paused cluster",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, true),
			newService:      fakeAROControlPlaneService(false, false, nil),
			expectedResult:  ctrl.Result{},
		},
		{
			name:            "control plane with pause annotation",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, true),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(false, false, nil),
			expectedResult:  ctrl.Result{},
		},
		{
			name:            "reconcile error - transient",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(false, false, azure.WithTransientError(errors.New("not done"), 15*time.Second)),
			expectedResult:  ctrl.Result{RequeueAfter: 15 * time.Second},
		},
		{
			name:            "reconcile error - terminal",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(false, false, azure.WithTerminalError(errors.New("invalid"))),
			expectedResult:  ctrl.Result{},
		},
		{
			name:            "reconcile error",
			aroControlPlane: createControlPlane(testControlPlaneName, testNamespace, nil, false),
			cluster:         createCluster(testClusterName, testNamespace, false),
			newService:      fakeAROControlPlaneService(false, false, errors.New("boom")),
			expectErr: func(g *WithT, err error) {
				g.Expect(err).To(MatchError(ContainSubstring("boom")))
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
			expectErr: terminal,
		},
		{
			name:            "no resources",
			aroControlPlane: withoutResources,
			cluster:         createCluster(testClusterName, testNamespace, false),
			expectErr:       terminal,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var initObjects []client.Object
			if tc.cluster != nil {
				initObjects = append(initObjects, tc.cluster)
			}
			if tc.aroControlPlane != nil {
				if tc.cluster != nil {
					tc.aroControlPlane.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: clusterv1.GroupVersion.String(),
						Kind:       "Cluster",
						Name:       tc.cluster.Name,
						UID:        tc.cluster.UID,
					}}
				}
				initObjects = append(initObjects, tc.aroControlPlane)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(aroControlPlaneTestScheme()).
				WithObjects(initObjects...).
				WithStatusSubresource(&cplane.AROControlPlane{}).
				Build()

			reconciler := &AROControlPlaneReconciler{
				Client:                          fakeClient,
				getNewAROControlPlaneReconciler: tc.newService,
			}

			result, err := reconciler.Reconcile(t.Context(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: testControlPlaneName, Namespace: testNamespace},
			})
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				tc.expectErr(g, err)
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result).To(Equal(tc.expectedResult))
			}

			if tc.validateResult != nil {
				updatedCP := &cplane.AROControlPlane{}
				g.Expect(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(tc.aroControlPlane), updatedCP)).To(Succeed())
				tc.validateResult(g, updatedCP)
			}
		})
	}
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

func TestAROControlPlaneReconciler_reconcileDelete(t *testing.T) {
	testCases := []struct {
		name            string
		deleteErr       error
		expectedResult  ctrl.Result
		expectedError   bool
		expectFinalizer bool
	}{
		{
			name:           "successful deletion removes the finalizer",
			expectedResult: ctrl.Result{},
		},
		{
			name:            "deletion with transient error",
			deleteErr:       azure.WithTransientError(errors.New("transient delete error"), 30*time.Second),
			expectedResult:  ctrl.Result{RequeueAfter: 30 * time.Second},
			expectFinalizer: true,
		},
		{
			name:            "deletion with error",
			deleteErr:       errors.New("delete error"),
			expectedError:   true,
			expectFinalizer: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cp := createControlPlane(testControlPlaneName, testNamespace, &metav1.Time{Time: time.Now()}, false)
			aroScope, err := scope.NewAROControlPlaneScope(scope.AROControlPlaneScopeParams{
				Client:       fake.NewClientBuilder().WithScheme(aroControlPlaneTestScheme()).Build(),
				ControlPlane: cp,
			})
			g.Expect(err).NotTo(HaveOccurred())

			reconciler := &AROControlPlaneReconciler{
				getNewAROControlPlaneReconciler: func(*scope.AROControlPlaneScope) *aroControlPlaneService {
					return &aroControlPlaneService{Delete: func(context.Context) error { return tc.deleteErr }}
				},
			}

			result, err := reconciler.reconcileDelete(t.Context(), aroScope)
			if tc.expectedError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result).To(Equal(tc.expectedResult))
			}
			if tc.expectFinalizer {
				g.Expect(cp.Finalizers).To(ContainElement(cplane.AROControlPlaneFinalizer))
			} else {
				g.Expect(cp.Finalizers).NotTo(ContainElement(cplane.AROControlPlaneFinalizer))
			}
		})
	}
}
