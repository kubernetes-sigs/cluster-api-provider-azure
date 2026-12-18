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
	"testing"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/controllers"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
)

const (
	testAROMachinePoolUID = "test-aromachinepool-uid"
	// testNodePoolKinds is the owned-kinds annotation value of an AROMachinePool that applied its node pool.
	testNodePoolKinds = scope.HcpNodePoolKindName + ".v20260901preview." + aroHCPGroup
	// testASOFinalizer stands in for the finalizer ASO keeps on a resource until it's deleted in Azure.
	testASOFinalizer = "serviceoperator.azure.com/finalizer"
)

// aroMachinePoolLifecycleEnv runs the AROMachinePool controller with the real machine pool service and the shared ASO
// resource reconciler on a fake client, for an AROMachinePool whose ready node pool is controlled by it.
type aroMachinePoolLifecycleEnv struct {
	c        client.Client
	cluster  *clusterv1.Cluster
	nodePool *unstructured.Unstructured
	// reconcileOnce reconciles the AROMachinePool and expects no error.
	reconcileOnce     func() ctrl.Result
	getAROMachinePool func() *infrav2exp.AROMachinePool
	// nodePoolPolicy returns the reconcile policy of the node pool, empty without one.
	nodePoolPolicy   func() string
	setClusterPaused func(bool)
	mpKey            types.NamespacedName
	nodePoolKey      client.ObjectKey
}

// newAROMachinePoolLifecycleEnv returns the environment of an AROMachinePool whose Cluster is paused.
func newAROMachinePoolLifecycleEnv(t *testing.T, g *WithT) *aroMachinePoolLifecycleEnv {
	t.Helper()
	ctx := t.Context()

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clusterv1.AddToScheme, infrav2exp.AddToScheme, cplane.AddToScheme, asoredhatopenshiftv2026.AddToScheme, corev1.AddToScheme} {
		g.Expect(add(scheme)).To(Succeed())
	}

	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace, UID: "cluster-uid"},
		Spec: clusterv1.ClusterSpec{
			Paused:          ptr.To(true),
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{APIGroup: cplane.GroupVersion.Group, Kind: cplane.AROControlPlaneKind, Name: testControlPlaneName},
		},
	}
	machinePool := &clusterv1.MachinePool{
		ObjectMeta: metav1.ObjectMeta{
			Name: testMachinePoolName, Namespace: testNamespace, UID: "mp-uid",
			Labels:          map[string]string{clusterv1.ClusterNameLabel: testClusterName},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: testClusterName, UID: "cluster-uid"}},
		},
		Spec: clusterv1.MachinePoolSpec{ClusterName: testClusterName, Replicas: ptr.To[int32](2)},
	}
	aroMachinePool := &infrav2exp.AROMachinePool{
		ObjectMeta: metav1.ObjectMeta{
			Name: testMachinePoolName, Namespace: testNamespace, UID: testAROMachinePoolUID,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "MachinePool", Name: testMachinePoolName, UID: "mp-uid"}},
			Finalizers:      []string{infrav2exp.AROMachinePoolFinalizer},
			Annotations: map[string]string{
				clusterctlv1.BlockMoveAnnotation: "true",
				testOwnedKindsAnnotation:         testNodePoolKinds,
			},
		},
		Spec: infrav2exp.AROMachinePoolSpec{Resources: []runtime.RawExtension{rawResource(nodePoolObject(""))}},
		Status: infrav2exp.AROMachinePoolStatus{
			Ready:          true,
			Initialization: &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(true)},
		},
	}
	controlPlane := &cplane.AROControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: testControlPlaneName, Namespace: testNamespace},
		Spec: cplane.AROControlPlaneSpec{Resources: []runtime.RawExtension{rawResource(map[string]interface{}{
			"apiVersion": aroHCPAPIVersion,
			"kind":       scope.HcpClusterKindName,
			"metadata":   map[string]interface{}{"name": testClusterName},
		})}},
	}
	conditions.Set(controlPlane, metav1.Condition{Type: cplane.HcpClusterReadyCondition, Status: metav1.ConditionTrue, Reason: "Test"})
	nodePool := readyNodePool()
	nodePool.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: infrav2exp.GroupVersion.String(), Kind: infrav2exp.AROMachinePoolKind, Name: testMachinePoolName, UID: testAROMachinePoolUID,
		Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
	}})
	nodePool.SetFinalizers([]string{testASOFinalizer})

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, machinePool, aroMachinePool, controlPlane, nodePool).
		WithStatusSubresource(&infrav2exp.AROMachinePool{}).
		// Like the API server, so the resource reconciler sees which field manager paused a resource.
		WithReturnManagedFields().
		Build()
	workloadScheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(workloadScheme)).To(Succeed())
	nodes := poolNodes(2)
	workloadClient := fake.NewClientBuilder().WithScheme(workloadScheme).WithObjects(&nodes[0], &nodes[1]).Build()
	tracker := &FakeClusterTracker{getClientFunc: func(context.Context, types.NamespacedName) (client.Client, error) { return workloadClient, nil }}

	r := NewAROMachinePoolReconciler(c, reconciler.Timeouts{}, "", tracker)
	r.newMachinePoolService = func(s *scope.AROMachinePoolScope) machinePoolService {
		svc := newAROMachinePoolService(s, tracker)
		svc.newResourceReconciler = func(machinePool *infrav2exp.AROMachinePool, resources []*unstructured.Unstructured) resourceReconciler {
			return controllers.NewResourceReconciler(c, resources, machinePool, noopWatcher{})
		}
		return svc
	}

	mpKey := types.NamespacedName{Namespace: testNamespace, Name: testMachinePoolName}
	nodePoolKey := client.ObjectKey{Namespace: testNamespace, Name: mpTestNodePoolName}
	reconcileOnce := func() ctrl.Result {
		t.Helper()
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: mpKey})
		g.Expect(err).NotTo(HaveOccurred())
		return result
	}
	getAROMachinePool := func() *infrav2exp.AROMachinePool {
		t.Helper()
		mp := &infrav2exp.AROMachinePool{}
		g.Expect(c.Get(ctx, mpKey, mp)).To(Succeed())
		return mp
	}
	// nodePoolPolicy returns the reconcile policy of the node pool, empty without one.
	nodePoolPolicy := func() string {
		t.Helper()
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(nodePool.GroupVersionKind())
		g.Expect(c.Get(ctx, nodePoolKey, live)).To(Succeed())
		return live.GetAnnotations()[asoannotations.ReconcilePolicy]
	}
	setClusterPaused := func(paused bool) {
		t.Helper()
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.Paused = ptr.To(paused)
		g.Expect(c.Update(ctx, cluster)).To(Succeed())
	}

	return &aroMachinePoolLifecycleEnv{
		c: c, cluster: cluster, nodePool: nodePool,
		reconcileOnce: reconcileOnce, getAROMachinePool: getAROMachinePool, nodePoolPolicy: nodePoolPolicy, setClusterPaused: setClusterPaused,
		mpKey: mpKey, nodePoolKey: nodePoolKey,
	}
}

// TestAROMachinePoolReconciler_PauseResumeDeleteLifecycle runs the controller with the real machine pool service and
// the shared ASO resource reconciler: pausing applies ASO's skip reconcile policy, resuming removes it, and deleting a
// node pool that CAPZ paused before removes the policy, so ASO deletes it in Azure, and keeps the finalizer until it's
// gone.
func TestAROMachinePoolReconciler_PauseResumeDeleteLifecycle(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	env := newAROMachinePoolLifecycleEnv(t, g)
	c, nodePool, mpKey, nodePoolKey := env.c, env.nodePool, env.mpKey, env.nodePoolKey
	reconcileOnce, getAROMachinePool, nodePoolPolicy, setClusterPaused := env.reconcileOnce, env.getAROMachinePool, env.nodePoolPolicy, env.setClusterPaused

	// Pausing applies the skip policy and allows a move, without changing the readiness.
	reconcileOnce()
	g.Expect(nodePoolPolicy()).To(Equal(string(asoannotations.ReconcilePolicySkip)))
	paused := getAROMachinePool()
	g.Expect(paused.Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
	g.Expect(paused.Status.Ready).To(BeTrue())

	// Resuming blocks a move again, then removes the skip policy.
	setClusterPaused(false)
	g.Expect(reconcileOnce()).To(Equal(ctrl.Result{Requeue: true}))
	g.Expect(getAROMachinePool().Annotations).To(HaveKeyWithValue(clusterctlv1.BlockMoveAnnotation, "true"))
	reconcileOnce()
	g.Expect(nodePoolPolicy()).To(BeEmpty(), "resuming must remove ASO's skip policy")

	// The AROMachinePool is deleted while paused: nothing happens until the cluster is resumed.
	setClusterPaused(true)
	reconcileOnce()
	g.Expect(nodePoolPolicy()).To(Equal(string(asoannotations.ReconcilePolicySkip)))
	g.Expect(c.Delete(ctx, getAROMachinePool())).To(Succeed())
	reconcileOnce()
	g.Expect(getAROMachinePool().Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
	g.Expect(nodePoolPolicy()).To(Equal(string(asoannotations.ReconcilePolicySkip)))

	// Once resumed, deleting removes CAPZ's skip policy, so ASO deletes the node pool in Azure, and waits for it.
	setClusterPaused(false)
	g.Expect(reconcileOnce()).To(Equal(ctrl.Result{RequeueAfter: aroMachinePoolDeleteRequeueAfter}))
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(nodePool.GroupVersionKind())
	g.Expect(c.Get(ctx, nodePoolKey, live)).To(Succeed())
	g.Expect(live.GetDeletionTimestamp()).NotTo(BeNil())
	g.Expect(live.GetAnnotations()).NotTo(HaveKey(asoannotations.ReconcilePolicy), "a CAPZ pause must not keep ASO from deleting the node pool in Azure")
	deleting := getAROMachinePool()
	g.Expect(deleting.Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
	g.Expect(deleting.Status.Resources).To(HaveLen(1))

	// ASO deleted the node pool.
	live.SetFinalizers(nil)
	g.Expect(c.Update(ctx, live)).To(Succeed())
	g.Expect(reconcileOnce()).To(Equal(ctrl.Result{}))
	err := c.Get(ctx, mpKey, &infrav2exp.AROMachinePool{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the AROMachinePool must be gone once its node pool is: %v", err)
}

// TestAROMachinePoolReconciler_ClusterDeletionLifecycle runs the controller with the real machine pool service and the
// shared ASO resource reconciler while the whole cluster is deleted: the node pool gets ASO's skip reconcile policy, so
// ASO doesn't delete it in Azure, which ARO-HCP rejects for the last node pool, and the AROMachinePool is gone without
// waiting for it. The HcpOpenShiftCluster deletion deletes the node pool in Azure. A reconcile policy the user set is
// kept and doesn't block the deletion.
func TestAROMachinePoolReconciler_ClusterDeletionLifecycle(t *testing.T) {
	for name, tc := range map[string]struct {
		userPolicy, wantPolicy string
	}{
		"without a reconcile policy":              {wantPolicy: string(asoannotations.ReconcilePolicySkip)},
		"with a user-set detach-on-delete policy": {userPolicy: string(asoannotations.ReconcilePolicyDetachOnDelete), wantPolicy: string(asoannotations.ReconcilePolicyDetachOnDelete)},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			env := newAROMachinePoolLifecycleEnv(t, g)
			env.setClusterPaused(false)
			env.reconcileOnce()
			g.Expect(env.nodePoolPolicy()).To(BeEmpty())

			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(env.nodePool.GroupVersionKind())
			if tc.userPolicy != "" {
				g.Expect(env.c.Get(ctx, env.nodePoolKey, live)).To(Succeed())
				annotations := live.GetAnnotations()
				if annotations == nil {
					annotations = map[string]string{}
				}
				annotations[asoannotations.ReconcilePolicy] = tc.userPolicy
				live.SetAnnotations(annotations)
				g.Expect(env.c.Update(ctx, live, client.FieldOwner("user"))).To(Succeed())
			}

			g.Expect(env.c.Get(ctx, client.ObjectKeyFromObject(env.cluster), env.cluster)).To(Succeed())
			env.cluster.Finalizers = []string{"test"}
			g.Expect(env.c.Update(ctx, env.cluster)).To(Succeed())
			g.Expect(env.c.Delete(ctx, env.cluster)).To(Succeed())
			g.Expect(env.c.Delete(ctx, env.getAROMachinePool())).To(Succeed())

			g.Expect(env.reconcileOnce()).To(Equal(ctrl.Result{}))
			err := env.c.Get(ctx, env.mpKey, &infrav2exp.AROMachinePool{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the AROMachinePool must not wait for the node pool: %v", err)
			g.Expect(env.c.Get(ctx, env.nodePoolKey, live)).To(Succeed())
			g.Expect(live.GetDeletionTimestamp()).To(BeNil(), "CAPZ must leave the node pool to the garbage collector")
			g.Expect(live.GetAnnotations()).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, tc.wantPolicy))
		})
	}
}
