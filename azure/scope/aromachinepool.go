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
	"context"
	"errors"
	"fmt"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

const (
	// HcpNodePoolKindName is the kind of the ASO HcpOpenShiftClustersNodePool resource.
	HcpNodePoolKindName = "HcpOpenShiftClustersNodePool"
	// HypershiftNodePoolLabelKey is the node label HyperShift sets to the name of the node pool.
	HypershiftNodePoolLabelKey = "hypershift.openshift.io/nodePool"
)

// AROMachinePoolScopeParams defines the input parameters used to create a new Scope.
type AROMachinePoolScopeParams struct {
	Client         client.Client
	Cluster        *clusterv1.Cluster
	MachinePool    *clusterv1.MachinePool
	AROMachinePool *infrav2exp.AROMachinePool
}

// NewAROMachinePoolScope creates a new Scope from the supplied parameters. It holds the only patch helpers of the
// AROMachinePool and its CAPI MachinePool for one reconcile. The MachinePool and the Cluster are nil when they no
// longer exist or aren't referenced yet: deleting and pausing don't need them.
func NewAROMachinePoolScope(params AROMachinePoolScopeParams) (*AROMachinePoolScope, error) {
	if params.AROMachinePool == nil {
		return nil, errors.New("failed to generate new scope from nil AROMachinePool")
	}

	patchHelper, err := patch.NewHelper(params.AROMachinePool, params.Client)
	if err != nil {
		return nil, fmt.Errorf("failed to init AROMachinePool patch helper: %w", err)
	}
	var machinePoolPatchHelper *patch.Helper
	if params.MachinePool != nil {
		machinePoolPatchHelper, err = patch.NewHelper(params.MachinePool, params.Client)
		if err != nil {
			return nil, fmt.Errorf("failed to init MachinePool patch helper: %w", err)
		}
	}
	return &AROMachinePoolScope{
		Client:                 params.Client,
		Cluster:                params.Cluster,
		MachinePool:            params.MachinePool,
		InfraMachinePool:       params.AROMachinePool,
		patchHelper:            patchHelper,
		machinePoolPatchHelper: machinePoolPatchHelper,
	}, nil
}

// AROMachinePoolScope defines the basic context for an actuator to operate upon.
type AROMachinePoolScope struct {
	Client client.Client
	// Cluster is the owner Cluster of MachinePool, or nil.
	Cluster *clusterv1.Cluster
	// MachinePool is the owner MachinePool of InfraMachinePool, or nil.
	MachinePool      *clusterv1.MachinePool
	InfraMachinePool *infrav2exp.AROMachinePool

	patchHelper            *patch.Helper
	machinePoolPatchHelper *patch.Helper
}

// PatchObject persists the AROMachinePool spec and status.
func (s *AROMachinePoolScope) PatchObject(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "scope.AROMachinePoolScope.PatchObject")
	defer done()

	return s.patchHelper.Patch(
		ctx,
		s.InfraMachinePool,
		patch.WithOwnedConditions{Conditions: []string{
			infrav2exp.AROMachinePoolReadyCondition,
			infrav2exp.NodePoolReadyCondition,
		}})
}

// PatchCAPIMachinePoolObject persists the CAPI MachinePool replicas and annotations CAPZ manages, if there is a
// MachinePool.
func (s *AROMachinePoolScope) PatchCAPIMachinePoolObject(ctx context.Context) error {
	ctx, _, done := tele.StartSpanWithLogger(ctx, "scope.AROMachinePoolScope.PatchCAPIMachinePoolObject")
	defer done()

	if s.MachinePool == nil {
		return nil
	}
	return s.machinePoolPatchHelper.Patch(ctx, s.MachinePool)
}
