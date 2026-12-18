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
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	requeueAfter                      time.Duration

	onReconcile func(*infrav2exp.AROMachinePool)
	onDelete    func(*infrav2exp.AROMachinePool)

	machinePool                 *infrav2exp.AROMachinePool
	reconciledControlPlane      *cplane.AROControlPlane
	reconciled, paused, deleted int
}

func (f *fakeMachinePoolService) Reconcile(_ context.Context, controlPlane *cplane.AROControlPlane) (time.Duration, error) {
	f.reconciled++
	f.reconciledControlPlane = controlPlane
	if f.onReconcile != nil {
		f.onReconcile(f.machinePool)
	}
	return f.requeueAfter, f.reconcileErr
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
	// poolPaused sets the paused annotation on the AROMachinePool.
	poolPaused bool
	// ready marks the AROMachinePool ready and provisioned.
	ready bool
	// noOwnerMachinePool leaves the AROMachinePool without an owner MachinePool.
	noOwnerMachinePool bool
	// noMachinePool omits the owner MachinePool the AROMachinePool references.
	noMachinePool bool
	// noOwnerCluster leaves the MachinePool without an owner Cluster.
	noOwnerCluster bool
	// noCluster omits the owner Cluster the MachinePool references.
	noCluster bool
	// noControlPlaneRef leaves the Cluster controlPlaneRef unset.
	noControlPlaneRef bool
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
	if f.noControlPlaneRef {
		cluster.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{}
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
	if f.noOwnerCluster {
		machinePool.OwnerReferences = nil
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
	if f.poolPaused {
		if aroMachinePool.Annotations == nil {
			aroMachinePool.Annotations = map[string]string{}
		}
		aroMachinePool.Annotations[clusterv1.PausedAnnotation] = ""
	}
	if f.ready {
		aroMachinePool.Status.Ready = true
		aroMachinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(true)}
		conditions.Set(aroMachinePool, metav1.Condition{Type: infrav2exp.AROMachinePoolReadyCondition, Status: metav1.ConditionTrue, Reason: "Test"})
	}
	objects := []client.Object{aroMachinePool}
	if !f.noCluster {
		objects = append(objects, cluster)
	}
	if !f.noMachinePool {
		objects = append(objects, machinePool)
	}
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

// expectNotReady asserts the persisted AROMachinePool isn't ready, with the reason in AROMachinePoolReady.
func expectNotReady(t *testing.T, g *WithT, c client.Client, reason string) *infrav2exp.AROMachinePool {
	t.Helper()
	mp := getMP(t, c)
	g.Expect(mp.Status.Ready).To(BeFalse())
	g.Expect(conditions.IsFalse(mp, infrav2exp.AROMachinePoolReadyCondition)).To(BeTrue())
	g.Expect(conditions.GetReason(mp, infrav2exp.AROMachinePoolReadyCondition)).To(Equal(reason))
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

	for name, f := range map[string]mpControllerFixture{
		"waits for the owner MachinePool":           {noOwnerMachinePool: true},
		"waits for the owner Cluster":               {noOwnerCluster: true},
		"waits for a deleted owner MachinePool":     {noMachinePool: true},
		"waits for a deleted owner Cluster":         {noCluster: true},
		"waits for a deleted owner without pausing": {noCluster: true, paused: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			c, r, svc := newMPControllerTest(t, f)
			result, err := reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(ctrl.Result{}))
			g.Expect(svc.reconciled + svc.paused).To(BeZero())
			g.Expect(getMP(t, c).Finalizers).To(BeEmpty(), "the finalizer must not be added before the owners exist")
		})
	}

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
		svc.requeueAfter = aroMachinePoolResyncInterval
		svc.onReconcile = func(mp *infrav2exp.AROMachinePool) {
			mp.Status.Ready = true
			conditions.Set(mp, metav1.Condition{Type: infrav2exp.AROMachinePoolReadyCondition, Status: metav1.ConditionTrue, Reason: "Test"})
		}
		result, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: aroMachinePoolResyncInterval}), "the service decides when to observe the nodes again")
		g.Expect(svc.reconciled).To(Equal(1))
		g.Expect(svc.reconciledControlPlane.Name).To(Equal(testControlPlaneName))
		mp := getMP(t, c)
		g.Expect(mp.Status.Ready).To(BeTrue())
		g.Expect(conditions.IsTrue(mp, infrav2exp.AROMachinePoolReadyCondition)).To(BeTrue())
	})

	for name, f := range map[string]mpControllerFixture{
		"waits for the controlPlaneRef": {initialized: true, ready: true, noControlPlaneRef: true},
		"waits for the AROControlPlane": {initialized: true, ready: true, noControlPlane: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			c, r, svc := newMPControllerTest(t, f)
			result, err := reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(ctrl.Result{}))
			g.Expect(svc.reconciled).To(BeZero())
			mp := expectNotReady(t, g, c, waitingForControlPlaneReason)
			g.Expect(mp.Status.Initialization.Provisioned).To(Equal(ptr.To(true)), "Provisioned is never reset")
		})
	}

	t.Run("rejects a control plane other than AROControlPlane", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{initialized: true, ready: true, controlPlaneKind: "KubeadmControlPlane"})
		_, err := reconcileMP(t, r)
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
		g.Expect(err).To(MatchError(errMachinePoolWithoutAROControlPlane))
		g.Expect(svc.reconciled).To(BeZero())
		expectNotReady(t, g, c, invalidControlPlaneReason)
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
		"paused":                         {initialized: true, paused: true},
		"paused without control plane":   {initialized: true, paused: true, noControlPlane: true},
		"pool paused, cluster unpaused":  {initialized: true, ready: true, poolPaused: true},
		"pool paused without the owners": {initialized: true, ready: true, poolPaused: true, noMachinePool: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			c, r, svc := newMPControllerTest(t, f)
			_, err := reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(svc.paused).To(Equal(1))
			g.Expect(svc.reconciled).To(BeZero())
			mp := getMP(t, c)
			g.Expect(mp.Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
			g.Expect(mp.Status.Ready).To(Equal(f.ready), "pausing doesn't change the readiness")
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
	pending := []infrav1.ResourceStatus{{Ready: false}}
	for name, f := range map[string]mpControllerFixture{
		"waits for the resources":                           {deleting: true, resourceStatuses: pending},
		"waits for the resources without the control plane": {deleting: true, noControlPlane: true, resourceStatuses: pending},
		"deletes without the owner MachinePool":             {deleting: true, noMachinePool: true, resourceStatuses: pending},
		"deletes without the owner Cluster":                 {deleting: true, noCluster: true, resourceStatuses: pending},
		"deletes without owner references":                  {deleting: true, noOwnerMachinePool: true, resourceStatuses: pending},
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

	// ARO-HCP forbids deleting the last node pool of a cluster: the deletion of the HcpOpenShiftCluster deletes it.
	expectLeftToClusterDeletion := func(t *testing.T, g *WithT, c client.Client, svc *fakeMachinePoolService, result ctrl.Result, err error) {
		t.Helper()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(svc.paused).To(Equal(1), "the node pool must be paused, so ASO doesn't delete it in Azure")
		err = c.Get(t.Context(), types.NamespacedName{Namespace: testNamespace, Name: testMachinePoolName}, &infrav2exp.AROMachinePool{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the finalizer must be removed: %v", err)
	}

	t.Run("leaves the node pool to the cluster deletion", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true, clusterDeleting: true, resourceStatuses: pending})
		result, err := reconcileMP(t, r)
		expectLeftToClusterDeletion(t, g, c, svc, result, err)
		g.Expect(svc.deleted).To(BeZero(), "the node pool must not be deleted on its own")
	})

	t.Run("leaves a node pool already being deleted to the cluster deletion", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true, resourceStatuses: pending})
		result, err := reconcileMP(t, r)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: aroMachinePoolDeleteRequeueAfter}))
		g.Expect(svc.deleted).To(Equal(1))

		// The cluster is deleted while the node pool deletion waits, for example on the last node pool.
		cluster := &clusterv1.Cluster{}
		g.Expect(c.Get(t.Context(), types.NamespacedName{Namespace: testNamespace, Name: testClusterName}, cluster)).To(Succeed())
		cluster.Finalizers = []string{"test"}
		g.Expect(c.Update(t.Context(), cluster)).To(Succeed())
		g.Expect(c.Delete(t.Context(), cluster)).To(Succeed())

		result, err = reconcileMP(t, r)
		expectLeftToClusterDeletion(t, g, c, svc, result, err)
		g.Expect(svc.deleted).To(Equal(1), "the node pool must not be deleted again")
	})

	t.Run("doesn't block the cluster deletion on a reconcile policy the user set", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true, clusterDeleting: true, resourceStatuses: pending})
		svc.pauseErr = reconcile.TerminalError(errors.New(`reconcile policy is "detach-on-delete", set outside of CAPZ`))
		result, err := reconcileMP(t, r)
		expectLeftToClusterDeletion(t, g, c, svc, result, err)
	})

	t.Run("doesn't block the cluster deletion without the node pool CRD", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true, clusterDeleting: true, resourceStatuses: pending})
		svc.pauseErr = fmt.Errorf("failed to pause ASO resources: failed to get resource: %w",
			&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: aroHCPGroup, Kind: scope.HcpNodePoolKindName}})
		result, err := reconcileMP(t, r)
		expectLeftToClusterDeletion(t, g, c, svc, result, err)
	})

	t.Run("retries pausing the node pool before the cluster deletion", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true, clusterDeleting: true, resourceStatuses: pending})
		svc.pauseErr = errors.New("conflict")
		_, err := reconcileMP(t, r)
		g.Expect(err).To(MatchError(ContainSubstring("conflict")))
		g.Expect(getMP(t, c).Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
	})

	// A pause takes precedence over the deletion, also when the cluster is deleted.
	for name, f := range map[string]mpControllerFixture{
		"cluster paused": {initialized: true, deleting: true, clusterDeleting: true, paused: true, resourceStatuses: pending},
		"pool paused":    {initialized: true, deleting: true, clusterDeleting: true, poolPaused: true, resourceStatuses: pending},
	} {
		t.Run("waits for the resume to delete: "+name, func(t *testing.T) {
			g := NewWithT(t)
			c, r, svc := newMPControllerTest(t, f)
			_, err := reconcileMP(t, r)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(svc.paused).To(Equal(1))
			g.Expect(svc.deleted).To(BeZero())
			g.Expect(getMP(t, c).Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
		})
	}

	t.Run("keeps the finalizer when deleting fails", func(t *testing.T) {
		g := NewWithT(t)
		c, r, svc := newMPControllerTest(t, mpControllerFixture{deleting: true})
		svc.deleteErr = errors.New("delete error")
		_, err := reconcileMP(t, r)
		g.Expect(err).To(MatchError(ContainSubstring("delete error")))
		g.Expect(getMP(t, c).Finalizers).To(ContainElement(infrav2exp.AROMachinePoolFinalizer))
	})
}

func TestClusterControlPlaneRefChanged(t *testing.T) {
	cluster := func(ref clusterv1.ContractVersionedObjectReference, paused bool) *clusterv1.Cluster {
		return &clusterv1.Cluster{Spec: clusterv1.ClusterSpec{ControlPlaneRef: ref, Paused: ptr.To(paused)}}
	}
	ref := clusterv1.ContractVersionedObjectReference{APIGroup: cplane.GroupVersion.Group, Kind: cplane.AROControlPlaneKind, Name: testControlPlaneName}
	tests := []struct {
		name     string
		old, new *clusterv1.Cluster
		want     bool
	}{
		{name: "controlPlaneRef set", old: cluster(clusterv1.ContractVersionedObjectReference{}, false), new: cluster(ref, false), want: true},
		{name: "controlPlaneRef changed", old: cluster(ref, false), new: cluster(clusterv1.ContractVersionedObjectReference{APIGroup: ref.APIGroup, Kind: ref.Kind, Name: "other"}, false), want: true},
		{name: "other change", old: cluster(ref, false), new: cluster(ref, true)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(clusterControlPlaneRefChanged().Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new})).To(Equal(tc.want))
		})
	}
	g := NewWithT(t)
	g.Expect(clusterControlPlaneRefChanged().Create(event.CreateEvent{Object: cluster(ref, false)})).To(BeFalse())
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
	mapper, err := aroControlPlaneToAROMachinePoolsMapper(t.Context(), c, scheme, log.Log)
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
