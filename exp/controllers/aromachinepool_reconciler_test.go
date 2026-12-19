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
	"fmt"
	"strings"
	"testing"
	"time"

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
	// mpTestNodeLabel is the HyperShift NodePool label of the nodes of the test node pool:
	// <baseDomainPrefix>-<azureName>, which default to the HcpOpenShiftCluster and the node pool names.
	mpTestNodeLabel  = testClusterName + "-" + mpTestNodePoolName
	providerIDPrefix = "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/"
)

// mpFixture describes the objects of an AROMachinePool service test. The zero value is a MachinePool with two
// replicas, a ready control plane with an HcpOpenShiftCluster named after the cluster, a node pool that doesn't exist
// yet and no workload cluster nodes.
type mpFixture struct {
	// hcpName is the name of the HcpOpenShiftCluster in the AROControlPlane, testClusterName if empty.
	hcpName string
	// hcpBaseDomainPrefix is reported in the status of the live HcpOpenShiftCluster, if set.
	hcpBaseDomainPrefix string
	// controlPlaneNotReady leaves the HcpClusterReady condition of the AROControlPlane false.
	controlPlaneNotReady bool
	// controlPlaneStale makes the HcpClusterReady condition true for an earlier generation of the AROControlPlane.
	controlPlaneStale bool
	// nodePoolResources replaces the spec.resources of the AROMachinePool.
	nodePoolResources []runtime.RawExtension
	// nodePoolAzureName is the spec.azureName of the node pool.
	nodePoolAzureName string
	// liveNodePool is the node pool in the API server, if any.
	liveNodePool *unstructured.Unstructured
	// resourceStatuses are the AROMachinePool status.resources.
	resourceStatuses []infrav1.ResourceStatus
	// ready marks the AROMachinePool ready and provisioned with two provider IDs.
	ready bool
	// autoscaling enables ARO autoscaling in the node pool.
	autoscaling bool
	// replicas are the MachinePool replicas, 2 if nil.
	replicas *int32
	// replicaManager sets the replicas-managed-by annotation of the MachinePool.
	replicaManager string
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
	// trackerErr and listErr make the workload cluster unreachable or its nodes unlistable while set.
	trackerErr, listErr error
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

// aroCondition returns an ASO Ready condition.
func aroCondition(status metav1.ConditionStatus, observedGeneration int64, reason, severity, message string) map[string]interface{} {
	return map[string]interface{}{
		"type":               "Ready",
		"status":             string(status),
		"reason":             reason,
		"severity":           severity,
		"message":            message,
		"observedGeneration": observedGeneration,
	}
}

// liveNodePool returns a node pool as ASO reports it, with the Ready condition.
func liveNodePool(generation int64, ready map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: nodePoolObject("")}
	u.SetNamespace(testNamespace)
	u.SetGeneration(generation)
	u.Object["status"] = map[string]interface{}{
		"id": "/subscriptions/sub/nodePools/np",
		"properties": map[string]interface{}{
			"provisioningState": "Succeeded",
			"version":           map[string]interface{}{"id": "4.21.34"},
		},
		"conditions": []interface{}{ready},
	}
	return u
}

// readyNodePool returns a node pool that is ready for its current generation.
func readyNodePool() *unstructured.Unstructured {
	return liveNodePool(1, aroCondition(metav1.ConditionTrue, 1, "Succeeded", "", ""))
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
	replicas := f.replicas
	if replicas == nil {
		replicas = ptr.To[int32](2)
	}
	machinePool := &clusterv1.MachinePool{
		ObjectMeta: metav1.ObjectMeta{Name: mpTestNodePoolName, Namespace: testNamespace, Labels: map[string]string{clusterv1.ClusterNameLabel: testClusterName}},
		Spec:       clusterv1.MachinePoolSpec{ClusterName: testClusterName, Replicas: replicas},
	}
	if f.replicaManager != "" {
		machinePool.Annotations = map[string]string{clusterv1.ReplicasManagedByAnnotation: f.replicaManager}
	}
	resources := f.nodePoolResources
	if resources == nil {
		nodePool := nodePoolObject(f.nodePoolAzureName)
		if f.autoscaling {
			nodePool["spec"].(map[string]interface{})["properties"] = map[string]interface{}{"autoScaling": map[string]interface{}{"min": int64(0), "max": int64(5)}}
		}
		resources = []runtime.RawExtension{rawResource(nodePool)}
	}
	aroMachinePool := &infrav2exp.AROMachinePool{
		ObjectMeta: metav1.ObjectMeta{Name: mpTestNodePoolName, Namespace: testNamespace},
		Spec:       infrav2exp.AROMachinePoolSpec{Resources: resources},
		Status:     infrav2exp.AROMachinePoolStatus{Resources: f.resourceStatuses},
	}
	if f.ready {
		aroMachinePool.Spec.ProviderIDList = []string{providerIDPrefix + "old-a", providerIDPrefix + "old-b"}
		aroMachinePool.Status.Ready = true
		aroMachinePool.Status.Replicas = 2
		aroMachinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{Provisioned: ptr.To(true)}
		conditions.Set(aroMachinePool, metav1.Condition{Type: infrav2exp.AROMachinePoolReadyCondition, Status: metav1.ConditionTrue, Reason: scope.ProvisioningStateSucceeded})
	}
	hcpCluster := map[string]interface{}{
		"apiVersion": aroHCPAPIVersion,
		"kind":       scope.HcpClusterKindName,
		"metadata":   map[string]interface{}{"name": hcpName},
		"spec":       map[string]interface{}{"azureName": hcpName},
	}
	controlPlane := &cplane.AROControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: testControlPlaneName, Namespace: testNamespace, Generation: 2},
		Spec:       cplane.AROControlPlaneSpec{Resources: []runtime.RawExtension{rawResource(hcpCluster)}},
	}
	hcpReady := metav1.Condition{Type: cplane.HcpClusterReadyCondition, Status: metav1.ConditionTrue, Reason: "Test", ObservedGeneration: 2}
	if f.controlPlaneNotReady {
		hcpReady.Status = metav1.ConditionFalse
	}
	if f.controlPlaneStale {
		hcpReady.ObservedGeneration = 1
	}
	// Not conditions.Set, which sets the observed generation to the current one.
	hcpReady.LastTransitionTime = metav1.Now()
	controlPlane.Status.Conditions = []metav1.Condition{hcpReady}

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
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&infrav2exp.AROMachinePool{})
	if f.interceptGet != nil {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{Get: f.interceptGet})
	}
	c := builder.Build()

	env := &mpTestEnv{client: c, controlPlane: controlPlane, mock: &mockResourceReconciler{}}
	workloadScheme := runtime.NewScheme()
	if err := corev1.AddToScheme(workloadScheme); err != nil {
		t.Fatal(err)
	}
	workloadObjects := make([]client.Object, 0, len(f.nodes))
	for i := range f.nodes {
		workloadObjects = append(workloadObjects, &f.nodes[i])
	}
	workloadClient := fake.NewClientBuilder().WithScheme(workloadScheme).WithObjects(workloadObjects...).
		WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if env.listErr != nil {
				return env.listErr
			}
			return c.List(ctx, list, opts...)
		}}).Build()

	mpScope, err := scope.NewAROMachinePoolScope(scope.AROMachinePoolScopeParams{Client: c, Cluster: cluster, MachinePool: machinePool, AROMachinePool: aroMachinePool})
	if err != nil {
		t.Fatal(err)
	}
	env.scope = mpScope
	env.service = newAROMachinePoolService(mpScope, &FakeClusterTracker{getClientFunc: func(context.Context, types.NamespacedName) (client.Client, error) {
		if env.trackerErr != nil {
			return nil, env.trackerErr
		}
		return workloadClient, nil
	}})
	env.service.newResourceReconciler = func(_ *infrav2exp.AROMachinePool, resources []*unstructured.Unstructured) resourceReconciler {
		env.mock.resources = resources
		return env.mock
	}
	return env
}

// reconcile runs the service Reconcile.
func (env *mpTestEnv) reconcile(t *testing.T) (time.Duration, error) {
	t.Helper()
	return env.service.Reconcile(t.Context(), env.controlPlane)
}

// persisted patches the AROMachinePool and its MachinePool like the controller does, and returns them as persisted.
func (env *mpTestEnv) persisted(t *testing.T) (*infrav2exp.AROMachinePool, *clusterv1.MachinePool) {
	t.Helper()
	if err := env.scope.PatchObject(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := env.scope.PatchCAPIMachinePoolObject(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: testNamespace, Name: mpTestNodePoolName}
	aroMachinePool := &infrav2exp.AROMachinePool{}
	machinePool := &clusterv1.MachinePool{}
	if err := env.client.Get(t.Context(), key, aroMachinePool); err != nil {
		t.Fatal(err)
	}
	if err := env.client.Get(t.Context(), key, machinePool); err != nil {
		t.Fatal(err)
	}
	return aroMachinePool, machinePool
}

func node(name, nodePoolLabel, providerID string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{scope.HypershiftNodePoolLabelKey: nodePoolLabel}},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
	}
}

// poolNodes returns count nodes of the test node pool with provider IDs.
func poolNodes(count int) []corev1.Node {
	nodes := make([]corev1.Node, 0, count)
	for i := range count {
		name := fmt.Sprintf("node-%d", i)
		nodes = append(nodes, node(name, mpTestNodeLabel, providerIDPrefix+name))
	}
	return nodes
}

func providerIDs(names ...string) []string {
	ids := make([]string, 0, len(names))
	for _, name := range names {
		ids = append(ids, providerIDPrefix+name)
	}
	return ids
}

// expectMPReady asserts the AROMachinePoolReady condition.
func expectMPReady(g *WithT, mp *infrav2exp.AROMachinePool, status metav1.ConditionStatus, reason string) {
	condition := conditions.Get(mp, infrav2exp.AROMachinePoolReadyCondition)
	g.Expect(condition).NotTo(BeNil())
	g.Expect(condition.Status).To(Equal(status))
	g.Expect(condition.Reason).To(Equal(reason))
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
				"Reconcile": func() error { _, err := env.reconcile(t); return err },
				"Pause":     func() error { return env.service.Pause(t.Context()) },
			} {
				err := run()
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "%s: expected a terminal error, got %v", name, err)
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)), name)
			}
			g.Expect(env.mock.reconciled+env.mock.paused).To(BeZero(), "no resource may be written or paused")
			expectMPReady(g, env.scope.InfraMachinePool, metav1.ConditionFalse, invalidResourcesReason)
		})
	}
}

func TestAROMachinePoolService_WaitsForControlPlane(t *testing.T) {
	for name, f := range map[string]mpFixture{
		"HcpOpenShiftCluster not ready":                     {controlPlaneNotReady: true},
		"HcpOpenShiftCluster ready for an older generation": {controlPlaneStale: true},
	} {
		t.Run("a new node pool waits: "+name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, f)

			requeueAfter, err := env.reconcile(t)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(requeueAfter).To(BeZero(), "the AROControlPlane watch reports the HcpOpenShiftCluster")
			g.Expect(env.mock.reconciled).To(BeZero(), "the node pool must not be created before the HcpOpenShiftCluster is ready")
			mp := env.scope.InfraMachinePool
			g.Expect(mp.Status.Ready).To(BeFalse())
			g.Expect(ptr.Deref(mp.Status.Initialization.Provisioned, true)).To(BeFalse())
			expectMPReady(g, mp, metav1.ConditionFalse, waitingForControlPlaneReason)
		})

		f.liveNodePool = readyNodePool()
		f.nodes = poolNodes(2)
		t.Run("an existing node pool keeps being reconciled: "+name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, f)

			_, err := env.reconcile(t)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(env.mock.reconciled).To(Equal(1))
			g.Expect(env.scope.InfraMachinePool.Status.Ready).To(BeTrue())
		})
	}
}

func TestAROMachinePoolService_NodePoolOwner(t *testing.T) {
	g := NewWithT(t)
	// The HcpOpenShiftCluster has a different name than the CAPI Cluster.
	env := newMPTestEnv(t, mpFixture{hcpName: "my-hcp"})

	_, err := env.reconcile(t)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(env.mock.resources).To(HaveLen(1))
	owner, _, _ := unstructured.NestedString(env.mock.resources[0].Object, "spec", "owner", "name")
	g.Expect(owner).To(Equal("my-hcp"))
}

func TestAROMachinePoolService_ResourceTags(t *testing.T) {
	g := NewWithT(t)
	// The HcpOpenShiftCluster has a different name than the CAPI Cluster, and the AROMachinePool, its MachinePool,
	// the Cluster and the AROControlPlane are created at different times.
	nodePool := nodePoolObject("")
	nodePool["spec"].(map[string]interface{})["tags"] = map[string]interface{}{"team": "sre"}
	env := newMPTestEnv(t, mpFixture{hcpName: "my-hcp", nodePoolResources: []runtime.RawExtension{rawResource(nodePool)}})
	createdAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	env.scope.InfraMachinePool.CreationTimestamp = metav1.NewTime(createdAt)
	env.scope.MachinePool.CreationTimestamp = metav1.NewTime(createdAt.Add(-time.Hour))
	env.scope.Cluster.CreationTimestamp = metav1.NewTime(createdAt.Add(-2 * time.Hour))
	env.controlPlane.CreationTimestamp = metav1.NewTime(createdAt.Add(-3 * time.Hour))

	for i := range 2 {
		_, err := env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(env.mock.resources).To(HaveLen(1))
		tags, _, err := unstructured.NestedStringMap(env.mock.resources[0].Object, "spec", "tags")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(tags).To(Equal(map[string]string{
			"team":                                 "sre",
			infrav1.ClusterTagKey(testClusterName): string(infrav1.ResourceLifecycleOwned),
			"createdBy":                            "cluster-api-provider-azure",
			"createdAt":                            "2026-07-30T12:00:00Z",
		}), "reconciliation %d", i+1)
	}
}

func TestAROMachinePoolService_TerminalSpecErrors(t *testing.T) {
	t.Run("malformed node pool tags", func(t *testing.T) {
		g := NewWithT(t)
		nodePool := nodePoolObject("")
		nodePool["spec"] = map[string]interface{}{
			"tags":       map[string]interface{}{"count": int64(123)},
			"properties": map[string]interface{}{"autoScaling": map[string]interface{}{"min": int64(1), "max": int64(3)}},
		}
		env := newMPTestEnv(t, mpFixture{ready: true, nodePoolResources: []runtime.RawExtension{rawResource(nodePool)}, liveNodePool: readyNodePool()})

		_, err := env.reconcile(t)
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
		g.Expect(env.mock.reconciled).To(BeZero())
		aroMachinePool, machinePool := env.persisted(t)
		expectMPReady(g, aroMachinePool, metav1.ConditionFalse, invalidResourcesReason)
		g.Expect(machinePool.Annotations).NotTo(HaveKey(clusterv1.ReplicasManagedByAnnotation), "a rejected node pool must not claim the MachinePool replicas")
	})

	t.Run("incompatible node pool owner", func(t *testing.T) {
		g := NewWithT(t)
		nodePool := nodePoolObject("")
		nodePool["spec"] = map[string]interface{}{
			"owner":      map[string]interface{}{"name": "other"},
			"properties": map[string]interface{}{"autoScaling": map[string]interface{}{"min": int64(1), "max": int64(3)}},
		}
		env := newMPTestEnv(t, mpFixture{ready: true, nodePoolResources: []runtime.RawExtension{rawResource(nodePool)}, liveNodePool: readyNodePool()})

		_, err := env.reconcile(t)
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
		g.Expect(env.mock.reconciled).To(BeZero())
		aroMachinePool, machinePool := env.persisted(t)
		g.Expect(aroMachinePool.Status.Ready).To(BeFalse())
		expectMPReady(g, aroMachinePool, metav1.ConditionFalse, invalidResourcesReason)
		g.Expect(machinePool.Annotations).NotTo(HaveKey(clusterv1.ReplicasManagedByAnnotation), "a rejected node pool must not claim the MachinePool replicas")
	})

	t.Run("no HcpOpenShiftCluster in the AROControlPlane", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{ready: true})
		env.controlPlane.Spec.Resources = nil

		_, err := env.reconcile(t)
		g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
		g.Expect(err).To(MatchError(errNoHcpOpenShiftClusterInSpec))
		aroMachinePool, _ := env.persisted(t)
		g.Expect(aroMachinePool.Status.Ready).To(BeFalse())
		g.Expect(aroMachinePool.Status.Initialization.Provisioned).To(Equal(ptr.To(true)), "Provisioned is never reset")
		expectMPReady(g, aroMachinePool, metav1.ConditionFalse, invalidControlPlaneReason)
	})
}

func TestAROMachinePoolService_Readiness(t *testing.T) {
	tests := []struct {
		name             string
		liveNodePool     *unstructured.Unstructured
		resourceStatuses []infrav1.ResourceStatus
		wantReady        bool
		wantRequeue      time.Duration
		wantReason       string
		wantNodePool     metav1.ConditionStatus
		wantNodePoolMsg  string
	}{
		{
			name:         "ready node pool",
			liveNodePool: readyNodePool(),
			wantReady:    true,
			wantRequeue:  aroMachinePoolResyncInterval,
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
			liveNodePool: liveNodePool(3, aroCondition(metav1.ConditionTrue, 2, "Succeeded", "", "")),
			wantReason:   staleConditionReason,
			wantNodePool: metav1.ConditionFalse,
		},
		{
			name:            "node pool failed",
			liveNodePool:    liveNodePool(1, aroCondition(metav1.ConditionFalse, 1, "BadRequest", "Error", "Invalid VM size Standard_X")),
			wantReason:      "BadRequest",
			wantNodePool:    metav1.ConditionFalse,
			wantNodePoolMsg: "[Error] Invalid VM size Standard_X",
		},
		{
			name:            "node pool provisioning with a warning",
			liveNodePool:    liveNodePool(1, aroCondition(metav1.ConditionFalse, 1, "Reconciling", "Warning", "The resource is being provisioned")),
			wantReason:      "Reconciling",
			wantNodePool:    metav1.ConditionFalse,
			wantNodePoolMsg: "[Warning] The resource is being provisioned",
		},
		{
			name:             "another resource not ready",
			liveNodePool:     readyNodePool(),
			resourceStatuses: []infrav1.ResourceStatus{{Ready: false}},
			wantReason:       waitingForResourcesReason,
			wantNodePool:     metav1.ConditionTrue,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, mpFixture{liveNodePool: tc.liveNodePool, resourceStatuses: tc.resourceStatuses, nodes: poolNodes(2)})

			requeueAfter, err := env.reconcile(t)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(requeueAfter).To(Equal(tc.wantRequeue))
			mp := env.scope.InfraMachinePool
			g.Expect(mp.Status.Ready).To(Equal(tc.wantReady))
			g.Expect(ptr.Deref(mp.Status.Initialization.Provisioned, false)).To(Equal(tc.wantReady))
			expectMPReady(g, mp, map[bool]metav1.ConditionStatus{true: metav1.ConditionTrue, false: metav1.ConditionFalse}[tc.wantReady], tc.wantReason)
			g.Expect(conditions.Get(mp, infrav2exp.NodePoolReadyCondition).Status).To(Equal(tc.wantNodePool))
			if tc.wantNodePoolMsg != "" {
				g.Expect(conditions.Get(mp, infrav2exp.NodePoolReadyCondition).Message).To(Equal(tc.wantNodePoolMsg))
				g.Expect(conditions.Get(mp, infrav2exp.AROMachinePoolReadyCondition).Message).To(Equal(tc.wantNodePoolMsg))
			}
			if tc.liveNodePool != nil {
				g.Expect(mp.Status.ID).To(Equal("/subscriptions/sub/nodePools/np"))
				g.Expect(mp.Status.Version).To(Equal("4.21.34"))
				g.Expect(mp.Status.ProvisioningState).To(Equal("Succeeded"))
			}
			if !tc.wantReady {
				g.Expect(mp.Spec.ProviderIDList).To(BeEmpty(), "the nodes are observed only once the node pool is ready")
			}
		})
	}

	t.Run("Provisioned stays true when the node pool becomes not ready", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{ready: true, liveNodePool: liveNodePool(3, aroCondition(metav1.ConditionTrue, 2, "Succeeded", "", ""))})

		_, err := env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(env.scope.InfraMachinePool.Status.Ready).To(BeFalse())
		g.Expect(env.scope.InfraMachinePool.Status.Initialization.Provisioned).To(Equal(ptr.To(true)))
	})

	t.Run("Provisioned is initialized when unset", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{})
		env.scope.InfraMachinePool.Status.Initialization = &infrav2exp.AROMachinePoolInitializationStatus{}

		_, err := env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(env.scope.InfraMachinePool.Status.Initialization.Provisioned).To(Equal(ptr.To(false)))
	})
}

func TestAROMachinePoolService_ReadErrors(t *testing.T) {
	errBoom := errors.New("boom")
	failGet := func(match func(client.Object) bool, err error) func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if match(obj) {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		}
	}
	isNodePool := func(obj client.Object) bool {
		u, ok := obj.(*unstructured.Unstructured)
		return ok && u.GetKind() == scope.HcpNodePoolKindName
	}

	tests := []struct {
		name    string
		fixture mpFixture
		check   func(g *WithT, err error)
	}{
		{
			name:    "a missing node pool API is an error, not a missing node pool",
			fixture: mpFixture{interceptGet: failGet(isNodePool, &meta.NoKindMatchError{GroupKind: asoredhatopenshiftv2026.GroupVersion.WithKind(scope.HcpNodePoolKindName).GroupKind()})},
			check: func(g *WithT, err error) {
				g.Expect(meta.IsNoMatchError(err)).To(BeTrue(), "got %v", err)
			},
		},
		{
			name: "checking whether the node pool exists",
			fixture: mpFixture{controlPlaneNotReady: true, interceptGet: failGet(func(obj client.Object) bool {
				_, ok := obj.(*metav1.PartialObjectMetadata)
				return ok
			}, errBoom)},
			check: func(g *WithT, err error) {
				g.Expect(err).To(MatchError(errBoom))
			},
		},
		{
			name: "reading the baseDomainPrefix of the HcpOpenShiftCluster",
			fixture: mpFixture{liveNodePool: readyNodePool(), interceptGet: failGet(func(obj client.Object) bool {
				u, ok := obj.(*unstructured.Unstructured)
				return ok && u.GetKind() == scope.HcpClusterKindName
			}, errBoom)},
			check: func(g *WithT, err error) {
				g.Expect(err).To(MatchError(errBoom))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, tc.fixture)

			_, err := env.reconcile(t)
			tc.check(g, err)
			g.Expect(env.scope.InfraMachinePool.Status.Ready).To(BeFalse())
		})
	}
}

func TestAROMachinePoolService_WorkloadClusterErrors(t *testing.T) {
	for name, fail := range map[string]func(*mpTestEnv){
		"workload cluster unreachable": func(env *mpTestEnv) { env.trackerErr = errors.New("cluster cache not ready") },
		"nodes can't be listed":        func(env *mpTestEnv) { env.listErr = errors.New("forbidden") },
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			env := newMPTestEnv(t, mpFixture{liveNodePool: readyNodePool(), nodes: poolNodes(2)})
			fail(env)

			_, err := env.reconcile(t)
			g.Expect(err).To(HaveOccurred(), "a ready node pool whose nodes can't be read must be retried")
			mp := env.scope.InfraMachinePool
			g.Expect(mp.Status.Ready).To(BeFalse())
			g.Expect(ptr.Deref(mp.Status.Initialization, infrav2exp.AROMachinePoolInitializationStatus{}).Provisioned).NotTo(Equal(ptr.To(true)))
			g.Expect(mp.Spec.ProviderIDList).To(BeEmpty())

			// The workload cluster recovers.
			env.trackerErr, env.listErr = nil, nil
			requeueAfter, err := env.reconcile(t)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(requeueAfter).To(Equal(aroMachinePoolResyncInterval))
			g.Expect(mp.Status.Ready).To(BeTrue())
			g.Expect(mp.Spec.ProviderIDList).To(Equal(providerIDs("node-0", "node-1")))
		})
	}
}

func TestAROMachinePoolService_ProviderIDs(t *testing.T) {
	longHcpName := "h" + strings.Repeat("x", 50)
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
				node("b", mpTestNodeLabel, providerIDPrefix+"b"),
				node("a", mpTestNodeLabel, providerIDPrefix+"a"),
				node("other", testClusterName+"-other", providerIDPrefix+"other"),
			}},
			wantIDs:       providerIDs("a", "b"),
			wantReplicas:  2,
			wantMPReplica: 2,
		},
		{
			name: "azureName differs from the node pool name",
			fixture: mpFixture{nodePoolAzureName: "workerpool", nodes: []corev1.Node{
				node("a", testClusterName+"-workerpool", providerIDPrefix+"a"),
				node("b", testClusterName+"-workerpool", providerIDPrefix+"b"),
			}},
			wantIDs:       providerIDs("a", "b"),
			wantReplicas:  2,
			wantMPReplica: 2,
		},
		{
			name: "baseDomainPrefix differs from the HcpOpenShiftCluster name",
			fixture: mpFixture{hcpBaseDomainPrefix: "f4k6p2z2p0z9b3a", nodePoolAzureName: "workerpool", nodes: []corev1.Node{
				node("a", "f4k6p2z2p0z9b3a-workerpool", providerIDPrefix+"a"),
				node("b", "f4k6p2z2p0z9b3a-workerpool", providerIDPrefix+"b"),
				node("c", testClusterName+"-workerpool", providerIDPrefix+"c"),
			}},
			wantIDs:       providerIDs("a", "b"),
			wantReplicas:  2,
			wantMPReplica: 2,
		},
		{
			name: "HcpOpenShiftCluster name differs from the CAPI Cluster name",
			fixture: mpFixture{hcpName: "my-hcp", nodes: []corev1.Node{
				node("a", "my-hcp-"+mpTestNodePoolName, providerIDPrefix+"a"),
				node("b", "my-hcp-"+mpTestNodePoolName, providerIDPrefix+"b"),
				node("c", mpTestNodeLabel, providerIDPrefix+"c"),
			}},
			wantIDs:       providerIDs("a", "b"),
			wantReplicas:  2,
			wantMPReplica: 2,
		},
		{
			name: "HyperShift NodePool name longer than a label value is truncated",
			fixture: mpFixture{hcpName: longHcpName, nodes: []corev1.Node{
				node("a", (longHcpName + "-" + mpTestNodePoolName)[:63], providerIDPrefix+"a"),
				node("b", (longHcpName + "-" + mpTestNodePoolName)[:63], providerIDPrefix+"b"),
			}},
			wantIDs:       providerIDs("a", "b"),
			wantReplicas:  2,
			wantMPReplica: 2,
		},
		{
			name:          "ARO autoscaling makes the MachinePool replicas follow the nodes",
			fixture:       mpFixture{autoscaling: true, nodes: poolNodes(3)},
			wantIDs:       providerIDs("node-0", "node-1", "node-2"),
			wantReplicas:  3,
			wantMPReplica: 3,
		},
		{
			name:          "ARO autoscaling scales to zero",
			fixture:       mpFixture{autoscaling: true, ready: true},
			wantIDs:       []string{},
			wantReplicas:  0,
			wantMPReplica: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			tc.fixture.liveNodePool = readyNodePool()
			if tc.fixture.nodePoolAzureName != "" {
				g.Expect(unstructured.SetNestedField(tc.fixture.liveNodePool.Object, tc.fixture.nodePoolAzureName, "spec", "azureName")).To(Succeed())
			}
			env := newMPTestEnv(t, tc.fixture)

			requeueAfter, err := env.reconcile(t)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(requeueAfter).To(Equal(aroMachinePoolResyncInterval), "a ready machine pool observes its nodes periodically")
			mp := env.scope.InfraMachinePool
			g.Expect(mp.Status.Ready).To(BeTrue())
			g.Expect(mp.Spec.ProviderIDList).To(Equal(tc.wantIDs))
			g.Expect(mp.Status.Replicas).To(Equal(tc.wantReplicas))
			g.Expect(env.scope.MachinePool.Spec.Replicas).To(Equal(ptr.To(tc.wantMPReplica)))
		})
	}
}

func TestAROMachinePoolService_IncompleteNodes(t *testing.T) {
	t.Run("a node without a provider ID is pending, not missing", func(t *testing.T) {
		g := NewWithT(t)
		nodes := []corev1.Node{node("a", mpTestNodeLabel, providerIDPrefix+"a"), node("b", mpTestNodeLabel, "")}
		env := newMPTestEnv(t, mpFixture{ready: true, autoscaling: true, liveNodePool: readyNodePool(), nodes: nodes})

		requeueAfter, err := env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeueAfter).To(Equal(aroMachinePoolNodesRequeueAfter))
		mp := env.scope.InfraMachinePool
		g.Expect(mp.Status.Ready).To(BeFalse())
		expectMPReady(g, mp, metav1.ConditionFalse, waitingForNodesReason)
		g.Expect(mp.Spec.ProviderIDList).To(Equal(providerIDs("old-a", "old-b")), "a partial observation must not change the provider IDs")
		g.Expect(mp.Status.Replicas).To(Equal(int32(2)))
		g.Expect(env.scope.MachinePool.Spec.Replicas).To(Equal(ptr.To[int32](2)), "a partial observation must not scale the MachinePool")

		// The provider ID arrives.
		workloadClient, err := env.service.tracker.GetClient(t.Context(), types.NamespacedName{})
		g.Expect(err).NotTo(HaveOccurred())
		pending := &corev1.Node{}
		g.Expect(workloadClient.Get(t.Context(), client.ObjectKey{Name: "b"}, pending)).To(Succeed())
		pending.Spec.ProviderID = providerIDPrefix + "b"
		g.Expect(workloadClient.Update(t.Context(), pending)).To(Succeed())

		requeueAfter, err = env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeueAfter).To(Equal(aroMachinePoolResyncInterval))
		g.Expect(mp.Status.Ready).To(BeTrue())
		g.Expect(mp.Spec.ProviderIDList).To(Equal(providerIDs("a", "b")))
	})

	t.Run("a fixed-size node pool waits for its nodes", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{replicas: ptr.To[int32](3), liveNodePool: readyNodePool(), nodes: poolNodes(2)})

		requeueAfter, err := env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeueAfter).To(Equal(aroMachinePoolNodesRequeueAfter))
		mp := env.scope.InfraMachinePool
		g.Expect(mp.Status.Ready).To(BeFalse())
		expectMPReady(g, mp, metav1.ConditionFalse, waitingForNodesReason)
		g.Expect(mp.Spec.ProviderIDList).To(Equal(providerIDs("node-0", "node-1")), "the nodes that exist are complete")
		g.Expect(mp.Status.Replicas).To(Equal(int32(2)))
		g.Expect(env.scope.MachinePool.Spec.Replicas).To(Equal(ptr.To[int32](3)))
	})

	t.Run("another replica manager keeps its replicas", func(t *testing.T) {
		g := NewWithT(t)
		env := newMPTestEnv(t, mpFixture{replicas: ptr.To[int32](3), replicaManager: "cluster-autoscaler", liveNodePool: readyNodePool(), nodes: poolNodes(2)})

		_, err := env.reconcile(t)
		g.Expect(err).NotTo(HaveOccurred())
		_, machinePool := env.persisted(t)
		g.Expect(machinePool.Annotations).To(HaveKeyWithValue(clusterv1.ReplicasManagedByAnnotation, "cluster-autoscaler"))
		g.Expect(machinePool.Spec.Replicas).To(Equal(ptr.To[int32](3)), "the observed nodes must not undo a scale-out of another replica manager")
	})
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
	g.Expect(env.mock.resources[0].GetName()).To(Equal(mpTestNodePoolName))
}
