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

package scope

import (
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

func TestNewAROMachinePoolScope(t *testing.T) {
	machinePool := &clusterv1.MachinePool{ObjectMeta: metav1.ObjectMeta{Name: "mp", Namespace: "default"}}
	aroMachinePool := &infrav2exp.AROMachinePool{ObjectMeta: metav1.ObjectMeta{Name: "mp", Namespace: "default"}}

	tests := []struct {
		name    string
		params  AROMachinePoolScopeParams
		wantErr string
	}{
		{
			name:   "valid",
			params: AROMachinePoolScopeParams{Client: fake.NewClientBuilder().Build(), MachinePool: machinePool, AROMachinePool: aroMachinePool},
		},
		{
			name:    "nil AROMachinePool",
			params:  AROMachinePoolScopeParams{Client: fake.NewClientBuilder().Build(), MachinePool: machinePool},
			wantErr: "nil AROMachinePool",
		},
		{
			name:   "nil MachinePool",
			params: AROMachinePoolScopeParams{Client: fake.NewClientBuilder().Build(), AROMachinePool: aroMachinePool},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			s, err := NewAROMachinePoolScope(tc.params)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(s.InfraMachinePool).To(Equal(aroMachinePool))
			g.Expect(s.MachinePool).To(Equal(tc.params.MachinePool))
			// Without a MachinePool, there is nothing to patch.
			if tc.params.MachinePool == nil {
				g.Expect(s.PatchCAPIMachinePoolObject(t.Context())).To(Succeed())
			}
		})
	}
}

func TestAROMachinePoolScope_Patch(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(infrav2exp.AddToScheme(scheme)).To(Succeed())

	machinePool := &clusterv1.MachinePool{ObjectMeta: metav1.ObjectMeta{Name: "mp", Namespace: "default"}}
	aroMachinePool := &infrav2exp.AROMachinePool{ObjectMeta: metav1.ObjectMeta{Name: "mp", Namespace: "default"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machinePool, aroMachinePool).WithStatusSubresource(aroMachinePool).Build()

	s, err := NewAROMachinePoolScope(AROMachinePoolScopeParams{Client: c, MachinePool: machinePool, AROMachinePool: aroMachinePool})
	g.Expect(err).NotTo(HaveOccurred())

	s.InfraMachinePool.Spec.ProviderIDList = []string{"azure:///vm1"}
	s.InfraMachinePool.Status.Ready = true
	conditions.Set(s.InfraMachinePool, metav1.Condition{Type: infrav2exp.AROMachinePoolReadyCondition, Status: metav1.ConditionTrue, Reason: "Test"})
	conditions.Set(s.InfraMachinePool, metav1.Condition{Type: infrav2exp.NodePoolReadyCondition, Status: metav1.ConditionTrue, Reason: "Test"})
	s.MachinePool.Spec.Replicas = ptr.To[int32](3)
	g.Expect(s.PatchObject(t.Context())).To(Succeed())
	g.Expect(s.PatchCAPIMachinePoolObject(t.Context())).To(Succeed())

	key := client.ObjectKey{Namespace: "default", Name: "mp"}
	gotARO := &infrav2exp.AROMachinePool{}
	g.Expect(c.Get(t.Context(), key, gotARO)).To(Succeed())
	g.Expect(gotARO.Spec.ProviderIDList).To(Equal([]string{"azure:///vm1"}))
	g.Expect(gotARO.Status.Ready).To(BeTrue())
	g.Expect(conditions.IsTrue(gotARO, infrav2exp.AROMachinePoolReadyCondition)).To(BeTrue())
	g.Expect(conditions.IsTrue(gotARO, infrav2exp.NodePoolReadyCondition)).To(BeTrue())

	gotMP := &clusterv1.MachinePool{}
	g.Expect(c.Get(t.Context(), key, gotMP)).To(Succeed())
	g.Expect(gotMP.Spec.Replicas).To(Equal(ptr.To[int32](3)))
}
