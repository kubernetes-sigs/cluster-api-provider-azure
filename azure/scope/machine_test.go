/*
Copyright 2018 The Kubernetes Authors.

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
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/component-base/featuregate"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/mock_azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/disks"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/inboundnatrules"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/networkinterfaces"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/publicips"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/resourceskus"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/roleassignments"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/virtualmachineimages"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/vmextensions"
	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

func TestMachineScope_Name(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
		testLength   bool
	}{
		{
			name: "if provider ID exists, use it",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-with-a-long-name",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						OSDisk: infrav1.OSDisk{
							OSType: "Windows",
						},
					},
				},
			},
			want: "machine-name",
		},
		{
			name: "linux can be any length",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-with-really-really-long-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
					},
				},
			},
			want: "machine-with-really-really-long-name",
		},
		{
			name: "Windows name with long MachineName and short cluster name",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-90123456",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Windows",
						},
					},
					Status: infrav1.AzureMachineStatus{},
				},
			},
			want:       "machine-9-23456",
			testLength: true,
		},
		{
			name: "Windows name with long MachineName and long cluster name",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster8901234",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-90123456",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Windows",
						},
					},
					Status: infrav1.AzureMachineStatus{},
				},
			},
			want:       "machine-9-23456",
			testLength: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.machineScope.Name()
			if got != tt.want {
				t.Errorf("MachineScope.Name() = %v, want %v", got, tt.want)
			}

			if tt.testLength && len(got) > 15 {
				t.Errorf("Length of MachineScope.Name() = %v, want less than %v", len(got), 15)
			}
		})
	}
}

func TestMachineScope_GetVMID(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns the vm name from provider ID",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "not-this-name",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
					},
				},
			},
			want: "machine-name",
		},
		{
			name: "returns empty if provider ID is invalid",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("foo"),
					},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.machineScope.GetVMID()
			if got != tt.want {
				t.Errorf("MachineScope.GetVMID() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_ProviderID(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns the entire provider ID",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "not-this-name",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
					},
				},
			},
			want: "azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name",
		},
		{
			name: "returns empty if provider ID is empty",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To(""),
					},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.machineScope.ProviderID()
			if got != tt.want {
				t.Errorf("MachineScope.ProviderID() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_PublicIPSpecs(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         []azure.ResourceSpecGetter
	}{
		{
			name: "returns nil if AllocatePublicIP is false",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						AllocatePublicIP: false,
					},
				},
			},
			want: nil,
		},
		{
			name: "appends to PublicIPSpec for node if AllocatePublicIP is true",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						AllocatePublicIP: true,
					},
				},
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-cluster",
							// Note: m.ClusterName() takes the value from the Cluster object, not the AzureCluster object
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-cluster",
						},
						Status: infrav1.AzureClusterStatus{
							FailureDomains: map[string]clusterv1beta1.FailureDomainSpec{
								"failure-domain-id-1": {},
								"failure-domain-id-2": {},
								"failure-domain-id-3": {},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								SubscriptionID: "123",
								Location:       "centralIndia",
								AdditionalTags: infrav1.Tags{
									"Name": "my-publicip-ipv6",
									"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
								},
							},
							NetworkSpec: infrav1.NetworkSpec{
								APIServerLB: &infrav1.LoadBalancerSpec{
									LoadBalancerClassSpec: infrav1.LoadBalancerClassSpec{
										Type: infrav1.Internal,
									},
								},
							},
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&publicips.PublicIPSpec{
					Name:           "pip-machine-name",
					ResourceGroup:  "my-rg",
					DNSName:        "",
					IsIPv6:         false,
					ClusterName:    "my-cluster",
					Location:       "centralIndia",
					FailureDomains: nil,
					AdditionalTags: infrav1.Tags{
						"Name": "my-publicip-ipv6",
						"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
					},
				},
			},
		},
		{
			name: "does not set zones when machine has no configured failure domain and cluster has 4 discovered zones",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						AllocatePublicIP: true,
					},
				},
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-cluster",
						},
						Status: infrav1.AzureClusterStatus{
							FailureDomains: map[string]clusterv1beta1.FailureDomainSpec{
								"1": {},
								"2": {},
								"3": {},
								"4": {},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								SubscriptionID: "123",
								Location:       "centralIndia",
								AdditionalTags: infrav1.Tags{
									"Name": "my-publicip-ipv6",
									"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
								},
							},
							NetworkSpec: infrav1.NetworkSpec{
								APIServerLB: &infrav1.LoadBalancerSpec{
									LoadBalancerClassSpec: infrav1.LoadBalancerClassSpec{
										Type: infrav1.Internal,
									},
								},
							},
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&publicips.PublicIPSpec{
					Name:           "pip-machine-name",
					ResourceGroup:  "my-rg",
					DNSName:        "",
					IsIPv6:         false,
					ClusterName:    "my-cluster",
					Location:       "centralIndia",
					FailureDomains: nil,
					AdditionalTags: infrav1.Tags{
						"Name": "my-publicip-ipv6",
						"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
					},
				},
			},
		},
		{
			name: "sets zones from Status.FailureDomains when machine has a configured failure domain",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						AllocatePublicIP: true,
						FailureDomain:    ptr.To("2"),
					},
				},
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "my-cluster",
						},
						Status: infrav1.AzureClusterStatus{
							FailureDomains: map[string]clusterv1beta1.FailureDomainSpec{
								"1": {},
								"2": {},
								"3": {},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								SubscriptionID: "123",
								Location:       "centralIndia",
								AdditionalTags: infrav1.Tags{
									"Name": "my-publicip-ipv6",
									"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
								},
							},
							NetworkSpec: infrav1.NetworkSpec{
								APIServerLB: &infrav1.LoadBalancerSpec{
									LoadBalancerClassSpec: infrav1.LoadBalancerClassSpec{
										Type: infrav1.Internal,
									},
								},
							},
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&publicips.PublicIPSpec{
					Name:           "pip-machine-name",
					ResourceGroup:  "my-rg",
					DNSName:        "",
					IsIPv6:         false,
					ClusterName:    "my-cluster",
					Location:       "centralIndia",
					FailureDomains: []*string{ptr.To("1"), ptr.To("2"), ptr.To("3")},
					AdditionalTags: infrav1.Tags{
						"Name": "my-publicip-ipv6",
						"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.PublicIPSpecs(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("PublicIPSpecs() expected but got: %s", cmp.Diff(tt.want, got))
			}
		})
	}
}

func TestMachineScope_InboundNatSpecs(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         []azure.ResourceSpecGetter
	}{
		{
			name: "returns empty when infra is not control plane",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "returns InboundNatSpec when infra is control plane",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								SubscriptionID: "123",
							},
							NetworkSpec: infrav1.NetworkSpec{
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "foo-loadbalancer",
									FrontendIPs: []infrav1.FrontendIP{
										{
											Name: "foo-frontend-ip",
										},
									},
								},
							},
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&inboundnatrules.InboundNatSpec{
					Name:                      "machine-name",
					LoadBalancerName:          "foo-loadbalancer",
					ResourceGroup:             "my-rg",
					FrontendIPConfigurationID: ptr.To(azure.FrontendIPConfigID("123", "my-rg", "foo-loadbalancer", "foo-frontend-ip")),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.machineScope.InboundNatSpecs(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("InboundNatSpecs() = %s, want %s", specArrayToString(got), specArrayToString(tt.want))
			}
		})
	}
}

func TestMachineScope_RoleAssignmentSpecs(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         []azure.ResourceSpecGetter
	}{
		{
			name: "returns empty if VM identity is not system assigned",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "returns RoleAssignmentSpec if VM identity is system assigned",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						Identity: infrav1.VMIdentitySystemAssigned,
						SystemAssignedIdentityRole: &infrav1.SystemAssignedIdentityRole{
							Name: "azure-role-assignment-name",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&roleassignments.RoleAssignmentSpec{
					ResourceType:  azure.VirtualMachine,
					MachineName:   "machine-name",
					Name:          "azure-role-assignment-name",
					ResourceGroup: "my-rg",
					PrincipalID:   ptr.To("fakePrincipalID"),
					PrincipalType: armauthorization.PrincipalTypeServicePrincipal,
				},
			},
		},
		{
			name: "returns RoleAssignmentSpec with specified scope and role assignment id",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						Identity: infrav1.VMIdentitySystemAssigned,
						SystemAssignedIdentityRole: &infrav1.SystemAssignedIdentityRole{
							Name:         "azure-role-assignment-name",
							Scope:        "/subscriptions/123/resourceGroups/my-rg",
							DefinitionID: "/subscriptions/123/resourceGroups/my-rg/providers/Microsoft.Authorization/roleAssignments/123",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&roleassignments.RoleAssignmentSpec{
					ResourceType:     azure.VirtualMachine,
					MachineName:      "machine-name",
					Name:             "azure-role-assignment-name",
					ResourceGroup:    "my-rg",
					Scope:            "/subscriptions/123/resourceGroups/my-rg",
					RoleDefinitionID: "/subscriptions/123/resourceGroups/my-rg/providers/Microsoft.Authorization/roleAssignments/123",
					PrincipalID:      ptr.To("fakePrincipalID"),
					PrincipalType:    armauthorization.PrincipalTypeServicePrincipal,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.RoleAssignmentSpecs(ptr.To("fakePrincipalID")); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("RoleAssignmentSpecs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_VMExtensionSpecs(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         []azure.ResourceSpecGetter
	}{
		{
			name: "If OS type is Linux and cloud is AzurePublicCloud and bootstrap extension is enabled, it returns ExtensionSpec",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
						DisableVMBootstrapExtension: ptr.To(false),
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{
				&vmextensions.VMExtensionSpec{
					ExtensionSpec: azure.ExtensionSpec{
						Name:      "CAPZ.Linux.Bootstrapping",
						VMName:    "machine-name",
						Publisher: "Microsoft.Azure.ContainerUpstream",
						Version:   "1.0",
						ProtectedSettings: map[string]string{
							"commandToExecute": azure.LinuxBootstrapExtensionCommand,
						},
					},
					ResourceGroup: "my-rg",
					Location:      "westus",
				},
			},
		},
		{
			name: "If OS type is Linux and cloud is AzurePublicCloud and DisableExtensionOperations is true, it returns empty",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						DisableExtensionOperations: ptr.To(true),
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "If OS type is Linux and cloud is not AzurePublicCloud, it returns empty",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.USGovernmentCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "If OS type is Windows and cloud is AzurePublicCloud and bootstrap extension is enabled, it returns ExtensionSpec",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Windows",
						},
						DisableVMBootstrapExtension: ptr.To(false),
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{
				&vmextensions.VMExtensionSpec{
					ExtensionSpec: azure.ExtensionSpec{
						Name:      "CAPZ.Windows.Bootstrapping",
						VMName:    "machine-name",
						Publisher: "Microsoft.Azure.ContainerUpstream",
						Version:   "1.0",
						ProtectedSettings: map[string]string{
							"commandToExecute": azure.WindowsBootstrapExtensionCommand,
						},
					},
					ResourceGroup: "my-rg",
					Location:      "westus",
				},
			},
		},
		{
			name: "If OS type is Windows and cloud is not AzurePublicCloud, it returns empty",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Windows",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.USGovernmentCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "If OS type is not Linux or Windows and cloud is AzurePublicCloud, it returns empty",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Other",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "If OS type is not Windows or Linux and cloud is not AzurePublicCloud, it returns empty",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Other",
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.USGovernmentCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{},
		},
		{
			name: "If a custom VM extension is specified, it returns only the custom VM extension (bootstrap extension disabled by default)",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
						VMExtensions: []infrav1.VMExtension{
							{
								Name:      "custom-vm-extension",
								Publisher: "Microsoft.Azure.Extensions",
								Version:   "2.0",
								Settings: map[string]string{
									"timestamp": "1234567890",
								},
								ProtectedSettings: map[string]string{
									"commandToExecute": "echo hello world",
								},
							},
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{
				&vmextensions.VMExtensionSpec{
					ExtensionSpec: azure.ExtensionSpec{
						Name:      "custom-vm-extension",
						VMName:    "machine-name",
						Publisher: "Microsoft.Azure.Extensions",
						Version:   "2.0",
						Settings: map[string]string{
							"timestamp": "1234567890",
						},
						ProtectedSettings: map[string]string{
							"commandToExecute": "echo hello world",
						},
					},
					ResourceGroup: "my-rg",
					Location:      "westus",
				},
			},
		},
		{
			name: "If a custom VM extension is specified and bootstrap extension is enabled, it returns both extensions",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
						DisableVMBootstrapExtension: ptr.To(false),
						VMExtensions: []infrav1.VMExtension{
							{
								Name:      "custom-vm-extension",
								Publisher: "Microsoft.Azure.Extensions",
								Version:   "2.0",
								Settings: map[string]string{
									"timestamp": "1234567890",
								},
								ProtectedSettings: map[string]string{
									"commandToExecute": "echo hello world",
								},
							},
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{
				&vmextensions.VMExtensionSpec{
					ExtensionSpec: azure.ExtensionSpec{
						Name:      "custom-vm-extension",
						VMName:    "machine-name",
						Publisher: "Microsoft.Azure.Extensions",
						Version:   "2.0",
						Settings: map[string]string{
							"timestamp": "1234567890",
						},
						ProtectedSettings: map[string]string{
							"commandToExecute": "echo hello world",
						},
					},
					ResourceGroup: "my-rg",
					Location:      "westus",
				},
				&vmextensions.VMExtensionSpec{
					ExtensionSpec: azure.ExtensionSpec{
						Name:      "CAPZ.Linux.Bootstrapping",
						VMName:    "machine-name",
						Publisher: "Microsoft.Azure.ContainerUpstream",
						Version:   "1.0",
						ProtectedSettings: map[string]string{
							"commandToExecute": azure.LinuxBootstrapExtensionCommand,
						},
					},
					ResourceGroup: "my-rg",
					Location:      "westus",
				},
			},
		},
		{
			name: "If a custom VM extension is specified and bootstrap extension is explicitly disabled, it returns only the custom VM extension",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: "Linux",
						},
						DisableVMBootstrapExtension: ptr.To(true),
						VMExtensions: []infrav1.VMExtension{
							{
								Name:      "custom-vm-extension",
								Publisher: "Microsoft.Azure.Extensions",
								Version:   "2.0",
								Settings: map[string]string{
									"timestamp": "1234567890",
								},
								ProtectedSettings: map[string]string{
									"commandToExecute": "echo hello world",
								},
							},
						},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						cloudEnvironment: azure.PublicCloudName,
					},
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{},
				},
			},
			want: []azure.ResourceSpecGetter{
				&vmextensions.VMExtensionSpec{
					ExtensionSpec: azure.ExtensionSpec{
						Name:      "custom-vm-extension",
						VMName:    "machine-name",
						Publisher: "Microsoft.Azure.Extensions",
						Version:   "2.0",
						Settings: map[string]string{
							"timestamp": "1234567890",
						},
						ProtectedSettings: map[string]string{
							"commandToExecute": "echo hello world",
						},
					},
					ResourceGroup: "my-rg",
					Location:      "westus",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.VMExtensionSpecs(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("VMExtensionSpecs() = \n%s, want \n%s", specArrayToString(got), specArrayToString(tt.want))
			}
		})
	}
}

func TestMachineScope_Subnet(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         infrav1.SubnetSpec
	}{
		{
			name: "returns empty if no subnet is found at cluster scope",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						SubnetName: "machine-name-subnet",
					},
				},
				ClusterScoper: &ClusterScope{
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							NetworkSpec: infrav1.NetworkSpec{
								Subnets: []infrav1.SubnetSpec{},
							},
						},
					},
				},
			},
			want: infrav1.SubnetSpec{},
		},
		{
			name: "returns the machine subnet name if the same is present in the cluster scope",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName: "machine-name-subnet",
						}},
					},
				},
				ClusterScoper: &ClusterScope{
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							NetworkSpec: infrav1.NetworkSpec{
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Name: "machine-name-subnet",
										},
									},
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Name: "another-machine-name-subnet",
										},
									},
								},
							},
						},
					},
				},
			},
			want: infrav1.SubnetSpec{
				SubnetClassSpec: infrav1.SubnetClassSpec{
					Name: "machine-name-subnet",
				},
			},
		},
		{
			name: "returns empty if machine subnet name is not present in the cluster scope",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						SubnetName: "machine-name-subnet",
					},
				},
				ClusterScoper: &ClusterScope{
					AzureCluster: &infrav1.AzureCluster{
						Spec: infrav1.AzureClusterSpec{
							NetworkSpec: infrav1.NetworkSpec{},
						},
					},
				},
			},
			want: infrav1.SubnetSpec{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.Subnet(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Subnet() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_AvailabilityZone(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns empty if no failure domain is present",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					Spec: clusterv1.MachineSpec{},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{},
				},
			},
			want: "",
		},
		{
			name: "returns failure domain from the machine spec",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					Spec: clusterv1.MachineSpec{
						FailureDomain: "dummy-failure-domain-from-machine-spec",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						FailureDomain: ptr.To("dummy-failure-domain-from-azuremachine-spec"),
					},
				},
			},
			want: "dummy-failure-domain-from-machine-spec",
		},
		{
			name: "returns failure domain from the azuremachine spec",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					Spec: clusterv1.MachineSpec{},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						FailureDomain: ptr.To("dummy-failure-domain-from-azuremachine-spec"),
					},
				},
			},
			want: "dummy-failure-domain-from-azuremachine-spec",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.AvailabilityZone(); got != tt.want {
				t.Errorf("AvailabilityZone() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_Namespace(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns azure machine namespace",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-name",
						Namespace: "foo",
					},
				},
			},
			want: "foo",
		},
		{
			name: "returns azure machine namespace as empty if namespace is no specified",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.Namespace(); got != tt.want {
				t.Errorf("Namespace() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_IsControlPlane(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         bool
	}{
		{
			name: "returns false when machine is not control plane",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: false,
		},
		{
			name: "returns true when machine is control plane",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.IsControlPlane(); got != tt.want {
				t.Errorf("IsControlPlane() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_Role(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns node when machine is worker",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: infrav1.Node,
		},
		{
			name: "returns control-plane when machine is control plane",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
			},
			want: infrav1.ControlPlane,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.Role(); got != tt.want {
				t.Errorf("Role() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_AvailabilitySet(t *testing.T) {
	tests := []struct {
		name                         string
		machineScope                 MachineScope
		wantAvailabilitySetName      string
		wantAvailabilitySetExistence bool
	}{
		{
			name: "returns empty and false if availability set is not enabled",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{
							FailureDomains: clusterv1beta1.FailureDomains{
								"foo-failure-domain": clusterv1beta1.FailureDomainSpec{},
							},
						},
					},
				},
				Machine:      &clusterv1.Machine{},
				AzureMachine: &infrav1.AzureMachine{},
			},
			wantAvailabilitySetName:      "",
			wantAvailabilitySetExistence: false,
		},
		{
			name: "returns AvailabilitySet name and true if availability set is enabled and machine is control plane",
			machineScope: MachineScope{

				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{},
			},
			wantAvailabilitySetName:      "cluster_control-plane-as",
			wantAvailabilitySetExistence: true,
		},
		{
			name: "returns AvailabilitySet name and true if AvailabilitySet is enabled for worker machine which is part of machine deployment",
			machineScope: MachineScope{

				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineDeploymentNameLabel: "foo-machine-deployment",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{},
			},
			wantAvailabilitySetName:      "cluster_foo-machine-deployment-as",
			wantAvailabilitySetExistence: true,
		},
		{
			name: "returns empty and false if machine is using spot instances",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineDeploymentNameLabel: "foo-machine-deployment",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					Spec: infrav1.AzureMachineSpec{
						SpotVMOptions: &infrav1.SpotVMOptions{MaxPrice: resource.NewQuantity(-1, resource.DecimalSI)},
					},
				},
			},
			wantAvailabilitySetName:      "",
			wantAvailabilitySetExistence: false,
		},
		{
			name: "returns AvailabilitySet name and true if AvailabilitySet is enabled for worker machine which is part of machine set",
			machineScope: MachineScope{

				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineSetNameLabel: "foo-machine-set",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{},
			},
			wantAvailabilitySetName:      "cluster_foo-machine-set-as",
			wantAvailabilitySetExistence: true,
		},
		{
			name: "returns AvailabilitySet name and true if AvailabilitySet is enabled for worker machine and machine deployment name takes precedence over machine set name",
			machineScope: MachineScope{

				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineDeploymentNameLabel: "foo-machine-deployment",
							clusterv1.MachineSetNameLabel:        "foo-machine-set",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{},
			},
			wantAvailabilitySetName:      "cluster_foo-machine-deployment-as",
			wantAvailabilitySetExistence: true,
		},
		{
			name: "returns empty and false if AvailabilitySet is enabled but worker machine is not part of machine deployment or machine set",
			machineScope: MachineScope{

				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{},
					},
				},
				AzureMachine: &infrav1.AzureMachine{},
			},
			wantAvailabilitySetName:      "",
			wantAvailabilitySetExistence: false,
		},
		{
			name: "returns empty and false if machine has failureDomain set",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineDeploymentNameLabel: "foo-machine-deployment",
						},
					},
					Spec: clusterv1.MachineSpec{
						FailureDomain: "1",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					Spec: infrav1.AzureMachineSpec{},
				},
			},
			wantAvailabilitySetName:      "",
			wantAvailabilitySetExistence: false,
		},
		{
			name: "returns empty and false if azureMachine has failureDomain set",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineDeploymentNameLabel: "foo-machine-deployment",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					Spec: infrav1.AzureMachineSpec{
						FailureDomain: ptr.To("1"),
					},
				},
			},
			wantAvailabilitySetName:      "",
			wantAvailabilitySetExistence: false,
		},
		{
			name: "returns empty and false if azureMachine has virtualMachineScaleSetID set",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						Status: infrav1.AzureClusterStatus{},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							clusterv1.MachineDeploymentNameLabel: "foo-machine-deployment",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					Spec: infrav1.AzureMachineSpec{
						VirtualMachineScaleSetID: ptr.To("/subscriptions/123/resourceGroups/my-rg/providers/Microsoft.Compute/virtualMachineScaleSets/my-vmss"),
					},
				},
			},
			wantAvailabilitySetName:      "",
			wantAvailabilitySetExistence: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAvailabilitySetName, gotAvailabilitySetExistence := tt.machineScope.AvailabilitySet()
			if gotAvailabilitySetName != tt.wantAvailabilitySetName {
				t.Errorf("AvailabilitySet() gotAvailabilitySetName = %v, wantAvailabilitySetName %v", gotAvailabilitySetName, tt.wantAvailabilitySetName)
			}
			if gotAvailabilitySetExistence != tt.wantAvailabilitySetExistence {
				t.Errorf("AvailabilitySet() gotAvailabilitySetExistence = %v, wantAvailabilitySetExistence %v", gotAvailabilitySetExistence, tt.wantAvailabilitySetExistence)
			}
		})
	}
}

func TestMachineScope_VMState(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         infrav1.ProvisioningState
	}{
		{
			name: "returns the VMState if present in AzureMachine status",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Status: infrav1.AzureMachineStatus{
						VMState: func() *infrav1.ProvisioningState {
							provisioningState := infrav1.Creating
							return &provisioningState
						}(),
					},
				},
			},
			want: infrav1.Creating,
		},
		{
			name: "returns empty if VMState is not present in AzureMachine status",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Status: infrav1.AzureMachineStatus{},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.machineScope.VMState(); got != tt.want {
				t.Errorf("VMState() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_GetVMImage(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	clusterMock := mock_azure.NewMockClusterScoper(mockCtrl)
	clusterMock.EXPECT().Location().AnyTimes()
	clusterMock.EXPECT().SubscriptionID().AnyTimes()
	clusterMock.EXPECT().CloudEnvironment().AnyTimes()
	clusterMock.EXPECT().Token().Return(&azidentity.DefaultAzureCredential{}).AnyTimes()
	svc := virtualmachineimages.Service{}

	tests := []struct {
		name         string
		machineScope MachineScope
		want         *infrav1.Image
		expectedErr  string
	}{
		{
			name: "returns AzureMachine image if present in the AzureMachine spec",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						Image: &infrav1.Image{
							ID: ptr.To("1"),
						},
					},
				},
			},
			want: &infrav1.Image{
				ID: ptr.To("1"),
			},
			expectedErr: "",
		},
		{
			name: "if no image is specified and os specified is windows, returns windows containerd image",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: clusterv1.MachineSpec{
						Version: "1.20.1",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: azure.WindowsOS,
						},
					},
				},
				ClusterScoper: clusterMock,
			},
			want: func() *infrav1.Image {
				image, _ := svc.GetDefaultWindowsImage(t.Context(), "", "1.20.1", "containerd", "")
				return image
			}(),
			expectedErr: "",
		},
		{
			name: "if no image is specified and os specified is windows with annotation dockershim, returns error",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: clusterv1.MachineSpec{
						Version: "1.22.1",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
						Annotations: map[string]string{
							"runtime": "dockershim",
						},
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: azure.WindowsOS,
						},
					},
				},
				ClusterScoper: clusterMock,
			},
			want: func() *infrav1.Image {
				image, _ := svc.GetDefaultWindowsImage(t.Context(), "", "1.22.1", "dockershim", "")
				return image
			}(),
			expectedErr: "unsupported runtime dockershim",
		},
		{
			name: "if no image is specified and os specified is windows with windowsServerVersion annotation set to 2019, returns error",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: clusterv1.MachineSpec{
						Version: "1.23.3",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
						Annotations: map[string]string{
							"windowsServerVersion": "windows-2019",
						},
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: azure.WindowsOS,
						},
					},
				},
				ClusterScoper: clusterMock,
			},
			want: func() *infrav1.Image {
				image, _ := svc.GetDefaultWindowsImage(t.Context(), "", "1.23.3", "", "windows-2019")
				return image
			}(),
			expectedErr: "",
		},
		{
			name: "if no image is specified and os specified is windows with windowsServerVersion annotation set to 2022, retrurns 2022 image",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: clusterv1.MachineSpec{
						Version: "1.23.3",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
						Annotations: map[string]string{
							"windowsServerVersion": "windows-2022",
						},
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							OSType: azure.WindowsOS,
						},
					},
				},
				ClusterScoper: clusterMock,
			},
			want: func() *infrav1.Image {
				image, _ := svc.GetDefaultWindowsImage(t.Context(), "", "1.23.3", "", "windows-2022")
				return image
			}(),
			expectedErr: "",
		},
		{
			name: "if no image and OS is specified, returns linux image",
			machineScope: MachineScope{
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: clusterv1.MachineSpec{
						Version: "1.20.1",
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
				},
				ClusterScoper: clusterMock,
			},
			want: func() *infrav1.Image {
				image, _ := svc.GetDefaultLinuxImage(t.Context(), "", "1.20.1")
				return image
			}(),
			expectedErr: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotImage, err := tt.machineScope.GetVMImage(t.Context())
			if (err == nil && tt.expectedErr != "") || (err != nil && tt.expectedErr != err.Error()) {
				t.Errorf("expected error %v, got %v", tt.expectedErr, err)
			}
			if !reflect.DeepEqual(gotImage, tt.want) {
				t.Errorf("GetVMImage(), gotImage = %v, wantImage %v", gotImage, tt.want)
			}
		})
	}
}

func TestMachineScope_NICSpecs(t *testing.T) {
	tests := []struct {
		name         string
		featureGate  featuregate.Feature
		machineScope MachineScope
		want         []azure.ResourceSpecGetter
	}{
		{
			name: "Node Machine with no NAT gateway and no public IP address",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
									BackendPool: infrav1.BackendPool{
										Name: "outbound-lb-outboundBackendPool",
									},
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{
							// clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "outbound-lb",
					PublicLBAddressPoolName:   "outbound-lb-outboundBackendPool",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     nil,
					DNSServers:                nil,
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Node Machine with no NAT gateway and no public IP address and SKU is in machine cache",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
									BackendPool: infrav1.BackendPool{
										Name: "outbound-lb-outboundBackendPool",
									},
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{
							// clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
				cache: &MachineCache{
					VMSKU: resourceskus.SKU{
						Name: ptr.To("Standard_D2v2"),
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "outbound-lb",
					PublicLBAddressPoolName:   "outbound-lb-outboundBackendPool",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     nil,
					DNSServers:                nil,
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU: &resourceskus.SKU{
						Name: ptr.To("Standard_D2v2"),
					},
					ClusterName: "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Node Machine with NAT gateway",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
										NatGateway: infrav1.NatGateway{
											NatGatewayClassSpec: infrav1.NatGatewayClassSpec{
												Name: "natgw",
											},
										},
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{
							// clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "",
					PublicLBAddressPoolName:   "",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     nil,
					DNSServers:                nil,
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Node Machine with public IP address",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
						AllocatePublicIP: true,
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{
							// clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "",
					PublicLBAddressPoolName:   "",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "pip-machine-name",
					AcceleratedNetworking:     nil,
					DNSServers:                nil,
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Control Plane Machine with private LB",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
									LoadBalancerClassSpec: infrav1.LoadBalancerClassSpec{
										Type: infrav1.Internal,
									},
									BackendPool: infrav1.BackendPool{
										Name: "api-lb-backendPool",
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "",
					PublicLBAddressPoolName:   "",
					PublicLBNATRuleName:       "",
					InternalLBName:            "api-lb",
					InternalLBAddressPoolName: "api-lb-backendPool",
					PublicIPName:              "",
					AcceleratedNetworking:     nil,
					DNSServers:                nil,
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Control Plane Machine with public LB",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
									BackendPool: infrav1.BackendPool{
										Name: "api-lb-backendPool",
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                    "machine-name-nic",
					ResourceGroup:           "my-rg",
					Location:                "westus",
					SubscriptionID:          "123",
					MachineName:             "machine-name",
					SubnetName:              "subnet1",
					IPConfigs:               []networkinterfaces.IPConfig{{}},
					VNetName:                "vnet1",
					VNetResourceGroup:       "rg1",
					PublicLBName:            "api-lb",
					PublicLBAddressPoolName: "api-lb-backendPool",
					PublicLBNATRuleName:     "machine-name",
					PublicIPName:            "",
					AcceleratedNetworking:   nil,
					DNSServers:              nil,
					IPv6Enabled:             false,
					EnableIPForwarding:      false,
					SKU:                     nil,
					ClusterName:             "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name:        "Control Plane Machine with public LB with feature gate API Server ILB enabled",
			featureGate: feature.APIServerILB,
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
									BackendPool: infrav1.BackendPool{
										Name: "api-lb-backendPool",
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "api-lb",
					PublicLBAddressPoolName:   "api-lb-backendPool",
					PublicLBNATRuleName:       "machine-name",
					InternalLBName:            "api-lb-internal",
					InternalLBAddressPoolName: "api-lb-backendPool-internal",
					PublicIPName:              "",
					AcceleratedNetworking:     nil,
					DNSServers:                nil,
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Control Plane Machine with public LB and Custom DNS Servers",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
									BackendPool: infrav1.BackendPool{
										Name: "api-lb-backendPool",
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
						DNSServers: []string{"123.123.123.123", "124.124.124.124"},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                    "machine-name-nic",
					ResourceGroup:           "my-rg",
					Location:                "westus",
					SubscriptionID:          "123",
					MachineName:             "machine-name",
					SubnetName:              "subnet1",
					IPConfigs:               []networkinterfaces.IPConfig{{}},
					VNetName:                "vnet1",
					VNetResourceGroup:       "rg1",
					PublicLBName:            "api-lb",
					PublicLBAddressPoolName: "api-lb-backendPool",
					PublicLBNATRuleName:     "machine-name",
					PublicIPName:            "",
					AcceleratedNetworking:   nil,
					DNSServers:              []string{"123.123.123.123", "124.124.124.124"},
					IPv6Enabled:             false,
					EnableIPForwarding:      false,
					SKU:                     nil,
					ClusterName:             "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name:        "Control Plane Machine with public LB and Custom DNS Servers with feature gate API Server ILB enabled",
			featureGate: feature.APIServerILB,
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
									BackendPool: infrav1.BackendPool{
										Name: "api-lb-backendPool",
									},
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{{
							SubnetName:       "subnet1",
							PrivateIPConfigs: 1,
						}},
						DNSServers: []string{"123.123.123.123", "124.124.124.124"},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
						Labels: map[string]string{
							clusterv1.MachineControlPlaneLabel: "true",
						},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "api-lb",
					PublicLBAddressPoolName:   "api-lb-backendPool",
					PublicLBNATRuleName:       "machine-name",
					InternalLBName:            "api-lb-internal",
					InternalLBAddressPoolName: "api-lb-backendPool-internal",
					PublicIPName:              "",
					AcceleratedNetworking:     nil,
					DNSServers:                []string{"123.123.123.123", "124.124.124.124"},
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: infrav1.Tags{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Node Machine with multiple Network Interfaces",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
									BackendPool: infrav1.BackendPool{
										Name: "outbound-lb-outboundBackendPool",
									},
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{
							{
								SubnetName:            "subnet1",
								AcceleratedNetworking: ptr.To(true),
								PrivateIPConfigs:      1,
							},
							{
								SubnetName:            "subnet2",
								AcceleratedNetworking: ptr.To(true),
								PrivateIPConfigs:      2,
							},
						},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic-0",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "outbound-lb",
					PublicLBAddressPoolName:   "outbound-lb-outboundBackendPool",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     ptr.To(true),
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: map[string]string{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic-1",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet2",
					IPConfigs:                 []networkinterfaces.IPConfig{{}, {}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "",
					PublicLBAddressPoolName:   "",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     ptr.To(true),
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: map[string]string{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Node Machine with multiple Network Interfaces and Public IP Allocation enabled",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID:       ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						AllocatePublicIP: true,
						NetworkInterfaces: []infrav1.NetworkInterface{
							{
								SubnetName:            "subnet1",
								AcceleratedNetworking: ptr.To(true),
								PrivateIPConfigs:      1,
							},
							{
								SubnetName:            "subnet2",
								AcceleratedNetworking: ptr.To(true),
								PrivateIPConfigs:      2,
							},
						},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic-0",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "",
					PublicLBAddressPoolName:   "",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "pip-machine-name",
					AcceleratedNetworking:     ptr.To(true),
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: map[string]string{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic-1",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet2",
					IPConfigs:                 []networkinterfaces.IPConfig{{}, {}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "",
					PublicLBAddressPoolName:   "",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     ptr.To(true),
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: map[string]string{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
		{
			name: "Node Machine with multiple IPConfigs",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					AzureClients: AzureClients{
						subscriptionID: "123",
					},
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "cluster",
							Namespace: "default",
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion: "cluster.x-k8s.io/v1beta1",
									Kind:       "Cluster",
									Name:       "cluster",
								},
							},
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
							AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
								Location: "westus",
							},
							NetworkSpec: infrav1.NetworkSpec{
								Vnet: infrav1.VnetSpec{
									Name:          "vnet1",
									ResourceGroup: "rg1",
								},
								Subnets: []infrav1.SubnetSpec{
									{
										SubnetClassSpec: infrav1.SubnetClassSpec{
											Role: infrav1.SubnetNode,
											Name: "subnet1",
										},
									},
								},
								APIServerLB: &infrav1.LoadBalancerSpec{
									Name: "api-lb",
								},
								NodeOutboundLB: &infrav1.LoadBalancerSpec{
									Name: "outbound-lb",
									BackendPool: infrav1.BackendPool{
										Name: "outbound-lb-outboundBackendPool",
									},
								},
							},
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
					Spec: infrav1.AzureMachineSpec{
						ProviderID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachines/machine-name"),
						NetworkInterfaces: []infrav1.NetworkInterface{
							{
								SubnetName:            "subnet1",
								AcceleratedNetworking: ptr.To(true),
								PrivateIPConfigs:      10,
							},
						},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "machine",
						Labels: map[string]string{},
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&networkinterfaces.NICSpec{
					Name:                      "machine-name-nic",
					ResourceGroup:             "my-rg",
					Location:                  "westus",
					SubscriptionID:            "123",
					MachineName:               "machine-name",
					SubnetName:                "subnet1",
					IPConfigs:                 []networkinterfaces.IPConfig{{}, {}, {}, {}, {}, {}, {}, {}, {}, {}},
					VNetName:                  "vnet1",
					VNetResourceGroup:         "rg1",
					PublicLBName:              "outbound-lb",
					PublicLBAddressPoolName:   "outbound-lb-outboundBackendPool",
					PublicLBNATRuleName:       "",
					InternalLBName:            "",
					InternalLBAddressPoolName: "",
					PublicIPName:              "",
					AcceleratedNetworking:     ptr.To(true),
					IPv6Enabled:               false,
					EnableIPForwarding:        false,
					SKU:                       nil,
					ClusterName:               "cluster",
					AdditionalTags: map[string]string{
						"kubernetes.io_cluster_cluster": "owned",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			if tt.featureGate == feature.APIServerILB {
				featuregatetesting.SetFeatureGateDuringTest(t, feature.Gates, tt.featureGate, true)
			}
			gotNicSpecs := tt.machineScope.NICSpecs()
			if !reflect.DeepEqual(gotNicSpecs, tt.want) {
				g.Expect(gotNicSpecs).To(BeEquivalentTo(tt.want))
				t.Errorf("NICSpecs(), gotNicSpecs = %s, want %s", specArrayToString(gotNicSpecs), specArrayToString(tt.want))
			}
		})
	}
}

func TestDiskSpecs(t *testing.T) {
	testcases := []struct {
		name         string
		machineScope MachineScope
		want         []azure.ResourceSpecGetter
	}{
		{
			name: "only os disk",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "my-azure-machine",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							DiskSizeGB: ptr.To[int32](30),
							OSType:     "Linux",
						},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&disks.DiskSpec{
					Name:          "my-azure-machine_OSDisk",
					ResourceGroup: "my-rg",
				},
			},
		},
		{
			name: "os and data disks",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "my-azure-machine",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							DiskSizeGB: ptr.To[int32](30),
							OSType:     "Linux",
						},
						DataDisks: []infrav1.DataDisk{
							{
								NameSuffix: "etcddisk",
							},
						},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&disks.DiskSpec{
					Name:          "my-azure-machine_OSDisk",
					ResourceGroup: "my-rg",
				},
				&disks.DiskSpec{
					Name:          "my-azure-machine_etcddisk",
					ResourceGroup: "my-rg",
				},
			},
		}, {
			name: "os and multiple data disks",
			machineScope: MachineScope{
				ClusterScoper: &ClusterScope{
					Cluster: &clusterv1.Cluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
					},
					AzureCluster: &infrav1.AzureCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name: "cluster",
						},
						Spec: infrav1.AzureClusterSpec{
							ResourceGroup: "my-rg",
						},
					},
				},
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "my-azure-machine",
					},
					Spec: infrav1.AzureMachineSpec{
						OSDisk: infrav1.OSDisk{
							DiskSizeGB: ptr.To[int32](30),
							OSType:     "Linux",
						},
						DataDisks: []infrav1.DataDisk{
							{
								NameSuffix: "etcddisk",
							},
							{
								NameSuffix: "otherdisk",
							},
						},
					},
				},
				Machine: &clusterv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine",
					},
				},
			},
			want: []azure.ResourceSpecGetter{
				&disks.DiskSpec{
					Name:          "my-azure-machine_OSDisk",
					ResourceGroup: "my-rg",
				},
				&disks.DiskSpec{
					Name:          "my-azure-machine_etcddisk",
					ResourceGroup: "my-rg",
				},
				&disks.DiskSpec{
					Name:          "my-azure-machine_otherdisk",
					ResourceGroup: "my-rg",
				},
			},
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			t.Parallel()
			result := tt.machineScope.DiskSpecs()
			g.Expect(result).To(BeEquivalentTo(tt.want))
		})
	}
}

func TestMachineScope_GetCapacityReservationGroupID(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns the entire capacity reservation group ID",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						CapacityReservationGroupID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/capacityReservationGroups/capacity-reservation-group-name"),
					},
				},
			},
			want: "azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/capacityReservationGroups/capacity-reservation-group-name",
		},
		{
			name: "returns empty if capacity reservation group ID is empty",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						CapacityReservationGroupID: ptr.To(""),
					},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.machineScope.GetCapacityReservationGroupID()
			if got != tt.want {
				t.Errorf("MachineScope.GetCapacityReservationGroupID() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_GetVirtualMachineScaleSetID(t *testing.T) {
	tests := []struct {
		name         string
		machineScope MachineScope
		want         string
	}{
		{
			name: "returns the virtual machine scale set ID without the provider prefix",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						VirtualMachineScaleSetID: ptr.To("azure:///subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-name"),
					},
				},
			},
			want: "/subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-name",
		},
		{
			name: "returns the virtual machine scale set ID without changes",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						VirtualMachineScaleSetID: ptr.To("/subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-name"),
					},
				},
			},
			want: "/subscriptions/1234-5678/resourceGroups/my-cluster/providers/Microsoft.Compute/virtualMachineScaleSets/vmss-name",
		},
		{
			name: "returns empty if virtual machine scale set ID is empty",
			machineScope: MachineScope{
				AzureMachine: &infrav1.AzureMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name: "machine-name",
					},
					Spec: infrav1.AzureMachineSpec{
						VirtualMachineScaleSetID: ptr.To(""),
					},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.machineScope.GetVirtualMachineScaleSetID()
			if got != tt.want {
				t.Errorf("MachineScope.GetVirtualMachineScaleSetID() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMachineScope_UpdatePutStatus(t *testing.T) {
	provisionErr := errors.New("OSProvisioningTimedOut")
	transientErr := azure.WithTransientError(errors.New("failed to get existing resource"), time.Minute)
	notDoneErr := azure.WithTransientError(azure.NewOperationNotDoneError(&infrav1.Future{
		Type:          infrav1.PutFuture,
		ResourceGroup: "my-rg",
		Name:          "my-vm",
	}), time.Minute)
	// throttledPutErr mimics what async.CreateOrUpdateResource returns for a 429
	// that outlived the SDK's retries: a plain-wrapped azcore.ResponseError that is
	// retryable but not (yet) wrapped as a ReconcileError.
	throttledPutErr := fmt.Errorf("failed to create or update resource my-rg/my-vm (service: virtualmachine): %w", &azcore.ResponseError{StatusCode: http.StatusTooManyRequests})
	// timeoutErr mimics a PUT that times out before a poller is available.
	timeoutErr := fmt.Errorf("failed to create or update resource my-rg/my-vm (service: virtualmachine): %w", context.DeadlineExceeded)
	// paramsErr mimics a pre-PUT parameter-construction failure from spec.Parameters.
	paramsErr := errors.New("failed to get desired parameters for resource my-rg/my-vm (service: virtualmachine): failed to generate OS Profile")
	vmDeletedErr := azure.VMDeletedError{ProviderID: "azure:///subscriptions/123/resourceGroups/my-rg/providers/Microsoft.Compute/virtualMachines/my-vm"}
	// wrappedVMDeletedErr mimics what async.CreateOrUpdateResource returns when
	// spec.Parameters reports that a previously provisioned VM was deleted.
	wrappedVMDeletedErr := fmt.Errorf("failed to get desired parameters for resource my-rg/my-vm (service: virtualmachine): %w", vmDeletedErr)

	tests := []struct {
		name         string
		condition    clusterv1beta1.ConditionType
		err          error
		wantStatus   corev1.ConditionStatus
		wantReason   string
		wantSeverity clusterv1beta1.ConditionSeverity
		wantMessage  string
	}{
		{
			name:        "VMRunning succeeded",
			condition:   infrav1.VMRunningCondition,
			wantStatus:  corev1.ConditionTrue,
			wantMessage: "",
		},
		{
			name:         "VMRunning operation not done",
			condition:    infrav1.VMRunningCondition,
			err:          notDoneErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.CreatingReason,
			wantSeverity: clusterv1beta1.ConditionSeverityInfo,
			wantMessage:  "virtualmachine creating or updating",
		},
		{
			name:         "VMRunning provisioning failed",
			condition:    infrav1.VMRunningCondition,
			err:          provisionErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.VMProvisionFailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: OSProvisioningTimedOut",
		},
		{
			name:         "VMRunning pre-PUT parameters failure is a provisioning failure",
			condition:    infrav1.VMRunningCondition,
			err:          paramsErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.VMProvisionFailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: " + paramsErr.Error(),
		},
		{
			name:         "VMRunning terminal error",
			condition:    infrav1.VMRunningCondition,
			err:          azure.WithTerminalError(provisionErr),
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.VMProvisionFailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: reconcile error that cannot be recovered occurred: OSProvisioningTimedOut. Object will not be requeued",
		},
		{
			name:         "VMRunning transient error keeps generic reason",
			condition:    infrav1.VMRunningCondition,
			err:          transientErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: failed to get existing resource. Object will be requeued after 1m0s",
		},
		{
			name:         "VMRunning throttled PUT keeps generic reason",
			condition:    infrav1.VMRunningCondition,
			err:          throttledPutErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: " + throttledPutErr.Error(),
		},
		{
			name:         "VMRunning timeout without poller keeps generic reason",
			condition:    infrav1.VMRunningCondition,
			err:          timeoutErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: " + timeoutErr.Error(),
		},
		{
			name:         "VMRunning VM deleted keeps generic reason",
			condition:    infrav1.VMRunningCondition,
			err:          vmDeletedErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: " + vmDeletedErr.Error(),
		},
		{
			name:         "VMRunning wrapped VM deleted keeps generic reason",
			condition:    infrav1.VMRunningCondition,
			err:          wrappedVMDeletedErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: " + wrappedVMDeletedErr.Error(),
		},
		{
			name:         "DisksReady failed keeps generic reason",
			condition:    infrav1.DisksReadyCondition,
			err:          provisionErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: OSProvisioningTimedOut",
		},
		{
			name:         "DisksReady transient error keeps generic reason",
			condition:    infrav1.DisksReadyCondition,
			err:          transientErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: failed to get existing resource. Object will be requeued after 1m0s",
		},
		{
			name:         "BootstrapSucceeded failed keeps generic reason",
			condition:    infrav1.BootstrapSucceededCondition,
			err:          provisionErr,
			wantStatus:   corev1.ConditionFalse,
			wantReason:   infrav1.FailedReason,
			wantSeverity: clusterv1beta1.ConditionSeverityError,
			wantMessage:  "virtualmachine failed to create or update. err: OSProvisioningTimedOut",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			m := &MachineScope{AzureMachine: &infrav1.AzureMachine{}}

			m.UpdatePutStatus(tt.condition, "virtualmachine", tt.err)

			c := v1beta1conditions.Get(m.AzureMachine, tt.condition)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Status).To(Equal(tt.wantStatus))
			g.Expect(c.Reason).To(Equal(tt.wantReason))
			g.Expect(c.Severity).To(Equal(tt.wantSeverity))
			g.Expect(c.Message).To(Equal(tt.wantMessage))
		})
	}
}

func TestMachineScope_PatchObjectReadySummary(t *testing.T) {
	const customCondition clusterv1beta1.ConditionType = "CustomReady"

	transientErr := azure.WithTransientError(errors.New("failed to get existing resource"), time.Minute)
	wrappedVMDeletedErr := fmt.Errorf("failed to get desired parameters for resource my-rg/my-vm (service: virtualmachine): %w",
		azure.VMDeletedError{ProviderID: "azure:///subscriptions/123/resourceGroups/my-rg/providers/Microsoft.Compute/virtualMachines/my-vm"})

	g := NewWithT(t)
	g.Expect(azure.IsTransientError(transientErr)).To(BeTrue())
	g.Expect(azure.IsTransientError(wrappedVMDeletedErr)).To(BeFalse())
	g.Expect(errors.As(wrappedVMDeletedErr, &azure.VMDeletedError{})).To(BeTrue())

	tests := []struct {
		name             string
		setup            func(m *MachineScope)
		wantReadyPresent bool
		wantStatus       corev1.ConditionStatus
		wantReason       string
		wantSeverity     clusterv1beta1.ConditionSeverity
		wantMessage      string
	}{
		{
			name: "VMRunning provisioning failure takes priority over another error",
			setup: func(m *MachineScope) {
				m.SetConditionFalse(infrav1.VMRunningCondition, infrav1.VMProvisionFailedReason, clusterv1beta1.ConditionSeverityError, "vm failed")
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.VMProvisionFailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "vm failed",
		},
		{
			name: "VMRunning provisioning failure takes priority over several other errors",
			setup: func(m *MachineScope) {
				m.SetConditionFalse(infrav1.VMRunningCondition, infrav1.VMProvisionFailedReason, clusterv1beta1.ConditionSeverityError, "vm failed")
				m.SetConditionFalse(infrav1.AvailabilitySetReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "availability set failed")
				m.SetConditionFalse(infrav1.BootstrapSucceededCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "bootstrap failed")
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
				m.SetConditionFalse(infrav1.NetworkInterfaceReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "nics failed")
				m.SetConditionFalse(customCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "custom failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.VMProvisionFailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "vm failed",
		},
		{
			name: "VMRunning generic failure does not become VMProvisionFailed",
			setup: func(m *MachineScope) {
				m.SetConditionFalse(infrav1.VMRunningCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "vm failed transiently")
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.FailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "vm failed transiently",
		},
		{
			name: "VMRunning transient error from UpdatePutStatus keeps generic reason",
			setup: func(m *MachineScope) {
				m.UpdatePutStatus(infrav1.VMRunningCondition, "virtualmachine", transientErr)
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.FailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "virtualmachine failed to create or update. err: " + transientErr.Error(),
		},
		{
			name: "VMRunning wrapped VMDeletedError from UpdatePutStatus keeps generic reason",
			setup: func(m *MachineScope) {
				m.UpdatePutStatus(infrav1.VMRunningCondition, "virtualmachine", wrappedVMDeletedErr)
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.FailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "virtualmachine failed to create or update. err: " + wrappedVMDeletedErr.Error(),
		},
		{
			name: "VMRunning healthy does not hide another failure",
			setup: func(m *MachineScope) {
				v1beta1conditions.MarkTrue(m.AzureMachine, infrav1.VMRunningCondition)
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.FailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "disks failed",
		},
		{
			name: "higher severity failure still wins over VMRunning",
			setup: func(m *MachineScope) {
				m.SetConditionFalse(infrav1.VMRunningCondition, infrav1.CreatingReason, clusterv1beta1.ConditionSeverityInfo, "vm creating")
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       infrav1.FailedReason,
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "disks failed",
		},
		{
			name: "custom condition failure is included in the summary",
			setup: func(m *MachineScope) {
				v1beta1conditions.MarkTrue(m.AzureMachine, infrav1.VMRunningCondition)
				v1beta1conditions.MarkTrue(m.AzureMachine, infrav1.DisksReadyCondition)
				m.SetConditionFalse(customCondition, "CustomFailed", clusterv1beta1.ConditionSeverityWarning, "custom failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       "CustomFailed",
			wantSeverity:     clusterv1beta1.ConditionSeverityWarning,
			wantMessage:      "custom failed",
		},
		{
			name: "without VMRunning, equal severity failures keep alphabetical priority",
			setup: func(m *MachineScope) {
				m.SetConditionFalse(infrav1.DisksReadyCondition, infrav1.FailedReason, clusterv1beta1.ConditionSeverityError, "disks failed")
				m.SetConditionFalse(customCondition, "CustomFailed", clusterv1beta1.ConditionSeverityError, "custom failed")
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionFalse,
			wantReason:       "CustomFailed",
			wantSeverity:     clusterv1beta1.ConditionSeverityError,
			wantMessage:      "custom failed",
		},
		{
			name: "all conditions healthy",
			setup: func(m *MachineScope) {
				v1beta1conditions.MarkTrue(m.AzureMachine, infrav1.VMRunningCondition)
				v1beta1conditions.MarkTrue(m.AzureMachine, infrav1.DisksReadyCondition)
				v1beta1conditions.MarkTrue(m.AzureMachine, customCondition)
			},
			wantReadyPresent: true,
			wantStatus:       corev1.ConditionTrue,
		},
		{
			name:             "no conditions",
			setup:            func(*MachineScope) {},
			wantReadyPresent: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			scheme := runtime.NewScheme()
			g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
			azureMachine := &infrav1.AzureMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "my-machine", Namespace: "default"},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(azureMachine).WithStatusSubresource(azureMachine).Build()
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(azureMachine), azureMachine)).To(Succeed())

			m, err := NewMachineScope(MachineScopeParams{
				Client:       c,
				Machine:      &clusterv1.Machine{},
				AzureMachine: azureMachine,
			})
			g.Expect(err).NotTo(HaveOccurred())

			tt.setup(m)
			wantConditions := len(m.AzureMachine.GetConditions())
			g.Expect(m.PatchObject(ctx)).To(Succeed())

			persisted := &infrav1.AzureMachine{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(azureMachine), persisted)).To(Succeed())

			ready := v1beta1conditions.Get(persisted, clusterv1beta1.ReadyCondition)
			if !tt.wantReadyPresent {
				g.Expect(ready).To(BeNil())
				g.Expect(persisted.GetConditions()).To(BeEmpty())
				return
			}
			// Ready is added on top of the conditions set by the test; none are dropped.
			g.Expect(persisted.GetConditions()).To(HaveLen(wantConditions + 1))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(tt.wantStatus))
			g.Expect(ready.Reason).To(Equal(tt.wantReason))
			g.Expect(ready.Severity).To(Equal(tt.wantSeverity))
			g.Expect(ready.Message).To(Equal(tt.wantMessage))
		})
	}
}
