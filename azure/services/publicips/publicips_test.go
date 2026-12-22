/*
Copyright 2020 The Kubernetes Authors.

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

package publicips

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/async/mock_async"
	"sigs.k8s.io/cluster-api-provider-azure/azure/services/publicips/mock_publicips"
	gomockinternal "sigs.k8s.io/cluster-api-provider-azure/internal/test/matchers/gomock"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
)

func init() {
	_ = clusterv1.AddToScheme(scheme.Scheme)
}

var (
	fakePublicIPSpec1 = PublicIPSpec{
		Name:           "my-publicip",
		ResourceGroup:  "my-rg",
		DNSName:        "fakedns.mydomain.io",
		IsIPv6:         false,
		ClusterName:    "my-cluster",
		Location:       "centralIndia",
		FailureDomains: []*string{ptr.To("failure-domain-id-1"), ptr.To("failure-domain-id-2"), ptr.To("failure-domain-id-3")},
		AdditionalTags: infrav1.Tags{
			"Name": "my-publicip-ipv6",
			"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
		},
	}
	fakePublicIPSpec2 = PublicIPSpec{
		Name:           "my-publicip-2",
		ResourceGroup:  "my-rg",
		DNSName:        "fakedns2-52959.uksouth.cloudapp.azure.com",
		IsIPv6:         false,
		ClusterName:    "my-cluster",
		Location:       "centralIndia",
		FailureDomains: []*string{ptr.To("failure-domain-id-1"), ptr.To("failure-domain-id-2"), ptr.To("failure-domain-id-3")},
		AdditionalTags: infrav1.Tags{
			"Name": "my-publicip-ipv6",
			"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
		},
	}
	fakePublicIPSpec3 = PublicIPSpec{
		Name:           "my-publicip-3",
		ResourceGroup:  "my-rg",
		DNSName:        "",
		IsIPv6:         false,
		ClusterName:    "my-cluster",
		Location:       "centralIndia",
		FailureDomains: []*string{ptr.To("failure-domain-id-1"), ptr.To("failure-domain-id-2"), ptr.To("failure-domain-id-3")},
		AdditionalTags: infrav1.Tags{
			"Name": "my-publicip-ipv6",
			"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
		},
	}
	fakePublicIPSpecIpv6 = PublicIPSpec{
		Name:           "my-publicip-ipv6",
		ResourceGroup:  "my-rg",
		DNSName:        "fakename.mydomain.io",
		IsIPv6:         true,
		ClusterName:    "my-cluster",
		Location:       "centralIndia",
		FailureDomains: []*string{ptr.To("failure-domain-id-1"), ptr.To("failure-domain-id-2"), ptr.To("failure-domain-id-3")},
		AdditionalTags: infrav1.Tags{
			"Name": "my-publicip-ipv6",
			"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": "owned",
			"foo": "bar",
		},
	}

	managedTags = armresources.TagsResource{
		Properties: &armresources.Tags{
			Tags: map[string]*string{
				"foo": ptr.To("bar"),
				"sigs.k8s.io_cluster-api-provider-azure_cluster_my-cluster": ptr.To("owned"),
			},
		},
	}

	unmanagedTags = armresources.TagsResource{
		Properties: &armresources.Tags{
			Tags: map[string]*string{
				"foo":       ptr.To("bar"),
				"something": ptr.To("else"),
			},
		},
	}

	internalError = &azcore.ResponseError{
		RawResponse: &http.Response{
			Body:       io.NopCloser(strings.NewReader("#: Internal Server Error: StatusCode=500")),
			StatusCode: http.StatusInternalServerError,
		},
	}
)

func TestReconcilePublicIP(t *testing.T) {
	testcases := []struct {
		name          string
		expectedError string
		expect        func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder)
	}{
		{
			name:          "noop if no public IPs",
			expectedError: "",
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{})
			},
		},
		{
			name:          "successfully create public IPs",
			expectedError: "",
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{&fakePublicIPSpec1, &fakePublicIPSpec2, &fakePublicIPSpec3, &fakePublicIPSpecIpv6})
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpec1, serviceName).Return(nil, nil)
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpec2, serviceName).Return(nil, nil)
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpec3, serviceName).Return(nil, nil)
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpecIpv6, serviceName).Return(nil, nil)
				s.UpdatePutStatus(infrav1.PublicIPsReadyCondition, serviceName, nil)
			},
		},
		{
			name:          "fail to create a public IP",
			expectedError: internalError.Error(),
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{&fakePublicIPSpec1, &fakePublicIPSpec2, &fakePublicIPSpec3, &fakePublicIPSpecIpv6})
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpec1, serviceName).Return(nil, nil)
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpec2, serviceName).Return(nil, nil)
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpec3, serviceName).Return(nil, internalError)
				r.CreateOrUpdateResource(gomockinternal.AContext(), &fakePublicIPSpecIpv6, serviceName).Return(nil, nil)
				s.UpdatePutStatus(infrav1.PublicIPsReadyCondition, serviceName, internalError)
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			scopeMock := mock_publicips.NewMockPublicIPScope(mockCtrl)
			tagsGetterMock := mock_async.NewMockTagsGetter(mockCtrl)
			reconcilerMock := mock_async.NewMockReconciler(mockCtrl)

			tc.expect(scopeMock.EXPECT(), tagsGetterMock.EXPECT(), reconcilerMock.EXPECT())

			s := &Service{
				Scope:      scopeMock,
				TagsGetter: tagsGetterMock,
				Reconciler: reconcilerMock,
			}

			err := s.Reconcile(t.Context())
			if tc.expectedError != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err).To(MatchError(tc.expectedError))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestDeletePublicIP(t *testing.T) {
	testcases := []struct {
		name          string
		expectedError string
		expect        func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder)
	}{
		{
			name:          "noop if no public IPs",
			expectedError: "",
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{})
			},
		},
		{
			name:          "successfully delete managed public IPs and ignore unmanaged public IPs",
			expectedError: "",
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{&fakePublicIPSpec1, &fakePublicIPSpec2, &fakePublicIPSpec3, &fakePublicIPSpecIpv6})

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec1.ResourceGroupName(), fakePublicIPSpec1.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpec1, serviceName).Return(nil)

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec2.ResourceGroupName(), fakePublicIPSpec2.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpec2, serviceName).Return(nil)

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec3.ResourceGroupName(), fakePublicIPSpec3.ResourceName())).Return(unmanagedTags, nil)
				s.ClusterName().Return("my-cluster")

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpecIpv6.ResourceGroupName(), fakePublicIPSpecIpv6.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpecIpv6, serviceName).Return(nil)

				s.UpdateDeleteStatus(infrav1.PublicIPsReadyCondition, serviceName, nil)
			},
		},
		{
			name:          "noop if no managed public IPs",
			expectedError: "",
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{&fakePublicIPSpec1, &fakePublicIPSpec2, &fakePublicIPSpec3, &fakePublicIPSpecIpv6})

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec1.ResourceGroupName(), fakePublicIPSpec1.ResourceName())).Return(unmanagedTags, nil)
				s.ClusterName().Return("my-cluster")

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec2.ResourceGroupName(), fakePublicIPSpec2.ResourceName())).Return(unmanagedTags, nil)
				s.ClusterName().Return("my-cluster")

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec3.ResourceGroupName(), fakePublicIPSpec3.ResourceName())).Return(unmanagedTags, nil)
				s.ClusterName().Return("my-cluster")

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpecIpv6.ResourceGroupName(), fakePublicIPSpecIpv6.ResourceName())).Return(unmanagedTags, nil)
				s.ClusterName().Return("my-cluster")
			},
		},
		{
			name:          "fail to delete managed public IP",
			expectedError: internalError.Error(),
			expect: func(s *mock_publicips.MockPublicIPScopeMockRecorder, m *mock_async.MockTagsGetterMockRecorder, r *mock_async.MockReconcilerMockRecorder) {
				s.DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
				s.PublicIPSpecs().Return([]azure.ResourceSpecGetter{&fakePublicIPSpec1, &fakePublicIPSpec2, &fakePublicIPSpec3, &fakePublicIPSpecIpv6})

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec1.ResourceGroupName(), fakePublicIPSpec1.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpec1, serviceName).Return(nil)

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec2.ResourceGroupName(), fakePublicIPSpec2.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpec2, serviceName).Return(nil)

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpec3.ResourceGroupName(), fakePublicIPSpec3.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpec3, serviceName).Return(internalError)

				s.SubscriptionID().Return("123")
				m.GetAtScope(gomockinternal.AContext(), azure.PublicIPID("123", fakePublicIPSpecIpv6.ResourceGroupName(), fakePublicIPSpecIpv6.ResourceName())).Return(managedTags, nil)
				s.ClusterName().Return("my-cluster")
				r.DeleteResource(gomockinternal.AContext(), &fakePublicIPSpecIpv6, serviceName).Return(nil)

				s.UpdateDeleteStatus(infrav1.PublicIPsReadyCondition, serviceName, internalError)
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			scopeMock := mock_publicips.NewMockPublicIPScope(mockCtrl)
			tagsGetterMock := mock_async.NewMockTagsGetter(mockCtrl)
			reconcilerMock := mock_async.NewMockReconciler(mockCtrl)

			scopeMock.EXPECT().CloudEnvironment().Return(azure.PublicCloudName).AnyTimes()
			tc.expect(scopeMock.EXPECT(), tagsGetterMock.EXPECT(), reconcilerMock.EXPECT())

			s := &Service{
				Scope:      scopeMock,
				TagsGetter: tagsGetterMock,
				Reconciler: reconcilerMock,
			}

			err := s.Delete(t.Context())
			if tc.expectedError != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err).To(MatchError(tc.expectedError))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestIsIPManagedAzureStackHubReadsTagsFromPublicIP(t *testing.T) {
	notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound}
	tests := []struct {
		name         string
		result       any
		getErr       error
		wantManaged  bool
		wantNotFound bool
	}{
		{
			name:        "owned value response is managed",
			result:      armnetwork.PublicIPAddress{Tags: managedTags.Properties.Tags},
			wantManaged: true,
		},
		{
			name:        "unowned pointer response is unmanaged",
			result:      &armnetwork.PublicIPAddress{Tags: unmanagedTags.Properties.Tags},
			wantManaged: false,
		},
		{
			name:        "missing tags are unmanaged",
			result:      armnetwork.PublicIPAddress{},
			wantManaged: false,
		},
		{
			name:         "not found remains an error for Delete to treat as unmanaged",
			getErr:       notFound,
			wantNotFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			scope := mock_publicips.NewMockPublicIPScope(ctrl)
			scope.EXPECT().CloudEnvironment().Return(azure.AzureStackCloudName).AnyTimes()
			if tt.getErr == nil {
				scope.EXPECT().ClusterName().Return("my-cluster")
			}
			getter := mock_async.NewMockGetter(ctrl)
			getter.EXPECT().Get(gomockinternal.AContext(), &fakePublicIPSpec1).Return(tt.result, tt.getErr)

			service := &Service{Scope: scope, Getter: getter}
			managed, err := service.isIPManaged(t.Context(), &fakePublicIPSpec1)
			if tt.wantNotFound {
				NewWithT(t).Expect(azure.ResourceNotFound(err)).To(BeTrue())
				NewWithT(t).Expect(managed).To(BeFalse())
				return
			}
			NewWithT(t).Expect(err).NotTo(HaveOccurred())
			NewWithT(t).Expect(managed).To(Equal(tt.wantManaged))
		})
	}
}

func TestDeletePublicIPAzureStackHubChecksOwnership(t *testing.T) {
	tests := []struct {
		name       string
		result     any
		getErr     error
		wantDelete bool
	}{
		{
			name:       "deletes an owned value response",
			result:     armnetwork.PublicIPAddress{Tags: managedTags.Properties.Tags},
			wantDelete: true,
		},
		{
			name:   "keeps an unowned pointer response",
			result: &armnetwork.PublicIPAddress{Tags: unmanagedTags.Properties.Tags},
		},
		{
			name:   "keeps a public IP without tags",
			result: armnetwork.PublicIPAddress{},
		},
		{
			name:   "keeps a public IP that was not found",
			getErr: &azcore.ResponseError{StatusCode: http.StatusNotFound},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			scope := mock_publicips.NewMockPublicIPScope(ctrl)
			scope.EXPECT().DefaultedAzureServiceReconcileTimeout().Return(reconciler.DefaultAzureServiceReconcileTimeout)
			scope.EXPECT().PublicIPSpecs().Return([]azure.ResourceSpecGetter{&fakePublicIPSpec1})
			scope.EXPECT().CloudEnvironment().Return(azure.AzureStackCloudName)
			if tt.getErr == nil {
				scope.EXPECT().ClusterName().Return("my-cluster")
			}

			getter := mock_async.NewMockGetter(ctrl)
			getter.EXPECT().Get(gomockinternal.AContext(), &fakePublicIPSpec1).Return(tt.result, tt.getErr)
			reconciler := mock_async.NewMockReconciler(ctrl)
			if tt.wantDelete {
				reconciler.EXPECT().DeleteResource(gomockinternal.AContext(), &fakePublicIPSpec1, serviceName).Return(nil)
				scope.EXPECT().UpdateDeleteStatus(infrav1.PublicIPsReadyCondition, serviceName, nil)
			}

			service := &Service{Scope: scope, Getter: getter, Reconciler: reconciler}
			NewWithT(t).Expect(service.Delete(t.Context())).NotTo(HaveOccurred())
		})
	}
}
