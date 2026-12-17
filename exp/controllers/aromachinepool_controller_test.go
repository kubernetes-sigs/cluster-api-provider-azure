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

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
)

const testMachinePoolName = "test-mp"

// FakeClusterTracker is a controllers.ClusterTracker returning the client of getClientFunc.
type FakeClusterTracker struct {
	getClientFunc func(context.Context, types.NamespacedName) (client.Client, error)
}

func (c *FakeClusterTracker) GetClient(ctx context.Context, name types.NamespacedName) (client.Client, error) {
	if c.getClientFunc == nil {
		return nil, errors.New("no workload cluster")
	}
	return c.getClientFunc(ctx, name)
}

// fakeMachinePoolService records the calls of the controller. Reconcile and Delete can change the AROMachinePool
// like the real service does.
type fakeMachinePoolService struct {
	reconcileErr, pauseErr, deleteErr error

	onReconcile func(*infrav2exp.AROMachinePool)
	onDelete    func(*infrav2exp.AROMachinePool)

	machinePool                 *infrav2exp.AROMachinePool
	reconciledControlPlane      *cplane.AROControlPlane
	reconciled, paused, deleted int
}

func (f *fakeMachinePoolService) Reconcile(_ context.Context, controlPlane *cplane.AROControlPlane) error {
	f.reconciled++
	f.reconciledControlPlane = controlPlane
	if f.onReconcile != nil {
		f.onReconcile(f.machinePool)
	}
	return f.reconcileErr
}

func (f *fakeMachinePoolService) Pause(context.Context) error {
	f.paused++
	return f.pauseErr
}

func (f *fakeMachinePoolService) Delete(context.Context) error {
	f.deleted++
	if f.onDelete != nil {
		f.onDelete(f.machinePool)
	}
	return f.deleteErr
}

// mpControllerFixture describes the objects of an AROMachinePool controller test.
type mpControllerFixture struct {
	// initialized adds the finalizer and the block-move annotation to the AROMachinePool.
	initialized bool
	// deleting sets a deletion timestamp on the AROMachinePool.
	deleting bool
	// clusterDeleting sets a deletion timestamp on the Cluster.
	clusterDeleting bool
	// paused pauses the Cluster.
	paused bool
	// noOwnerMachinePool leaves the AROMachinePool without an owner MachinePool.
	noOwnerMachinePool bool
	// noControlPlane omits the AROControlPlane.
	noControlPlane bool
	// controlPlaneKind overrides the kind of the Cluster controlPlaneRef.
	controlPlaneKind string
	// resourceStatuses are the AROMachinePool status.resources.
	resourceStatuses []infrav1.ResourceStatus
}

func newMPControllerTest(t *testing.T, f mpControllerFixture) (client.Client, *AROMachinePoolReconciler, *fakeMachinePoolService) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clusterv1.AddToScheme, infrav2exp.AddToScheme, cplane.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	cpKind := f.controlPlaneKind
	if cpKind == "" {
		cpKind = cplane.AROControlPlaneKind
	}
	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace},
		Spec: clusterv1.ClusterSpec{
			Paused:          ptr.To(f.paused),
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{APIGroup: cplane.GroupVersion.Group, Kind: cpKind, Name: testControlPlaneName},
		},
	}
	if f.clusterDeleting {
		cluster.Finalizers = []string{"test"}
		cluster.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	}
	machinePool := &clusterv1.MachinePool{
		ObjectMeta: metav1.ObjectMeta{
			Name: testMachinePoolName, Namespace: testNamespace,
			Labels:          map[string]string{clusterv1.ClusterNameLabel: testClusterName},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: testClusterName, UID: "cluster-uid"}},
		},
		Spec: clusterv1.MachinePoolSpec{ClusterName: testClusterName},
	}
	aroMachinePool := &infrav2exp.AROMachinePool{
		ObjectMeta: metav1.ObjectMeta{Name: testMachinePoolName, Namespace: testNamespace},
		Spec:       infrav2exp.AROMachinePoolSpec{Resources: []runtime.RawExtension{rawResource(nodePoolObject(""))}},
		Status:     infrav2exp.AROMachinePoolStatus{Resources: f.resourceStatuses},
	}
	if !f.noOwnerMachinePool {
		aroMachinePool.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(), Kind: "MachinePool", Name: testMachinePoolName, UID: "mp-uid",
		}}
	}
	if f.initialized || f.deleting {
		aroMachinePool.Finalizers = []string{infrav2exp.AROMachinePoolFinalizer}
		aroMachinePool.Annotations = map[string]string{clusterctlv1.BlockMoveAnnotation: "true"}
	}
	if f.deleting {
		aroMachinePool.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	}
	objects := []client.Object{cluster, machinePool, aroMachinePool}
	if !f.noControlPlane {
		objects = append(objects, &cplane.AROControlPlane{ObjectMeta: metav1.ObjectMeta{Name: testControlPlaneName, Namespace: testNamespace}})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&infrav2exp.AROMachinePool{}).Build()

	svc := &fakeMachinePoolService{}
	r := NewAROMachinePoolReconciler(c, reconciler.Timeouts{}, "", &FakeClusterTracker{})
	r.newMachinePoolService = func(s *scope.AROMachinePoolScope) machinePoolService {
		svc.machinePool = s.InfraMachinePool
		return svc
	}
	return c, r, svc
}

func reconcileMP(t *testing.T, r *AROMachinePoolReconciler) (ctrl.Result, error) {
	t.Helper()
	return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: testMachinePoolName}})
}

func getMP(t *testing.T, c client.Client) *infrav2exp.AROMachinePool {
	t.Helper()
	mp := &infrav2exp.AROMachinePool{}
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: testNamespace, Name: testMachinePoolName}, mp); err != nil {
		t.Fatal(err)
	}
	return mp
}

func TestAROMachinePoolReconciler_Reconcile(t *testing.T) {
	t.Run("missing AROMachinePool", func(t *testing.T) {
		g := NewWithT(t)
		_, r, svc := newMPControllerTest(t, mpControllerFixture{})
		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "missing"}})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(svc.reconciled).To(BeZero())
	})

	t.Run("waits for the owner MachinePool", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{noOwnerMachinePool: true})
		result, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(svc.reconciled).To(BeZero())
		g.Expect(getMP(t, c).Finalizers).To(BeEmpty())
	})

	t.Run("persists the finalizer and the block-move annotation first", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{})
		result, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{Requeue: true}))
		g.Expect(svc.reconciled).To(BeZero())
		mp := getMP(t, c)
		g.Expect(mp.Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
		g.Expect(mp.Annotations).To(HaveKey(clusterctlv1.BlockMoveAnnotation))
	})

	t.Run("reconciles the service with the AROControlPlane", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{initialized: true})
		svc.onReconcile = func(mp *infrav2exp.AROMachinePool) {
			mp.Status.Ready = true
			conditions.Set(mp, metav1.Condition{Type: infrav2exp.AROMachinePoolReadyCondition, Status: metav1.ConditionTrue, Reason: "Test"})
		}
		result, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(svc.reconciled).To(Equal(1))
		g.Expect(svc.reconciledControlPlane.Name).To(Equal(testControlPlaneName))
		mp := getMP(t, c)
		g.Expect(mp.Status.Ready).To(BeTrue())
		g.Expect(conditions.IsTrue(mp, infrav2exp.AROMachinePoolReadyCondition)).To(BeTrue())
	})

	t.Run("waits for the AROControlPlane", func(t *testing.T) {
		g := NewWithT(t)
		_, r, svc := newMPControllerTest(t, mpControllerFixture{initialized: true, noControlPlane: true})
		result, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(svc.reconciled).To(BeZero())
	})

	t.Run("rejects a control plane other than AROControlPlane", func(t *testing.T) {
		g := NewWithT(t)
		_, r, svc := newMPControllerTest(t, mpControllerFixture{initialized: true, controlPlaneKind: "KubeadmControlPlane"})
		_, err := reconcileMP(t, r)
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
		g.Expect(err).To(MatchError(errMachinePoolWithoutAROControlPlane))
		g.Expect(svc.reconciled).To(BeZero())
	})

	t.Run("persists the status when the service fails", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{initialized: true})
		svc.reconcileErr = errors.New("reconcile error")
		svc.onReconcile = func(mp *infrav2exp.AROMachinePool) {
			conditions.Set(mp, metav1.Condition{Type: infrav2exp.AROMachinePoolReadyCondition, Status: metav1.ConditionFalse, Reason: invalidResourcesReason})
		}
		_, err := reconcileMP(t, r)
		g.Expect(err).To(MatchError(ContainSubstring("reconcile error")))
		g.Expect(conditions.GetReason(getMP(t, c), infrav2exp.AROMachinePoolReadyCondition)).To(Equal(invalidResourcesReason))
	})
}

func TestAROMachinePoolReconciler_ReconcilePause(t *testing.T) {
	for name, f := range map[string]mpControllerFixture{
		"paused":                       {initialized: true, paused: true},
		"paused without control plane": {initialized: true, paused: true, noControlPlane: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			c, r, svc := newMPControllerTest(t, f)
			_, err := reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(svc.paused).To(Equal(1))
			g.Expect(svc.reconciled).To(BeZero())
			g.Expect(getMP(t, c).Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
		})
	}

	t.Run("keeps the block-move annotation when pausing fails", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{initialized: true, paused: true})
		svc.pauseErr = errors.New("pause error")
		_, err := reconcileMP(t, r)
		g.Expect(err).To(MatchError(ContainSubstring("pause error")))
		g.Expect(getMP(t, c).Annotations).To(HaveKey(clusterctlv1.BlockMoveAnnotation))
	})
}

func TestAROMachinePoolReconciler_ReconcileDelete(t *testing.T) {
	for name, f := range map[string]mpControllerFixture{
		"waits for the resources":                           {deleting: true, resourceStatuses: []infrav1.ResourceStatus{{Ready: false}}},
		"waits for the resources without the control plane": {deleting: true, noControlPlane: true, resourceStatuses: []infrav1.ResourceStatus{{Ready: false}}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			c, r, svc := newMPControllerTest(t, f)
			result, err := reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: aroMachinePoolDeleteRequeueAfter}))
			g.Expect(svc.deleted).To(Equal(1))
			g.Expect(getMP(t, c).Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))

			// The resources are gone.
			svc.onDelete = func(mp *infrav2exp.AROMachinePool) { mp.Status.Resources = nil }
			result, err = reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(ctrl.Result{}))
			g.Expect(svc.deleted).To(Equal(2))
			err = c.Get(t.Context(), types.NamespacedName{Namespace: testNamespace, Name: testMachinePoolName}, &infrav2exp.AROMachinePool{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the AROMachinePool must be gone once its finalizer is removed: %v", err)
		})
	}

	t.Run("leaves the node pool to the cluster deletion", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true, clusterDeleting: true, resourceStatuses: []infrav1.ResourceStatus{{Ready: true}}})
		_, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(svc.deleted).To(BeZero())
		err = c.Get(t.Context(), types.NamespacedName{Namespace: testNamespace, Name: testMachinePoolName}, &infrav2exp.AROMachinePool{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("keeps the finalizer when deleting fails", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true})
		svc.deleteErr = errors.New("delete error")
		_, err := reconcileMP(t, r)
		g.Expect(err).To(MatchError(ContainSubstring("delete error")))
		g.Expect(getMP(t, c).Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
	})
}

func TestAROControlPlaneToAROMachinePoolsMapper(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clusterv1.AddToScheme, infrav2exp.AddToScheme, cplane.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	machinePool := func(name, cluster, kind string) *clusterv1.MachinePool {
		return &clusterv1.MachinePool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: map[string]string{clusterv1.ClusterNameLabel: cluster}},
			Spec: clusterv1.MachinePoolSpec{ClusterName: cluster, Template: clusterv1.MachineTemplateSpec{Spec: clusterv1.MachineSpec{
				ClusterName: cluster,
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav2exp.GroupVersion.Group, Kind: kind, Name: name + "-infra",
				},
			}}},
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		machinePool("mp1", testClusterName, infrav2exp.AROMachinePoolKind),
		machinePool("mp2", testClusterName, infrav2exp.AROMachinePoolKind),
		machinePool("other-kind", testClusterName, "AzureMachinePool"),
		machinePool("other-cluster", "other", infrav2exp.AROMachinePoolKind),
	).Build()
	mapper, err := AROControlPlaneToAROMachinePoolsMapper(t.Context(), c, scheme, log.Log)
	if err != nil {
		t.Fatal(err)
	}

	controlPlane := func(owned, deleting bool) *cplane.AROControlPlane {
		cp := &cplane.AROControlPlane{ObjectMeta: metav1.ObjectMeta{Name: testControlPlaneName, Namespace: testNamespace}}
		if owned {
			cp.OwnerReferences = []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: testClusterName}}
		}
		if deleting {
			cp.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
		}
		return cp
	}

	tests := []struct {
		name string
		obj  client.Object
		want []reconcile.Request
	}{
		{
			name: "the AROMachinePools of the cluster",
			obj:  controlPlane(true, false),
			want: []reconcile.Request{
				{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "mp1-infra"}},
				{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "mp2-infra"}},
			},
		},
		{name: "no owner cluster", obj: controlPlane(false, false)},
		{name: "deleted control plane", obj: controlPlane(true, true)},
		{name: "not an AROControlPlane", obj: &clusterv1.Cluster{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(mapper(t.Context(), tc.obj)).To(ConsistOf(tc.want))
		})
	}
}

func TestAROMachinePoolToInfrastructureMapFunc(t *testing.T) {
	mapper := AROMachinePoolToInfrastructureMapFunc(infrav2exp.GroupVersion.WithKind(infrav2exp.AROMachinePoolKind), log.Log)
	machinePool := func(group, kind string) *clusterv1.MachinePool {
		return &clusterv1.MachinePool{
			ObjectMeta: metav1.ObjectMeta{Name: "mp", Namespace: testNamespace},
			Spec: clusterv1.MachinePoolSpec{Template: clusterv1.MachineTemplateSpec{Spec: clusterv1.MachineSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: group, Kind: kind, Name: "infra"},
			}}},
		}
	}

	tests := []struct {
		name string
		obj  client.Object
		want []reconcile.Request
	}{
		{
			name: "AROMachinePool reference",
			obj:  machinePool(infrav2exp.GroupVersion.Group, infrav2exp.AROMachinePoolKind),
			want: []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "infra"}}},
		},
		{name: "other kind", obj: machinePool(infrav2exp.GroupVersion.Group, "AzureMachinePool")},
		{name: "other group", obj: machinePool("example.com", infrav2exp.AROMachinePoolKind)},
		{name: "not a MachinePool", obj: &clusterv1.Cluster{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(mapper(t.Context(), tc.obj)).To(ConsistOf(tc.want))
		})
	}
}
