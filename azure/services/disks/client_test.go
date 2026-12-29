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

package disks

import (
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/mock_azure"
)

func TestClientOptionsAzureStackHubUsesSupportedDiskAPIVersion(t *testing.T) {
	g := NewWithT(t)
	ctrl := gomock.NewController(t)
	authorizer := mock_azure.NewMockAuthorizer(ctrl)
	cloudConfig := cloud.Configuration{
		ActiveDirectoryAuthorityHost: "https://login.ash.example.com/",
		Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
			cloud.ResourceManager: {
				Endpoint: "https://management.ash.example.com/",
				Audience: "https://management.ash.example.com/",
			},
		},
	}
	authorizer.EXPECT().CloudEnvironment().Return(azure.AzureStackCloudName).AnyTimes()
	authorizer.EXPECT().CloudConfiguration().Return(cloudConfig).AnyTimes()

	opts, err := clientOptions(authorizer)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(opts.Cloud).To(Equal(cloudConfig))
	g.Expect(opts.APIVersion).To(Equal("2018-06-01"))
}
