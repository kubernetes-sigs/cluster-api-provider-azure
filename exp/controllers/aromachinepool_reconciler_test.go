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
	"encoding/json"
	"errors"
	"testing"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

const (
	mpTestNodePoolName = "test-cluster-mp1"
	aroHCPAPIVersion   = "redhatopenshift.azure.com/v20260901preview"
)

// mpFixture describes the objects of an AROMachinePool service test. The zero value is a ready control plane with
// an HcpOpenShiftCluster named after the cluster, and a node pool that doesn't exist yet.
type mpFixture struct {
	// hcpName is the name of the HcpOpenShiftCluster in the AROControlPlane, testClusterName if empty.
	hcpName string
	// hcpBaseDomainPrefix is reported in the status of the live HcpOpenShiftCluster, if set.
	hcpBaseDomainPrefix string
	// controlPlaneNotReady leaves the HcpClusterReady condition of the AROControlPlane false.
	controlPlaneNotReady bool
	// nodePoolResources replaces the spec.resources of the AROMachinePool.
	nodePoolResources []runtime.RawExtension
	// nodePoolAzureName is the spec.azureName of the node pool.
	nodePoolAzureName string
	// liveNodePool is the node pool in the API server, if any.
	liveNodePool *unstructured.Unstructured
	// resourceStatuses are the AROMachinePool status.resources.
	resourceStatuses []infrav1.ResourceStatus
	// autoscaling enables ARO autoscaling in the node pool.
	autoscaling bool
	// nodes are the workload cluster nodes.
	nodes []corev1.Node
	// interceptGet intercepts Get calls of the management cluster client.
	interceptGet func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error
}

type mpTestEnv struct {
	client       client.Client
	scope        *scope.AROMachinePoolScope
	controlPlane *cplane.AROControlPlane
	mock         *mockResourceReconciler
	service      *aroMachinePoolService
}

func rawResource(obj map[string]interface{}) runtime.RawExtension {
	raw, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}
	return runtime.RawExtension{Raw: raw}
}

// nodePoolObject returns the test node pool as a user writes it, without the owner CAPZ sets.
func nodePoolObject(azureName string) map[string]interface{} {
	spec := map[string]interface{}{}
	if azureName != "" {
		spec["azureName"] = azureName
	}
	return map[string]interface{}{
		"apiVersion": aroHCPAPIVersion,
		"kind":       scope.HcpNodePoolKindName,
		"metadata":   map[string]interface{}{"name": mpTestNodePoolName},
		"spec":       spec,
	}
}

// liveNodePool returns a node pool as ASO reports it, with a Ready condition for observedGeneration.
func liveNodePool(generation, observedGeneration int64, ready metav1.ConditionStatus, replicas int64) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: nodePoolObject("")}
	u.SetNamespace(testNamespace)
	u.SetGeneration(generation)
	u.Object["status"] = map[string]interface{}{
		"id": "/subscriptions/sub/nodePools/np",
		"properties": map[string]interface{}{
			"provisioningState": "Succeeded",
			"replicas":          replicas,
			"version":           map[string]interface{}{"id": "4.21.34"},
		},
		"conditions": []interface{}{map[string]interface{}{
			"type":               "Ready",
			"status":             string(ready),
			"reason":             "Succeeded",
			"observedGeneration": observedGeneration,
		}},
	}
	return u
}

func newMPTestEnv(t *testing.T, f mpFixture) *mpTestEnv {
	t.Helper()
	hcpName := f.hcpName
	if hcpName == "" {
		hcpName = testClusterName
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clusterv1.AddToScheme, infrav2exp.AddToScheme, cplane.AddToScheme, asoredhatopenshiftv2026.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace},
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{APIGroup: cplane.GroupVersion.Group, Kind: cplane.AROControlPlaneKind, Name: testControlPlaneName},
		},
	}
	machinePool := &clusterv1.MachinePool{
		ObjectMeta: metav1.ObjectMeta{Name: mpTestNodePoolName, Namespace: testNamespace, Labels: map[string]string{clusterv1.ClusterNameLabel: testClusterName}},
		Spec:       clusterv1.MachinePoolSpec{ClusterName: testClusterName, Replicas: ptr.To[int32](2)},
	}
	resources := f.nodePoolResources
	if resources == nil {
		nodePool := nodePoolObject(f.nodePoolAzureName)
		if f.autoscaling {
			nodePool["spec"].(map[string]interface{})["properties"] = map[string]interface{}{"autoScaling": map[string]interface{}{"min": int64(1), "max": int64(5)}}
		}
		resources = []runtime.RawExtension{rawResource(nodePool)}
	}
	aroMachinePool := &infrav2exp.AROMachinePool{
		ObjectMeta: metav1.ObjectMeta{Name: mpTestNodePoolName, Namespace: testNamespace},
		Spec:       infrav2exp.AROMachinePoolSpec{Resources: resources},
		Status:     infrav2exp.AROMachinePoolStatus{Resources: f.resourceStatuses},
	}
	hcpCluster := map[string]interface{}{
		"apiVersion": aroHCPAPIVersion,
		"kind":       scope.HcpClusterKindName,
		"metadata":   map[string]interface{}{"name": hcpName},
		"spec":       map[string]interface{}{"azureName": hcpName},
	}
	controlPlane := &cplane.AROControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: testControlPlaneName, Namespace: testNamespace},
		Spec:       cplane.AROControlPlaneSpec{Resources: []runtime.RawExtension{rawResource(hcpCluster)}},
	}
	hcpReady := metav1.ConditionTrue
	if f.controlPlaneNotReady {
		hcpReady = metav1.ConditionFalse
	}
	conditions.Set(controlPlane, metav1.Condition{Type: cplane.HcpClusterReadyCondition, Status: hcpReady, Reason: "Test"})

	objects := []client.Object{cluster, machinePool, aroMachinePool, controlPlane}
	if f.liveNodePool != nil {
		objects = append(objects, f.liveNodePool)
	}
	if f.hcpBaseDomainPrefix != "" {
		live := &unstructured.Unstructured{Object: hcpCluster}
		live.SetNamespace(testNamespace)
		live.Object["status"] = map[string]interface{}{"properties": map[string]interface{}{"dns": map[string]interface{}{"baseDomainPrefix": f.hcpBaseDomainPrefix}}}
		objects = append(objects, live)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
	if f.interceptGet != nil {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{Get: f.interceptGet})
	}
	c := builder.Build()

	workloadScheme := runtime.NewScheme()
	if err := corev1.AddToScheme(workloadScheme); err != nil {
		t.Fatal(err)
	}
	workloadObjects := make([]client.Object, 0, len(f.nodes))
	for i := range f.nodes {
		workloadObjects = append(workloadObjects, &f.nodes[i])
	}
	workloadClient := fake.NewClientBuilder().WithScheme(workloadScheme).WithObjects(workloadObjects...).Build()

	mpScope, err := scope.NewAROMachinePoolScope(scope.AROMachinePoolScopeParams{Client: c, Cluster: cluster, MachinePool: machinePool, AROMachinePool: aroMachinePool})
	if err != nil {
		t.Fatal(err)
	}
	mock := &mockResourceReconciler{}
	svc := newAROMachinePoolService(mpScope, &FakeClusterTracker{getClientFunc: func(context.Context, types.NamespacedName) (client.Client, error) {
		return workloadClient, nil
	}})
	svc.newResourceReconciler = func(_ *infrav2exp.AROMachinePool, resources []*unstructured.Unstructured) resourceReconciler {
		mock.resources = resources
		return mock
	}
	return &mpTestEnv{client: c, scope: mpScope, controlPlane: controlPlane, mock: mock, service: svc}
}

func node(name, nodePoolLabel, providerID string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{scope.HypershiftNodePoolLabelKey: nodePoolLabel}},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
	}
}

func TestAROMachinePoolService_ValidatedNodePool(t *testing.T) {
	vnet := rawResource(map[string]interface{}{"apiVersion": "network.azure.com/v1api20201101", "kind": "VirtualNetwork", "metadata": map[string]interface{}{"name": "vnet"}})
	otherNamespace := nodePoolObject("")
	otherNamespace["metadata"].(map[string]interface{})["namespace"] = "other"

	tests := []struct {
		name      string
		resources []runtime.RawExtension
		wantErr   string
	}{
		{name: "companion resource", resources: []runtime.RawExtension{rawResource(nodePoolObject("")), vnet}, wantErr: "exactly one"},
		{name: "other kind only", resources: []runtime.RawExtension{vnet}, wantErr: "spec.resources[0] is a VirtualNetwork.network.azure.com"},
		{name: "node pool in another namespace", resources: []runtime.RawExtension{rawResource(otherNamespace)}, wantErr: `must be in namespace "default", not "other"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, mpFixture{nodePoolResources: tc.resources})

			for name, run := range map[string]func() error{
				"Reconcile": func() error { return env.service.Reconcile(t.Context(), env.controlPlane) },
				"Pause":     func() error { return env.service.Pause(t.Context()) },
			} {
				err := run()
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "%s: expected a terminal error, got %v", name, err)
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)), name)
			}
			g.Expect(env.mock.reconciled+env.mock.paused).To(BeZero(), "no resource may be written or paused")
			condition := conditions.Get(env.scope.InfraMachinePool, infrav2exp.AROMachinePoolReadyCondition)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Reason).To(Equal(invalidResourcesReason))
		})
	}
}

func TestAROMachinePoolService_WaitsForControlPlane(t *testing.T) {
	t.Run("a new node pool waits for the HcpOpenShiftCluster", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{controlPlaneNotReady: true})

		g.Expect(env.service.Reconcile(t.Context(), env.controlPlane)).To(Succeed())
		g.Expect(env.mock.reconciled).To(BeZero(), "the node pool must not be created before the HcpOpenShiftCluster is ready")
		g.Expect(env.scope.InfraMachinePool.Status.Ready).To(BeFalse())
		g.Expect(ptr.Deref(env.scope.InfraMachinePool.Status.Initialization.Provisioned, true)).To(BeFalse())
		g.Expect(conditions.Get(env.scope.InfraMachinePool, infrav2exp.AROMachinePoolReadyCondition).Reason).To(Equal(waitingForControlPlaneReason))
	})

	t.Run("an existing node pool keeps being reconciled", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{controlPlaneNotReady: true, liveNodePool: liveNodePool(1, 1, metav1.ConditionTrue, 2)})

		g.Expect(env.service.Reconcile(t.Context(), env.controlPlane)).To(Succeed())
		g.Expect(env.mock.reconciled).To(Equal(1))
		g.Expect(env.scope.InfraMachinePool.Status.Ready).To(BeTrue())
	})
}

func TestAROMachinePoolService_NodePoolOwner(t *testing.T) {
	g := NewWithT(t)
	// The HcpOpenShiftCluster has a different name than the CAPI Cluster.
	env := newMPTestEnv(t, mpFixture{hcpName: "my-hcp"})

	g.Expect(env.service.Reconcile(t.Context(), env.controlPlane)).To(Succeed())
	g.Expect(env.mock.resources).To(HaveLen(1))
	owner, _, _ := unstructured.NestedString(env.mock.resources[0].Object, "spec", "owner", "name")
	g.Expect(owner).To(Equal("my-hcp"))
}

func TestAROMachinePoolService_NoHcpOpenShiftCluster(t *testing.T) {
	g := NewWithT(t)
	env := newMPTestEnv(t, mpFixture{})
	env.controlPlane.Spec.Resources = nil

	err := env.service.Reconcile(t.Context(), env.controlPlane)
	g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
	g.Expect(err).To(MatchError(errNoHcpOpenShiftClusterInSpec))
}

func TestAROMachinePoolService_Readiness(t *testing.T) {
	tests := []struct {
		name             string
		liveNodePool     *unstructured.Unstructured
		resourceStatuses []infrav1.ResourceStatus
		wantReady        bool
		wantReason       string
		wantNodePool     metav1.ConditionStatus
	}{
		{
			name:         "ready node pool",
			liveNodePool: liveNodePool(2, 2, metav1.ConditionTrue, 3),
			wantReady:    true,
			wantReason:   scope.ProvisioningStateSucceeded,
			wantNodePool: metav1.ConditionTrue,
		},
		{
			name:         "missing node pool",
			wantReason:   nodePoolNotFoundReason,
			wantNodePool: metav1.ConditionFalse,
		},
		{
			name:         "Ready=True for a previous generation",
			liveNodePool: liveNodePool(3, 2, metav1.ConditionTrue, 3),
			wantReason:   staleConditionReason,
			wantNodePool: metav1.ConditionFalse,
		},
		{
			name:         "node pool not ready",
			liveNodePool: liveNodePool(2, 2, metav1.ConditionFalse, 3),
			wantReason:   "Succeeded",
			wantNodePool: metav1.ConditionFalse,
		},
		{
			name:             "another resource not ready",
			liveNodePool:     liveNodePool(2, 2, metav1.ConditionTrue, 3),
			resourceStatuses: []infrav1.ResourceStatus{{Ready: false}},
			wantReason:       waitingForResourcesReason,
			wantNodePool:     metav1.ConditionTrue,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, mpFixture{liveNodePool: tc.liveNodePool, resourceStatuses: tc.resourceStatuses})

			g.Expect(env.service.Reconcile(t.Context(), env.controlPlane)).To(Succeed())
			mp := env.scope.InfraMachinePool
			g.Expect(mp.Status.Ready).To(Equal(tc.wantReady))
			g.Expect(ptr.Deref(mp.Status.Initialization.Provisioned, false)).To(Equal(tc.wantReady))
			g.Expect(conditions.Get(mp, infrav2exp.AROMachinePoolReadyCondition).Reason).To(Equal(tc.wantReason))
			g.Expect(conditions.Get(mp, infrav2exp.NodePoolReadyCondition).Status).To(Equal(tc.wantNodePool))
			if tc.liveNodePool != nil {
				g.Expect(mp.Status.ID).To(Equal("/subscriptions/sub/nodePools/np"))
				g.Expect(mp.Status.Version).To(Equal("4.21.34"))
				g.Expect(mp.Status.ProvisioningState).To(Equal("Succeeded"))
				g.Expect(mp.Status.Replicas).To(Equal(int32(3)))
			}
		})
	}

	t.Run("Provisioned stays true when the node pool becomes not ready", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{liveNodePool: liveNodePool(3, 2, metav1.ConditionTrue, 3)})
		env.scope.InfraMachinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(true)}

		g.Expect(env.service.Reconcile(t.Context(), env.controlPlane)).To(Succeed())
		g.Expect(env.scope.InfraMachinePool.Status.Ready).To(BeFalse())
		g.Expect(env.scope.InfraMachinePool.Status.Initialization.Provisioned).To(Equal(ptr.To(true)))
	})
}

func TestAROMachinePoolService_ReadErrors(t *testing.T) {
	noMatch := func(_ context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == scope.HcpNodePoolKindName {
			return &meta.NoKindMatchError{GroupKind: u.GroupVersionKind().GroupKind()}
		}
		return c.Get(context.Background(), key, obj, opts...)
	}
	g := NewWithT(t)
	env := newMPTestEnv(t, mpFixture{interceptGet: noMatch})

	err := env.service.Reconcile(t.Context(), env.controlPlane)
	g.Expect(meta.IsNoMatchError(err)).To(BeTrue(), "a missing API must be an error, not a missing node pool: %v", err)
}

func TestAROMachinePoolService_ProviderIDs(t *testing.T) {
	const providerIDPrefix = "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/"
	tests := []struct {
		name          string
		fixture       mpFixture
		wantIDs       []string
		wantReplicas  int32
		wantMPReplica int32
	}{
		{
			name: "azureName defaults to the node pool name",
			fixture: mpFixture{nodes: []corev1.Node{
				node("b", testClusterName+"-"+mpTestNodePoolName, providerIDPrefix+"b"),
				node("a", testClusterName+"-"+mpTestNodePoolName, providerIDPrefix+"a"),
				node("other", testClusterName+"-other", providerIDPrefix+"other"),
				node("no-id", testClusterName+"-"+mpTestNodePoolName, ""),
			}},
			wantIDs:       []string{providerIDPrefix + "a", providerIDPrefix + "b"},
			wantReplicas:  2,
			wantMPReplica: 2,
		},
		{
			name: "azureName differs from the node pool name",
			fixture: mpFixture{nodePoolAzureName: "workerpool", nodes: []corev1.Node{
				node("a", testClusterName+"-workerpool", providerIDPrefix+"a"),
			}},
			wantIDs:       []string{providerIDPrefix + "a"},
			wantReplicas:  1,
			wantMPReplica: 2,
		},
		{
			name: "baseDomainPrefix differs from the HcpOpenShiftCluster name",
			fixture: mpFixture{hcpBaseDomainPrefix: "f4k6p2z2p0z9b3a", nodePoolAzureName: "workerpool", nodes: []corev1.Node{
				node("a", "f4k6p2z2p0z9b3a-workerpool", providerIDPrefix+"a"),
				node("b", testClusterName+"-workerpool", providerIDPrefix+"b"),
			}},
			wantIDs:       []string{providerIDPrefix + "a"},
			wantReplicas:  1,
			wantMPReplica: 2,
		},
		{
			name: "HcpOpenShiftCluster name differs from the CAPI Cluster name",
			fixture: mpFixture{hcpName: "my-hcp", nodes: []corev1.Node{
				node("a", "my-hcp-"+mpTestNodePoolName, providerIDPrefix+"a"),
				node("b", testClusterName+"-"+mpTestNodePoolName, providerIDPrefix+"b"),
			}},
			wantIDs:       []string{providerIDPrefix + "a"},
			wantReplicas:  1,
			wantMPReplica: 2,
		},
		{
			name: "ARO autoscaling makes the MachinePool replicas follow the nodes",
			fixture: mpFixture{autoscaling: true, nodes: []corev1.Node{
				node("a", testClusterName+"-"+mpTestNodePoolName, providerIDPrefix+"a"),
				node("b", testClusterName+"-"+mpTestNodePoolName, providerIDPrefix+"b"),
				node("c", testClusterName+"-"+mpTestNodePoolName, providerIDPrefix+"c"),
			}},
			wantIDs:       []string{providerIDPrefix + "a", providerIDPrefix + "b", providerIDPrefix + "c"},
			wantReplicas:  3,
			wantMPReplica: 3,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			tc.fixture.liveNodePool = liveNodePool(1, 1, metav1.ConditionTrue, 5)
			if tc.fixture.nodePoolAzureName != "" {
				g.Expect(unstructured.SetNestedField(tc.fixture.liveNodePool.Object, tc.fixture.nodePoolAzureName, "spec", "azureName")).To(Succeed())
			}
			env := newMPTestEnv(t, tc.fixture)

			g.Expect(env.service.Reconcile(t.Context(), env.controlPlane)).To(Succeed())
			g.Expect(env.scope.InfraMachinePool.Spec.ProviderIDList).To(Equal(tc.wantIDs))
			g.Expect(env.scope.InfraMachinePool.Status.Replicas).To(Equal(tc.wantReplicas))
			g.Expect(env.scope.MachinePool.Spec.Replicas).To(Equal(ptr.To(tc.wantMPReplica)))
		})
	}
}

func TestAROMachinePoolService_Delete(t *testing.T) {
	g := NewWithT(t)
	env := newMPTestEnv(t, mpFixture{})

	g.Expect(env.service.Delete(t.Context())).To(Succeed())
	g.Expect(env.mock.deleted).To(Equal(1))
	// The desired resources let the resource reconciler keep a skip reconcile policy the user set.
	g.Expect(env.mock.resources).To(HaveLen(1))
	g.Expect(env.mock.resources[0].GetKind()).To(Equal(scope.HcpNodePoolKindName))

	env.mock.deleteErr = errors.New("delete error")
	g.Expect(env.service.Delete(t.Context())).To(MatchError(ContainSubstring("delete error")))
}

func TestAROMachinePoolService_Pause(t *testing.T) {
	g := NewWithT(t)
	env := newMPTestEnv(t, mpFixture{})

	g.Expect(env.service.Pause(t.Context())).To(Succeed())
	g.Expect(env.mock.paused).To(Equal(1))
	g.Expect(env.mock.resources).To(HaveLen(1))
}
