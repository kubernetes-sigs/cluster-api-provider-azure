/*
Copyright 2026 The Kubernetes Authors.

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

package converters

import (
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v4"
	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
)

func TestSecurityRuleToSDK(t *testing.T) {
	tests := []struct {
		name string
		rule infrav1.SecurityRule
		want *armnetwork.SecurityRule
	}{
		{
			name: "inbound TCP allow rule",
			rule: infrav1.SecurityRule{
				Name:             "allow_ssh",
				Description:      "Allow SSH",
				Protocol:         infrav1.SecurityGroupProtocolTCP,
				Direction:        infrav1.SecurityRuleDirectionInbound,
				Priority:         2200,
				SourcePorts:      ptr.To("*"),
				DestinationPorts: ptr.To("22"),
				Source:           ptr.To("*"),
				Destination:      ptr.To("*"),
				Action:           infrav1.SecurityRuleActionAllow,
			},
			want: &armnetwork.SecurityRule{
				Name: ptr.To("allow_ssh"),
				Properties: &armnetwork.SecurityRulePropertiesFormat{
					Description:              ptr.To("Allow SSH"),
					SourceAddressPrefix:      ptr.To("*"),
					SourcePortRange:          ptr.To("*"),
					DestinationAddressPrefix: ptr.To("*"),
					DestinationPortRange:     ptr.To("22"),
					Access:                   ptr.To(armnetwork.SecurityRuleAccessAllow),
					Priority:                 ptr.To[int32](2200),
					Protocol:                 ptr.To(armnetwork.SecurityRuleProtocolTCP),
					Direction:                ptr.To(armnetwork.SecurityRuleDirectionInbound),
				},
			},
		},
		{
			name: "outbound UDP deny rule with multiple sources",
			rule: infrav1.SecurityRule{
				Name:             "deny_dns",
				Description:      "Deny DNS",
				Protocol:         infrav1.SecurityGroupProtocolUDP,
				Direction:        infrav1.SecurityRuleDirectionOutbound,
				Priority:         100,
				SourcePorts:      ptr.To("*"),
				DestinationPorts: ptr.To("53"),
				Sources:          []*string{ptr.To("10.0.0.0/16"), ptr.To("10.1.0.0/16")},
				Destination:      ptr.To("Internet"),
				Action:           infrav1.SecurityRuleActionDeny,
			},
			want: &armnetwork.SecurityRule{
				Name: ptr.To("deny_dns"),
				Properties: &armnetwork.SecurityRulePropertiesFormat{
					Description:              ptr.To("Deny DNS"),
					SourceAddressPrefixes:    []*string{ptr.To("10.0.0.0/16"), ptr.To("10.1.0.0/16")},
					SourcePortRange:          ptr.To("*"),
					DestinationAddressPrefix: ptr.To("Internet"),
					DestinationPortRange:     ptr.To("53"),
					Access:                   ptr.To(armnetwork.SecurityRuleAccessDeny),
					Priority:                 ptr.To[int32](100),
					Protocol:                 ptr.To(armnetwork.SecurityRuleProtocolUDP),
					Direction:                ptr.To(armnetwork.SecurityRuleDirectionOutbound),
				},
			},
		},
		{
			name: "inbound rule for all protocols",
			rule: infrav1.SecurityRule{
				Name:      "allow_all",
				Protocol:  infrav1.SecurityGroupProtocolAll,
				Direction: infrav1.SecurityRuleDirectionInbound,
				Priority:  4000,
				Action:    infrav1.SecurityRuleActionAllow,
			},
			want: &armnetwork.SecurityRule{
				Name: ptr.To("allow_all"),
				Properties: &armnetwork.SecurityRulePropertiesFormat{
					Description: ptr.To(""),
					Access:      ptr.To(armnetwork.SecurityRuleAccessAllow),
					Priority:    ptr.To[int32](4000),
					Protocol:    ptr.To(armnetwork.SecurityRuleProtocolAsterisk),
					Direction:   ptr.To(armnetwork.SecurityRuleDirectionInbound),
				},
			},
		},
		{
			name: "outbound ICMP rule",
			rule: infrav1.SecurityRule{
				Name:      "allow_icmp",
				Protocol:  infrav1.SecurityGroupProtocolICMP,
				Direction: infrav1.SecurityRuleDirectionOutbound,
				Priority:  300,
				Action:    infrav1.SecurityRuleActionAllow,
			},
			want: &armnetwork.SecurityRule{
				Name: ptr.To("allow_icmp"),
				Properties: &armnetwork.SecurityRulePropertiesFormat{
					Description: ptr.To(""),
					Access:      ptr.To(armnetwork.SecurityRuleAccessAllow),
					Priority:    ptr.To[int32](300),
					Protocol:    ptr.To(armnetwork.SecurityRuleProtocolIcmp),
					Direction:   ptr.To(armnetwork.SecurityRuleDirectionOutbound),
				},
			},
		},
		{
			name: "unknown protocol and direction are left unset",
			rule: infrav1.SecurityRule{
				Name:      "unknown",
				Protocol:  infrav1.SecurityGroupProtocol("Esp"),
				Direction: infrav1.SecurityRuleDirection("Sideways"),
				Action:    infrav1.SecurityRuleActionDeny,
			},
			want: &armnetwork.SecurityRule{
				Name: ptr.To("unknown"),
				Properties: &armnetwork.SecurityRulePropertiesFormat{
					Description: ptr.To(""),
					Access:      ptr.To(armnetwork.SecurityRuleAccessDeny),
					Priority:    ptr.To[int32](0),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(SecurityRuleToSDK(tt.rule)).To(Equal(tt.want))
		})
	}
}
