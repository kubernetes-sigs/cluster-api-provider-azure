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

package mutators

import (
	"context"
	"fmt"
	"maps"
	"slices"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	infrav1exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

var (
	// ErrNoHcpOpenShiftClustersNodePoolDefined describes an AROMachinePool without a HcpOpenShiftClustersNodePool.
	ErrNoHcpOpenShiftClustersNodePoolDefined = fmt.Errorf("no %s HcpOpenShiftClustersNodePool defined in AROMachinePool spec.resources", asoredhatopenshiftv2026.GroupVersion.Group)
)

// SetHcpOpenShiftNodePoolDefaults sets defaults for HcpOpenShiftClustersNodePool resources: the owner is the
// HcpOpenShiftCluster hcpClusterName, and the replicas follow the CAPI MachinePool unless ARO autoscaling is
// configured. It also manages the autoscaling annotation on the MachinePool.
func SetHcpOpenShiftNodePoolDefaults(hcpClusterName string, machinePool *clusterv1.MachinePool) ResourcesMutator {
	return func(ctx context.Context, us []*unstructured.Unstructured) error {
		_, log, done := tele.StartSpanWithLogger(ctx, "mutators.SetHcpOpenShiftNodePoolDefaults")
		defer done()

		// Find the HcpOpenShiftClustersNodePool
		var nodePool *unstructured.Unstructured
		var nodePoolPath string
		for i, u := range us {
			if u.GroupVersionKind().Group == asoredhatopenshiftv2026.GroupVersion.Group &&
				u.GroupVersionKind().Kind == scope.HcpNodePoolKindName {
				nodePool = u
				nodePoolPath = fmt.Sprintf("spec.resources[%d]", i)
				break
			}
		}
		if nodePool == nil {
			return reconcile.TerminalError(ErrNoHcpOpenShiftClustersNodePoolDefined)
		}

		// Validate the owner before changing the MachinePool: the controller persists the MachinePool even when the
		// node pool is rejected.
		if err := setNodePoolOwner(nodePool, hcpClusterName, nodePoolPath, log); err != nil {
			return err
		}
		// Reconcile autoscaling annotation on the MachinePool based on HcpOpenShiftClustersNodePool's autoscaling setting
		if err := reconcileAROAutoscaling(nodePool, machinePool); err != nil {
			return err
		}
		return reconcileAROReplicas(nodePool, machinePool, nodePoolPath, log)
	}
}

func reconcileAROReplicas(nodePool *unstructured.Unstructured, machinePool *clusterv1.MachinePool, nodePoolPath string, log logr.Logger) error {
	if machinePool.Spec.Replicas == nil {
		return nil
	}

	autoScalingConfig, found, err := unstructured.NestedMap(nodePool.UnstructuredContent(), "spec", "properties", "autoScaling")
	if err != nil {
		return err
	}
	if found && len(autoScalingConfig) > 0 {
		return nil
	}

	currentReplicas, found, err := unstructured.NestedInt64(nodePool.UnstructuredContent(), "spec", "properties", "replicas")
	if err != nil {
		return err
	}
	if found && currentReplicas == int64(*machinePool.Spec.Replicas) {
		return nil
	}

	replicas := int64(*machinePool.Spec.Replicas)
	setReplicas := mutation{
		location: nodePoolPath + ".spec.properties.replicas",
		val:      replicas,
		reason:   "because CAPI MachinePool replicas are the source of truth when ARO autoscaling is disabled",
	}
	logMutation(log, setReplicas)
	return unstructured.SetNestedField(nodePool.UnstructuredContent(), replicas, "spec", "properties", "replicas")
}

// setNodePoolOwner sets spec.owner of the node pool to {name: hcpClusterName}. The user may omit the owner or set
// exactly that name: an owner with another name, an armId or any other field is incompatible, as CAPZ references the
// HcpOpenShiftCluster of the AROControlPlane by name.
func setNodePoolOwner(nodePool *unstructured.Unstructured, hcpClusterName, nodePoolPath string, log logr.Logger) error {
	ownerMap, hasOwner, err := unstructured.NestedMap(nodePool.UnstructuredContent(), "spec", "owner")
	if err != nil {
		return err
	}

	if hasOwner {
		for _, field := range slices.Sorted(maps.Keys(ownerMap)) {
			if field == "name" {
				continue
			}
			return Incompatible{
				mutation: mutation{
					location: nodePoolPath + ".spec.owner." + field,
					val:      nil,
					reason:   fmt.Sprintf("because CAPZ references the owning HcpOpenShiftCluster %s by spec.owner.name only", hcpClusterName),
				},
				userVal: ownerMap[field],
			}
		}
		if ownerName, ok := ownerMap["name"]; ok && ownerName != "" {
			if ownerName != hcpClusterName {
				return Incompatible{
					mutation: mutation{
						location: nodePoolPath + ".spec.owner.name",
						val:      hcpClusterName,
						reason:   "because HcpOpenShiftClustersNodePool must reference the HcpOpenShiftCluster",
					},
					userVal: ownerName,
				}
			}
			// The owner is already set correctly.
			return nil
		}
	}

	owner := map[string]interface{}{
		"name": hcpClusterName,
	}
	setOwner := mutation{
		location: nodePoolPath + ".spec.owner",
		val:      owner,
		reason:   fmt.Sprintf("because HcpOpenShiftClustersNodePool must reference HcpOpenShiftCluster %s", hcpClusterName),
	}
	logMutation(log, setOwner)
	return unstructured.SetNestedMap(nodePool.UnstructuredContent(), owner, "spec", "owner")
}

// reconcileAROAutoscaling manages the autoscaling annotation on the MachinePool based on
// the HcpOpenShiftClustersNodePool's autoscaling configuration.
func reconcileAROAutoscaling(nodePool *unstructured.Unstructured, machinePool *clusterv1.MachinePool) error {
	// Check if autoscaling is configured in the HcpOpenShiftClustersNodePool
	// Autoscaling is enabled if the autoScaling object exists with min/max values
	autoScalingConfig, found, err := unstructured.NestedMap(nodePool.UnstructuredContent(), "spec", "properties", "autoScaling")
	if err != nil {
		return err
	}

	// Autoscaling is considered enabled if the autoScaling field is present and not empty
	autoscaling := found && len(autoScalingConfig) > 0

	// Update the MachinePool replica manager annotation. This isn't wrapped in a mutation object because
	// it's not modifying an ASO resource and users are not expected to set this manually. This behavior
	// is documented by CAPI as expected of a provider.
	replicaManager, ok := machinePool.Annotations[clusterv1.ReplicasManagedByAnnotation]
	if autoscaling {
		if !ok {
			if machinePool.Annotations == nil {
				machinePool.Annotations = make(map[string]string)
			}
			machinePool.Annotations[clusterv1.ReplicasManagedByAnnotation] = infrav1exp.ReplicasManagedByARO
		} else if replicaManager != infrav1exp.ReplicasManagedByARO {
			return fmt.Errorf("failed to enable autoscaling, replicas are already being managed by %s according to MachinePool %s's %s annotation", replicaManager, machinePool.Name, clusterv1.ReplicasManagedByAnnotation)
		}
	} else if !autoscaling && replicaManager == infrav1exp.ReplicasManagedByARO {
		// Removing this annotation informs the MachinePool controller that this MachinePool is no longer
		// being autoscaled.
		delete(machinePool.Annotations, clusterv1.ReplicasManagedByAnnotation)
	}

	return nil
}
