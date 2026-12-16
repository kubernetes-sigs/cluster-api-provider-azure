/*
Copyright 2024 The Kubernetes Authors.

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

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	controlv1 "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

var (
	// ErrNoHcpOpenShiftClusterDefined describes an AROControlPlane without a HcpOpenShiftCluster.
	ErrNoHcpOpenShiftClusterDefined = fmt.Errorf("no %s HcpOpenShiftCluster defined in AROControlPlane spec.resources", asoredhatopenshiftv2026.GroupVersion.Group)
)

const (
	adminCredentialsField    = "adminCredentials"
	secretKeyField           = "key"
	missingCredentialsReason = "because no userCredentials or adminCredentials are defined"
)

// HcpOpenShiftClusterKubeconfigSecretName returns the name of the Secret ASO writes the HcpOpenShiftCluster admin
// kubeconfig to when the HcpOpenShiftCluster doesn't define spec.operatorSpec.secrets. It differs from the CAPI
// kubeconfig Secret (<cluster>-kubeconfig), which CAPZ derives from it and owns.
func HcpOpenShiftClusterKubeconfigSecretName(clusterName string) string {
	return clusterName + "-admin-kubeconfig"
}

// SetHcpOpenShiftClusterDefaults sets defaults for HcpOpenShiftCluster resources.
// This mutator automatically sets owner references for HcpOpenShiftClustersExternalAuth resources.
func SetHcpOpenShiftClusterDefaults(_ client.Client, _ *controlv1.AROControlPlane, cluster *clusterv1.Cluster) ResourcesMutator {
	return func(ctx context.Context, us []*unstructured.Unstructured) error {
		ctx, log, done := tele.StartSpanWithLogger(ctx, "mutators.SetHcpOpenShiftClusterDefaults")
		defer done()

		// Find the HcpOpenShiftCluster
		var hcpCluster *unstructured.Unstructured
		var hcpClusterPath string
		var hcpClusterName string
		for i, u := range us {
			if u.GroupVersionKind().Group == asoredhatopenshiftv2026.GroupVersion.Group &&
				u.GroupVersionKind().Kind == scope.HcpClusterKindName {
				hcpCluster = u
				hcpClusterName = u.GetName()
				hcpClusterPath = fmt.Sprintf("spec.resources[%d]", i)
				break
			}
		}
		if hcpCluster == nil {
			return reconcile.TerminalError(ErrNoHcpOpenShiftClusterDefined)
		}

		// Set kubeconfig secret if not defined
		if err := setHcpOpenShiftClusterCredentials(ctx, cluster, hcpClusterPath, hcpCluster, log); err != nil {
			return err
		}

		// Set owner references for HcpOpenShiftClustersExternalAuth resources
		for i, u := range us {
			if u.GroupVersionKind().Group == asoredhatopenshiftv2026.GroupVersion.Group &&
				u.GroupVersionKind().Kind == "HcpOpenShiftClustersExternalAuth" {
				if err := setExternalAuthOwner(ctx, u, hcpClusterName, fmt.Sprintf("spec.resources[%d]", i), log); err != nil {
					return err
				}
			}
		}

		return nil
	}
}

func setHcpOpenShiftClusterCredentials(_ context.Context, cluster *clusterv1.Cluster, hcpClusterPath string, hcpCluster *unstructured.Unstructured, log logr.Logger) error {
	// Check if credentials are already defined
	_, hasUserCreds, err := unstructured.NestedMap(hcpCluster.UnstructuredContent(), "spec", "operatorSpec", "secrets", "userCredentials")
	if err != nil {
		return err
	}
	if hasUserCreds {
		return nil
	}

	_, hasAdminCreds, err := unstructured.NestedMap(hcpCluster.UnstructuredContent(), "spec", "operatorSpec", "secrets", adminCredentialsField)
	if err != nil {
		return err
	}
	if hasAdminCreds {
		return nil
	}

	// Set default admin credentials. CAPZ reads them and writes the <cluster>-kubeconfig Secret CAPI expects. Only
	// adminCredentials is set, so other Secrets the user exports in spec.operatorSpec.secrets are kept.
	adminCredentials := map[string]interface{}{
		"name":         HcpOpenShiftClusterKubeconfigSecretName(cluster.Name),
		secretKeyField: secret.KubeconfigDataName,
	}

	setCreds := mutation{
		location: hcpClusterPath + ".spec.operatorSpec.secrets." + adminCredentialsField,
		val:      adminCredentials,
		reason:   missingCredentialsReason,
	}
	logMutation(log, setCreds)
	return unstructured.SetNestedMap(hcpCluster.UnstructuredContent(), adminCredentials, "spec", "operatorSpec", "secrets", adminCredentialsField)
}

func setExternalAuthOwner(_ context.Context, externalAuth *unstructured.Unstructured, hcpClusterName, externalAuthPath string, log logr.Logger) error {
	// Check if owner is already set
	ownerMap, hasOwner, err := unstructured.NestedMap(externalAuth.UnstructuredContent(), "spec", "owner")
	if err != nil {
		return err
	}

	// If owner is already set, validate it references the HcpOpenShiftCluster
	if hasOwner {
		ownerName, _, _ := unstructured.NestedString(ownerMap, "name")
		if ownerName != "" && ownerName != hcpClusterName {
			return Incompatible{
				mutation: mutation{
					location: externalAuthPath + ".spec.owner.name",
					val:      hcpClusterName,
					reason:   "because HcpOpenShiftClustersExternalAuth must reference the HcpOpenShiftCluster",
				},
				userVal: ownerName,
			}
		}
		// Owner already set correctly
		return nil
	}

	// Set the owner reference
	owner := map[string]interface{}{
		"name": hcpClusterName,
	}

	setOwner := mutation{
		location: externalAuthPath + ".spec.owner",
		val:      owner,
		reason:   fmt.Sprintf("because HcpOpenShiftClustersExternalAuth must reference HcpOpenShiftCluster %s", hcpClusterName),
	}
	logMutation(log, setOwner)
	return unstructured.SetNestedMap(externalAuth.UnstructuredContent(), owner, "spec", "owner")
}
