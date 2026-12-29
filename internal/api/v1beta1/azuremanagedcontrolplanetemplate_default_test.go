/*
Copyright The Kubernetes Authors.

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

package v1beta1

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
)

func TestDefaultVirtualNetworkTemplate(t *testing.T) {
	cases := []struct {
		name                 string
		controlPlaneTemplate *infrav1.AzureManagedControlPlaneTemplate
		outputTemplate       *infrav1.AzureManagedControlPlaneTemplate
	}{
		{
			name: "virtual network not specified",
			controlPlaneTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{},
				},
			},
			outputTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										CIDRBlock: DefaultAKSVnetCIDR,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "custom cidr block",
			controlPlaneTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										CIDRBlock: "10.0.0.16/24",
									},
								},
							},
						},
					},
				},
			},
			outputTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										CIDRBlock: "10.0.0.16/24",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, c := range cases {
		tc := c
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			setDefaultAzureManagedControlPlaneTemplateVirtualNetwork(logr.Discard(), tc.controlPlaneTemplate)
			if !reflect.DeepEqual(tc.controlPlaneTemplate, tc.outputTemplate) {
				expected, err := json.MarshalIndent(tc.outputTemplate, "", "\t")
				if err != nil {
					t.Fatal(err)
				}
				actual, err := json.MarshalIndent(tc.controlPlaneTemplate, "", "\t")
				if err != nil {
					t.Fatal(err)
				}
				t.Errorf("Expected %s, got %s", string(expected), string(actual))
			}
		})
	}
}

func TestDefaultSubnetTemplate(t *testing.T) {
	cases := []struct {
		name                 string
		controlPlaneTemplate *infrav1.AzureManagedControlPlaneTemplate
		outputTemplate       *infrav1.AzureManagedControlPlaneTemplate
	}{
		{
			name: "subnet not specified",
			controlPlaneTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{},
				},
			},
			outputTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										Subnet: infrav1.ManagedControlPlaneSubnet{
											Name:      "test-cluster-template",
											CIDRBlock: DefaultAKSNodeSubnetCIDR,
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "custom name",
			controlPlaneTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										Subnet: infrav1.ManagedControlPlaneSubnet{
											Name: "custom-subnet-name",
										},
									},
								},
							},
						},
					},
				},
			},
			outputTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										Subnet: infrav1.ManagedControlPlaneSubnet{
											Name:      "custom-subnet-name",
											CIDRBlock: DefaultAKSNodeSubnetCIDR,
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "custom cidr block",
			controlPlaneTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										Subnet: infrav1.ManagedControlPlaneSubnet{
											CIDRBlock: "10.0.0.16/24",
										},
									},
								},
							},
						},
					},
				},
			},
			outputTemplate: &infrav1.AzureManagedControlPlaneTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster-template",
				},
				Spec: infrav1.AzureManagedControlPlaneTemplateSpec{
					Template: infrav1.AzureManagedControlPlaneTemplateResource{
						Spec: infrav1.AzureManagedControlPlaneTemplateResourceSpec{
							AzureManagedControlPlaneClassSpec: infrav1.AzureManagedControlPlaneClassSpec{
								VirtualNetwork: infrav1.ManagedControlPlaneVirtualNetwork{
									ManagedControlPlaneVirtualNetworkClassSpec: infrav1.ManagedControlPlaneVirtualNetworkClassSpec{
										Subnet: infrav1.ManagedControlPlaneSubnet{
											Name:      "test-cluster-template",
											CIDRBlock: "10.0.0.16/24",
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, c := range cases {
		tc := c
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			setDefaultAzureManagedControlPlaneTemplateSubnet(tc.controlPlaneTemplate)
			if !reflect.DeepEqual(tc.controlPlaneTemplate, tc.outputTemplate) {
				expected, err := json.MarshalIndent(tc.outputTemplate, "", "\t")
				if err != nil {
					t.Fatal(err)
				}
				actual, err := json.MarshalIndent(tc.controlPlaneTemplate, "", "\t")
				if err != nil {
					t.Fatal(err)
				}
				t.Errorf("Expected %s, got %s", string(expected), string(actual))
			}
		})
	}
}

func TestSetDefault(t *testing.T) {
	g := NewGomegaWithT(t)

	type Struct struct{ name string }

	var s *Struct
	SetZeroPointerDefault(&s, &Struct{"hello"})
	g.Expect(s.name).To(Equal("hello"))
	SetZeroPointerDefault(&s, &Struct{"world"})
	g.Expect(s.name).To(Equal("hello"))

	r := &Struct{}
	SetZeroPointerDefault(&r, &Struct{"a name"})
	g.Expect(r.name).To(BeEmpty())
	SetZeroPointerDefault(&r.name, "hello")
	g.Expect(r.name).To(Equal("hello"))
	SetZeroPointerDefault(&r.name, "world")
	g.Expect(r.name).To(Equal("hello"))

	str := ""
	SetZeroPointerDefault(&str, "a string")
	g.Expect(str).To(Equal("a string"))
	SetZeroPointerDefault(&str, "another string")
	g.Expect(str).To(Equal("a string"))
}
