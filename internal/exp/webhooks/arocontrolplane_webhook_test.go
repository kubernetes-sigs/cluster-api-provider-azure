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

package webhooks

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/component-base/featuregate/testing"

	controlplanev1beta2 "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

const kmsPath = "spec.resources[0].spec.properties.etcd.dataEncryption.customerManaged.kms.activeKey"

// rawResource builds an embedded resource from a map.
func rawResource(obj map[string]any) runtime.RawExtension {
	b, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}
	return runtime.RawExtension{Raw: b}
}

// hcpCluster builds an embedded HcpOpenShiftCluster with the given apiVersion and optional spec.
func hcpCluster(apiVersion string, spec map[string]any) runtime.RawExtension {
	obj := map[string]any{
		"apiVersion": apiVersion,
		"kind":       "HcpOpenShiftCluster",
		"metadata":   map[string]any{"name": "test-cluster"},
	}
	if spec != nil {
		obj["spec"] = spec
	}
	return rawResource(obj)
}

// kmsSpec returns an HcpOpenShiftCluster spec with KMS encryption and the given activeKey (nil omits it).
func kmsSpec(activeKey map[string]any) map[string]any {
	kms := map[string]any{}
	if activeKey != nil {
		kms["activeKey"] = activeKey
	}
	return map[string]any{"properties": map[string]any{"etcd": map[string]any{"dataEncryption": map[string]any{
		"customerManaged": map[string]any{"kms": kms},
	}}}}
}

func newAROControlPlane(identityRef *corev1.ObjectReference, resources ...runtime.RawExtension) *controlplanev1beta2.AROControlPlane {
	return &controlplanev1beta2.AROControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cp", Namespace: "default"},
		Spec: controlplanev1beta2.AROControlPlaneSpec{
			IdentityRef: identityRef,
			Resources:   resources,
		},
	}
}

func TestAROControlPlaneWebhook_FeatureGate(t *testing.T) {
	g := NewWithT(t)
	utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, false)
	cp := newAROControlPlane(nil, hcpCluster("redhatopenshift.azure.com/v20260901preview", nil))
	_, err := (&AROControlPlaneWebhook{}).ValidateCreate(t.Context(), cp)
	g.Expect(err).To(MatchError(ContainSubstring("ARO feature flag is enabled")))
}

func TestAROControlPlaneWebhook_Validate(t *testing.T) {
	const aroAPIVersion = "redhatopenshift.azure.com/v20260901preview"
	identity := &corev1.ObjectReference{Name: "identity"}

	tests := []struct {
		name    string
		cp      *controlplanev1beta2.AROControlPlane
		wantErr string
	}{
		{
			name:    "omitted resources",
			cp:      newAROControlPlane(nil),
			wantErr: "at least one resource must be specified",
		},
		{
			name:    "explicit empty resources",
			cp:      newAROControlPlane(nil, []runtime.RawExtension{}...),
			wantErr: "at least one resource must be specified",
		},
		{
			name: "no KMS",
			cp:   newAROControlPlane(nil, hcpCluster(aroAPIVersion, map[string]any{"location": "eastus"})),
		},
		{
			name:    "KMS without activeKey",
			cp:      newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(nil))),
			wantErr: kmsPath,
		},
		{
			name:    "KMS without activeKey.version",
			cp:      newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{"name": "key"}))),
			wantErr: kmsPath + ".version",
		},
		{
			name:    "KMS with an empty activeKey.version",
			cp:      newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{"name": "key", "version": ""}))),
			wantErr: kmsPath + ".version",
		},
		{
			name:    "KMS without activeKey.name",
			cp:      newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{"version": "v1"}))),
			wantErr: kmsPath + ".name",
		},
		{
			name: "KMS with activeKey.name and activeKey.version",
			cp:   newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{"name": "key", "version": "v1"}))),
		},
		{
			name: "KMS with activeKey name and version imported from a ConfigMap",
			cp: newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{
				"nameFromConfig":    map[string]any{"name": "etcd-key", "key": "name"},
				"versionFromConfig": map[string]any{"name": "etcd-key", "key": "version"},
			}))),
		},
		{
			name: "KMS with an incomplete activeKey.versionFromConfig",
			cp: newAROControlPlane(nil, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{
				"name":              "key",
				"versionFromConfig": map[string]any{"name": "etcd-key"},
			}))),
			wantErr: kmsPath + ".version",
		},
		{
			name:    "KMS with a named identityRef still requires the key version",
			cp:      newAROControlPlane(identity, hcpCluster(aroAPIVersion, kmsSpec(map[string]any{"name": "key"}))),
			wantErr: kmsPath + ".version",
		},
		{
			name:    "identityRef with an empty name",
			cp:      newAROControlPlane(&corev1.ObjectReference{}, hcpCluster(aroAPIVersion, nil)),
			wantErr: "spec.identityRef.name",
		},
		{
			name: "HcpOpenShiftCluster kind from another group",
			cp: newAROControlPlane(nil,
				hcpCluster(aroAPIVersion, nil),
				hcpCluster("example.redhatopenshift.azure.com.evil/v1", kmsSpec(nil))),
			wantErr: `spec.resources[1].kind: Unsupported value: "HcpOpenShiftCluster.example.redhatopenshift.azure.com.evil"`,
		},
		{
			name: "KMS-like spec on another kind is not checked",
			cp: newAROControlPlane(nil,
				hcpCluster(aroAPIVersion, nil),
				rawResource(map[string]any{
					"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftClustersExternalAuth",
					"metadata": map[string]any{"name": "auth"}, "spec": kmsSpec(nil),
				})),
		},
		{
			name: "companion resources only",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": "managedidentity.azure.com/v1api20230131", "kind": "UserAssignedIdentity",
				"metadata": map[string]any{"name": "identity"},
			})),
			wantErr: "at least one HcpOpenShiftCluster resource from the redhatopenshift.azure.com group must be specified",
		},
		{
			name:    "HcpOpenShiftCluster from another group only",
			cp:      newAROControlPlane(nil, hcpCluster("example.redhatopenshift.azure.com.evil/v1", nil)),
			wantErr: "at least one HcpOpenShiftCluster resource",
		},
		{
			name: "misspelled HcpOpenShiftCluster kind",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": aroAPIVersion, "kind": "HcpOpenshiftCluster",
				"metadata": map[string]any{"name": "cluster"},
			})),
			wantErr: "at least one HcpOpenShiftCluster resource",
		},
		{
			name:    "malformed entry is reported instead of the missing HcpOpenShiftCluster",
			cp:      newAROControlPlane(nil, runtime.RawExtension{Raw: []byte(`{"kind":"HcpOpenShiftCluster"}`)}),
			wantErr: "spec.resources[0].apiVersion",
		},
		{
			name: "HcpOpenShiftCluster with an ExternalAuth",
			cp: newAROControlPlane(nil,
				hcpCluster(aroAPIVersion, nil),
				rawResource(map[string]any{
					"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftClustersExternalAuth",
					"metadata": map[string]any{"name": "external-auth"},
				})),
		},
		{
			name: "infrastructure resource",
			cp: newAROControlPlane(nil,
				rawResource(map[string]any{
					"apiVersion": "managedidentity.azure.com/v1api20230131", "kind": "UserAssignedIdentity",
					"metadata": map[string]any{"name": "identity"},
				}),
				hcpCluster(aroAPIVersion, nil)),
			wantErr: `spec.resources[0].kind: Unsupported value: "UserAssignedIdentity.managedidentity.azure.com"`,
		},
		{
			name: "node pool",
			cp: newAROControlPlane(nil,
				hcpCluster(aroAPIVersion, nil),
				rawResource(map[string]any{
					"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftClustersNodePool",
					"metadata": map[string]any{"name": "pool"},
				})),
			wantErr: "spec.resources[1].kind: Unsupported value",
		},
		{
			name: "resource in another namespace",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftCluster",
				"metadata": map[string]any{"name": "cluster", "namespace": "other"},
			})),
			wantErr: "spec.resources[0].metadata.namespace",
		},
		{
			name: "resource in the AROControlPlane namespace",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftCluster",
				"metadata": map[string]any{"name": "cluster", "namespace": "default"},
			})),
		},
		{
			name: "reserved word in the HcpOpenShiftCluster name",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftCluster",
				"metadata": map[string]any{"name": "my-windows-cluster"},
			})),
			wantErr: "spec.resources[0].metadata.name",
		},
		{
			name: "reserved word in the HcpOpenShiftCluster azureName",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftCluster",
				"metadata": map[string]any{"name": "ok"}, "spec": map[string]any{"azureName": "Microsoft1"},
			})),
			wantErr: "spec.resources[0].spec.azureName",
		},
		{
			name: "azureName overrides a reserved word in metadata.name",
			cp: newAROControlPlane(nil, rawResource(map[string]any{
				"apiVersion": aroAPIVersion, "kind": "HcpOpenShiftCluster",
				"metadata": map[string]any{"name": "windows"}, "spec": map[string]any{"azureName": "fine"},
			})),
		},
		{
			name: "reserved word in the AROControlPlane name is allowed",
			cp: func() *controlplanev1beta2.AROControlPlane {
				cp := newAROControlPlane(nil, hcpCluster(aroAPIVersion, nil))
				cp.Name = "microsoft-cp"
				return cp
			}(),
		},
	}

	for _, tc := range tests {
		t.Run("create: "+tc.name, func(t *testing.T) {
			g := NewWithT(t)
			utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, true)
			_, err := (&AROControlPlaneWebhook{}).ValidateCreate(t.Context(), tc.cp)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
		t.Run("update: "+tc.name, func(t *testing.T) {
			g := NewWithT(t)
			oldObj := newAROControlPlane(nil, hcpCluster(aroAPIVersion, map[string]any{"location": "westus"}))
			_, err := (&AROControlPlaneWebhook{}).ValidateUpdate(t.Context(), oldObj, tc.cp)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestAROControlPlaneWebhook_UpdateMetadataOnly(t *testing.T) {
	g := NewWithT(t)
	oldObj := newAROControlPlane(nil, hcpCluster("redhatopenshift.azure.com/v20260901preview", kmsSpec(nil)))
	newObj := oldObj.DeepCopy()
	newObj.Finalizers = []string{"x"}
	_, err := (&AROControlPlaneWebhook{}).ValidateUpdate(t.Context(), oldObj, newObj)
	g.Expect(err).NotTo(HaveOccurred())
}
