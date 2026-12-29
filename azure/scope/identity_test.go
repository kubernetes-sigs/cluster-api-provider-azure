/*
Copyright 2021 The Kubernetes Authors.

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
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/mock_azure"
)

func TestAllowedNamespaces(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	tests := []struct {
		name             string
		identity         *infrav1.AzureClusterIdentity
		clusterNamespace string
		expected         bool
	}{
		{
			name: "allow any cluster namespace when empty",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{},
				},
			},
			clusterNamespace: "default",
			expected:         true,
		},
		{
			name: "no namespaces allowed when list is empty",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{
						NamespaceList: []string{},
					},
				},
			},
			clusterNamespace: "default",
			expected:         false,
		},
		{
			name: "allow cluster with namespace in list",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{
						NamespaceList: []string{"namespace24", "namespace32"},
					},
				},
			},
			clusterNamespace: "namespace24",
			expected:         true,
		},
		{
			name: "don't allow cluster with namespace not in list",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{
						NamespaceList: []string{"namespace24", "namespace32"},
					},
				},
			},
			clusterNamespace: "namespace8",
			expected:         false,
		},
		{
			name: "allow cluster when namespace has selector with matching label",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"c": "d"},
						},
					},
				},
			},
			clusterNamespace: "namespace8",
			expected:         true,
		},
		{
			name: "don't allow cluster when namespace has selector with different label",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"x": "y"},
						},
					},
				},
			},
			clusterNamespace: "namespace8",
			expected:         false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "namespace8",
					Labels: map[string]string{"c": "d"},
				},
			}
			initObjects := []runtime.Object{tc.identity, fakeNamespace}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(initObjects...).Build()

			actual := IsClusterNamespaceAllowed(t.Context(), fakeClient, tc.identity.Spec.AllowedNamespaces, tc.clusterNamespace)
			g.Expect(actual).To(Equal(tc.expected))
		})
	}
}

func TestHasClientSecret(t *testing.T) {
	tests := []struct {
		name     string
		identity *infrav1.AzureClusterIdentity
		want     bool
	}{
		{
			name: "user assigned identity",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type: infrav1.UserAssignedMSI,
				},
			},
			want: false,
		},
		{
			name: "service principal with secret",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:         infrav1.ServicePrincipal,
					ClientSecret: corev1.SecretReference{Name: "my-client-secret"},
				},
			},
			want: true,
		},
		{
			name: "service principal with certificate",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type: infrav1.ServicePrincipalCertificate,
				},
			},
			want: true,
		},
		{
			name: "service principal with certificate path",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipalCertificate,
					CertPath: "something",
				},
			},
			want: false,
		},
		{
			name: "manual service principal",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:         infrav1.ManualServicePrincipal,
					ClientSecret: corev1.SecretReference{Name: "my-client-secret"},
				},
			},
			want: true,
		},
		{
			name: "azure cli",
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type: infrav1.AzureCLI,
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &AzureCredentialsProvider{
				Identity: tt.identity,
			}
			if got := p.hasClientSecret(); got != tt.want {
				t.Errorf("AzureCredentialsProvider.hasClientSecret() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetTokenCredential(t *testing.T) {
	// spec.certPath is only read inside an operator-allowed directory.
	certDir := t.TempDir()
	testCertPath := filepath.Join(certDir, "certificate")
	certContent, err := os.ReadFile("../../test/setup/certificate")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testCertPath, certContent, 0o600); err != nil { //nolint:gosec // path is under t.TempDir()
		t.Fatal(err)
	}
	setTestIdentityCertDirs(t, certDir)
	// spec.userAssignedIdentityCredentialsPath is only honored inside an
	// operator-allowed directory. The cache is mocked, so the file is not read.
	credsDir := t.TempDir()
	testCredsPath := filepath.Join(credsDir, "credentials.json")
	setTestIdentityCredentialsDirs(t, credsDir)

	tests := []struct {
		name                         string
		cluster                      *infrav1.AzureCluster
		secret                       *corev1.Secret
		identity                     *infrav1.AzureClusterIdentity
		ActiveDirectoryAuthorityHost string
		cacheExpect                  func(*mock_azure.MockCredentialCache)
	}{
		{
			name: "workload identity",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.WorkloadIdentity,
					ClientID: fakeClientID,
					TenantID: fakeTenantID,
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreWorkloadIdentity(gomock.Cond(func(opts *azidentity.WorkloadIdentityCredentialOptions) bool {
					// ignore tracing provider
					return opts.TenantID == fakeTenantID &&
						opts.ClientID == fakeClientID &&
						opts.TokenFilePath == GetProjectedTokenPath() &&
						!opts.DisableInstanceDiscovery
				}))
			},
		},
		{
			name: "workload identity in air-gapped cloud disables instance discovery",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.WorkloadIdentity,
					ClientID: fakeClientID,
					TenantID: fakeTenantID,
				},
			},
			ActiveDirectoryAuthorityHost: "https://login.microsoftonline.ussec.example",
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreWorkloadIdentity(gomock.Cond(func(opts *azidentity.WorkloadIdentityCredentialOptions) bool {
					return opts.DisableInstanceDiscovery &&
						opts.ClientOptions.Cloud.ActiveDirectoryAuthorityHost == "https://login.microsoftonline.ussec.example"
				}))
			},
		},
		{
			name: "manual service principal",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ManualServicePrincipal,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					ClientSecret: corev1.SecretReference{
						Name: "test-identity-secret",
					},
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-identity-secret",
				},
				Data: map[string][]byte{
					"clientSecret": []byte("fooSecret"),
				},
			},
			ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com",
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientSecret(fakeTenantID, fakeClientID, "fooSecret", gomock.Cond(func(opts *azidentity.ClientSecretCredentialOptions) bool {
					// ignore tracing provider
					return reflect.DeepEqual(opts.ClientOptions.Cloud, cloud.Configuration{
						ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com",
						Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
							cloud.ResourceManager: {
								Audience: "",
								Endpoint: "",
							},
						},
					})
				}))
			},
		},
		{
			name: "service principal",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipal,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					ClientSecret: corev1.SecretReference{
						Name: "test-identity-secret",
					},
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-identity-secret",
				},
				Data: map[string][]byte{
					"clientSecret": []byte("fooSecret"),
				},
			},
			ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com",
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientSecret(fakeTenantID, fakeClientID, "fooSecret", gomock.Cond(func(opts *azidentity.ClientSecretCredentialOptions) bool {
					// ignore tracing provider
					return reflect.DeepEqual(opts.ClientOptions.Cloud, cloud.Configuration{
						ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com",
						Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
							cloud.ResourceManager: {
								Audience: "",
								Endpoint: "",
							},
						},
					})
				}))
			},
		},
		{
			name: "service principal certificate",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipalCertificate,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					ClientSecret: corev1.SecretReference{
						Name: "test-identity-secret",
					},
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-identity-secret",
				},
				Data: map[string][]byte{
					"clientSecret": []byte("fooSecret"),
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("fooSecret"), gomock.Nil(), gomock.Any())
			},
		},
		{
			name: "service principal certificate with certificate and password keys",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipalCertificate,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					ClientSecret: corev1.SecretReference{
						Name: "test-identity-secret",
					},
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-identity-secret",
				},
				Data: map[string][]byte{
					"certificate": []byte("fooCertificate"),
					"password":    []byte("fooPassword"),
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("fooCertificate"), []byte("fooPassword"), gomock.Any())
			},
		},
		{
			name: "service principal certificate with certificate key and no password",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipalCertificate,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					ClientSecret: corev1.SecretReference{
						Name: "test-identity-secret",
					},
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-identity-secret",
				},
				Data: map[string][]byte{
					"certificate": []byte("fooCertificate"),
					"password":    []byte(""),
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("fooCertificate"), gomock.Nil(), gomock.Any())
			},
		},
		{
			name: "service principal certificate keeps preferring the clientSecret key",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipalCertificate,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					ClientSecret: corev1.SecretReference{
						Name: "test-identity-secret",
					},
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-identity-secret",
				},
				Data: map[string][]byte{
					"clientSecret": []byte("fooSecret"),
					"certificate":  []byte("fooCertificate"),
					"password":     []byte("fooPassword"),
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("fooSecret"), gomock.Nil(), gomock.Any())
			},
		},
		{
			name: "service principal certificate with certificate filepath",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipalCertificate,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
					CertPath: testCertPath,
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, certContent, gomock.Nil(), gomock.Any())
			},
		},
		{
			name: "user-assigned identity",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.UserAssignedMSI,
					TenantID: fakeTenantID,
					ClientID: fakeClientID,
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreManagedIdentity(gomock.Cond(func(opts *azidentity.ManagedIdentityCredentialOptions) bool {
					// ignore tracing provider
					return opts.ID == azidentity.ClientID(fakeClientID)
				}))
			},
		},
		{
			name: "UserAssignedIdentityCredential",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:                                     infrav1.UserAssignedIdentityCredential,
					UserAssignedIdentityCredentialsPath:      testCredsPath,
					UserAssignedIdentityCredentialsCloudType: "public",
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				ctx := context.Background()
				credsPath := testCredsPath
				clientOptions := azcore.ClientOptions{
					Cloud: cloud.Configuration{
						ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com/",
						Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
							cloud.ResourceManager: {
								Audience: "https://management.core.windows.net/",
								Endpoint: "https://management.azure.com",
							},
						},
					},
				}
				cache.EXPECT().GetOrStoreUserAssignedManagedIdentityCredentials(ctx, credsPath, gomock.Cond(func(opts azcore.ClientOptions) bool {
					return opts.Cloud.ActiveDirectoryAuthorityHost == clientOptions.Cloud.ActiveDirectoryAuthorityHost &&
						opts.Cloud.Services[cloud.ResourceManager].Audience == clientOptions.Cloud.Services[cloud.ResourceManager].Audience &&
						opts.Cloud.Services[cloud.ResourceManager].Endpoint == clientOptions.Cloud.Services[cloud.ResourceManager].Endpoint
				}), gomock.Any())
			},
		},
		{
			name: "azure cli",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:              infrav1.AzureCLI,
					TenantID:          fakeTenantID,
					AllowedNamespaces: &infrav1.AllowedNamespaces{},
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreAzureCLI(gomock.Cond(func(opts *azidentity.AzureCLICredentialOptions) bool {
					return opts != nil && opts.TenantID == fakeTenantID && opts.Subscription == ""
				}))
			},
		},
		{
			name: "azure cli prefers cluster subscription over tenant",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						SubscriptionID: "sub-123",
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:              infrav1.AzureCLI,
					TenantID:          fakeTenantID,
					AllowedNamespaces: &infrav1.AllowedNamespaces{},
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreAzureCLI(gomock.Cond(func(opts *azidentity.AzureCLICredentialOptions) bool {
					return opts != nil && opts.Subscription == "sub-123" && opts.TenantID == ""
				}))
			},
		},
		{
			name: "azure cli without tenant id",
			cluster: &infrav1.AzureCluster{
				Spec: infrav1.AzureClusterSpec{
					AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
						IdentityRef: &corev1.ObjectReference{
							Kind: infrav1.AzureClusterIdentityKind,
						},
					},
				},
			},
			identity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:              infrav1.AzureCLI,
					AllowedNamespaces: &infrav1.AllowedNamespaces{},
				},
			},
			cacheExpect: func(cache *mock_azure.MockCredentialCache) {
				cache.EXPECT().GetOrStoreAzureCLI(gomock.Cond(func(opts *azidentity.AzureCLICredentialOptions) bool {
					return opts != nil && opts.TenantID == "" && opts.Subscription == ""
				}))
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			initObjects := []runtime.Object{tt.cluster}
			if tt.identity != nil {
				identity := tt.identity.DeepCopy()
				// These cases exercise credential creation for an identity that allows the cluster
				// namespace; allowedNamespaces enforcement is covered by TestNewAzureCredentialsProviderAllowedNamespaces.
				if identity.Spec.AllowedNamespaces == nil {
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}
				initObjects = append(initObjects, identity)
			}
			if tt.secret != nil {
				initObjects = append(initObjects, tt.secret)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(initObjects...).Build()

			mockCtrl := gomock.NewController(t)
			cache := mock_azure.NewMockCredentialCache(mockCtrl)
			tt.cacheExpect(cache)

			provider, err := NewAzureCredentialsProvider(t.Context(), cache, fakeClient, tt.cluster.Spec.IdentityRef, "")
			g.Expect(err).NotTo(HaveOccurred())
			_, err = provider.GetTokenCredential(t.Context(), "", tt.ActiveDirectoryAuthorityHost, "", tt.cluster.Spec.SubscriptionID)
			g.Expect(err).NotTo(HaveOccurred())
		})
	}
}

// setTestIdentityCertDirs sets the process-wide certPath allowlist for one
// test. Tests that call it must not run in parallel with each other.
func setTestIdentityCertDirs(t *testing.T, dirs ...string) {
	t.Helper()
	if err := azure.SetIdentityCertPathAllowedDirs(dirs); err != nil {
		t.Fatalf("SetIdentityCertPathAllowedDirs(%v): %v", dirs, err)
	}
	t.Cleanup(func() { _ = azure.SetIdentityCertPathAllowedDirs(nil) })
}

// TestGetTokenCredentialCertPathNotAllowed covers AzureClusterIdentity objects
// stored without admission (built directly in the fake client): a certPath
// outside the allowed directories must fail before the file is read.
func TestGetTokenCredentialCertPathNotAllowed(t *testing.T) {
	const secretContent = "manager-readable-secret-content"
	outsideDir := t.TempDir()
	outsidePath := filepath.Join(outsideDir, "token")
	if err := os.WriteFile(outsidePath, []byte(secretContent), 0o600); err != nil {
		t.Fatal(err)
	}
	allowedDir := t.TempDir()

	tests := []struct {
		name        string
		allowedDirs []string
		certPath    string
	}{
		{name: "certPath disabled by default", certPath: outsidePath},
		{name: "certPath outside the allowed dir", allowedDirs: []string{allowedDir}, certPath: outsidePath},
		{name: "certPath traversing out of the allowed dir", allowedDirs: []string{allowedDir}, certPath: allowedDir + "/../" + filepath.Base(outsideDir) + "/token"},
		{name: "relative certPath", allowedDirs: []string{allowedDir}, certPath: "token"},
	}

	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			setTestIdentityCertDirs(t, tt.allowedDirs...)

			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: "cert-identity", Namespace: "default"},
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:              infrav1.ServicePrincipalCertificate,
					TenantID:          fakeTenantID,
					ClientID:          fakeClientID,
					CertPath:          tt.certPath,
					AllowedNamespaces: &infrav1.AllowedNamespaces{},
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(identity).Build()

			// No cache calls are expected: the credential must not be built from the file.
			cache := mock_azure.NewMockCredentialCache(gomock.NewController(t))

			provider, err := NewAzureCredentialsProvider(t.Context(), cache, fakeClient, &corev1.ObjectReference{Name: identity.Name, Namespace: identity.Namespace}, "default")
			g.Expect(err).NotTo(HaveOccurred())
			cred, err := provider.GetTokenCredential(t.Context(), "", "", "", "")
			g.Expect(cred).To(BeNil())
			g.Expect(errors.Is(err, azure.ErrCertPathNotAllowed)).To(BeTrue(), "got %v", err)
			g.Expect(err.Error()).NotTo(ContainSubstring(secretContent))
		})
	}
}

// setTestIdentityCredentialsDirs sets the process-wide
// userAssignedIdentityCredentialsPath allowlist for one test. Tests that call
// it must not run in parallel with each other.
func setTestIdentityCredentialsDirs(t *testing.T, dirs ...string) {
	t.Helper()
	if err := azure.SetIdentityCredentialsPathAllowedDirs(dirs); err != nil {
		t.Fatalf("SetIdentityCredentialsPathAllowedDirs(%v): %v", dirs, err)
	}
	t.Cleanup(func() { _ = azure.SetIdentityCredentialsPathAllowedDirs(nil) })
}

// TestGetTokenCredentialCredentialsPathNotAllowed covers AzureClusterIdentity
// objects stored without admission (built directly in the fake client): a
// userAssignedIdentityCredentialsPath outside the allowed directories must
// fail before the cache is asked for a credential, so neither a credential
// cached for another identity nor the file itself is used.
func TestGetTokenCredentialCredentialsPathNotAllowed(t *testing.T) {
	outsideDir := t.TempDir()
	outsidePath := filepath.Join(outsideDir, "credentials.json")
	allowedDir := t.TempDir()
	certDir := t.TempDir()

	tests := []struct {
		name        string
		allowedDirs []string
		certDirs    []string
		credsPath   string
	}{
		{name: "disabled by default", credsPath: outsidePath},
		{name: "outside the allowed dir", allowedDirs: []string{allowedDir}, credsPath: outsidePath},
		{name: "traversing out of the allowed dir", allowedDirs: []string{allowedDir}, credsPath: allowedDir + "/../" + filepath.Base(outsideDir) + "/credentials.json"},
		{name: "relative path", allowedDirs: []string{allowedDir}, credsPath: "credentials.json"},
		{name: "empty path", allowedDirs: []string{allowedDir}, credsPath: ""},
		{name: "inside a certPath dir", allowedDirs: []string{allowedDir}, certDirs: []string{certDir}, credsPath: filepath.Join(certDir, "credentials.json")},
	}

	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			setTestIdentityCredentialsDirs(t, tt.allowedDirs...)
			setTestIdentityCertDirs(t, tt.certDirs...)

			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: "uai-identity", Namespace: "default"},
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:                                infrav1.UserAssignedIdentityCredential,
					UserAssignedIdentityCredentialsPath: tt.credsPath,
					AllowedNamespaces:                   &infrav1.AllowedNamespaces{},
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(identity).Build()

			// No cache calls are expected.
			cache := mock_azure.NewMockCredentialCache(gomock.NewController(t))

			provider, err := NewAzureCredentialsProvider(t.Context(), cache, fakeClient, &corev1.ObjectReference{Name: identity.Name, Namespace: identity.Namespace}, "default")
			g.Expect(err).NotTo(HaveOccurred())
			cred, err := provider.GetTokenCredential(t.Context(), "", "", "", "")
			g.Expect(cred).To(BeNil())
			g.Expect(errors.Is(err, azure.ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", err)
		})
	}
}

func TestNewAzureCredentialsProviderAzureCLIAllowedNamespaces(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	identity := &infrav1.AzureClusterIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "cli-identity", Namespace: "identity-ns"},
		Spec: infrav1.AzureClusterIdentitySpec{
			Type: infrav1.AzureCLI,
			AllowedNamespaces: &infrav1.AllowedNamespaces{
				NamespaceList: []string{"other-ns"},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(identity).Build()

	_, err := NewAzureCredentialsProvider(
		t.Context(),
		nil,
		kubeClient,
		&corev1.ObjectReference{Name: identity.Name, Namespace: identity.Namespace},
		"cluster-ns",
	)
	g.Expect(errors.Is(err, ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", err)
	g.Expect(err).To(MatchError(`AzureClusterIdentity "identity-ns"/"cli-identity" allowedNamespaces doesn't allow namespace "cluster-ns"`))
}

func TestNewAzureCredentialsProviderAllowedNamespaces(t *testing.T) {
	const (
		clusterNS  = "cluster-ns"
		identityNS = "identity-ns"
		secretName = "identity-secret"
	)

	identityTypes := []infrav1.IdentityType{
		infrav1.WorkloadIdentity,
		infrav1.ServicePrincipal,
		infrav1.ManualServicePrincipal,
		infrav1.ServicePrincipalCertificate,
		infrav1.UserAssignedMSI,
		infrav1.AzureCLI,
		infrav1.UserAssignedIdentityCredential,
	}

	cases := []struct {
		name              string
		identityNamespace string
		allowedNamespaces *infrav1.AllowedNamespaces
		namespaceLabels   map[string]string
		namespaceGetErr   error
		namespaceMissing  bool
		wantAllowed       bool
		wantDenied        bool
	}{
		{
			name:              "same namespace, allowed by list",
			identityNamespace: clusterNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{NamespaceList: []string{clusterNS}},
			wantAllowed:       true,
		},
		{
			name:              "same namespace, allowed by empty allowedNamespaces",
			identityNamespace: "",
			allowedNamespaces: &infrav1.AllowedNamespaces{},
			wantAllowed:       true,
		},
		{
			name:              "same namespace, denied when allowedNamespaces is nil",
			identityNamespace: clusterNS,
			allowedNamespaces: nil,
			wantDenied:        true,
		},
		{
			name:              "cross namespace, allowed by list",
			identityNamespace: identityNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{NamespaceList: []string{clusterNS}},
			wantAllowed:       true,
		},
		{
			name:              "cross namespace, allowed by selector",
			identityNamespace: identityNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}},
			namespaceLabels:   map[string]string{"team": "a"},
			wantAllowed:       true,
		},
		{
			name:              "cross namespace, denied by list",
			identityNamespace: identityNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{NamespaceList: []string{"other-ns"}},
			wantDenied:        true,
		},
		{
			name:              "cross namespace, denied by selector",
			identityNamespace: identityNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}},
			namespaceLabels:   map[string]string{"team": "b"},
			wantDenied:        true,
		},
		{
			name:              "cross namespace, denied by selector when the namespace doesn't exist",
			identityNamespace: identityNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: metav1.LabelSelectorOpDoesNotExist}}}},
			namespaceMissing:  true,
			wantDenied:        true,
		},
		{
			name:              "namespace read failure is an error but not a denial",
			identityNamespace: identityNS,
			allowedNamespaces: &infrav1.AllowedNamespaces{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}},
			namespaceGetErr:   errors.New("get failed"),
		},
	}

	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	for _, idType := range identityTypes {
		for _, tc := range cases {
			t.Run(string(idType)+"/"+tc.name, func(t *testing.T) {
				g := NewWithT(t)

				identityKeyNS := tc.identityNamespace
				if identityKeyNS == "" {
					identityKeyNS = clusterNS
				}
				identity := &infrav1.AzureClusterIdentity{
					ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: identityKeyNS},
					Spec: infrav1.AzureClusterIdentitySpec{
						Type:              idType,
						TenantID:          fakeTenantID,
						ClientID:          fakeClientID,
						AllowedNamespaces: tc.allowedNamespaces,
					},
				}
				if idType == infrav1.UserAssignedIdentityCredential {
					// The credentials file must be inside a directory the operator allows.
					credsDir := t.TempDir()
					setTestIdentityCredentialsDirs(t, credsDir)
					identity.Spec.UserAssignedIdentityCredentialsPath = filepath.Join(credsDir, "credentials.json")
					g.Expect(os.WriteFile(identity.Spec.UserAssignedIdentityCredentialsPath, []byte("{}"), 0o600)).To(Succeed())
				}
				if idType == infrav1.ServicePrincipal || idType == infrav1.ManualServicePrincipal || idType == infrav1.ServicePrincipalCertificate {
					identity.Spec.ClientSecret = corev1.SecretReference{Name: secretName, Namespace: identityKeyNS}
				}
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: identityKeyNS},
					Data:       map[string][]byte{"clientSecret": []byte("fooSecret")},
				}
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNS, Labels: tc.namespaceLabels}}

				objs := []client.Object{identity, secret}
				if !tc.namespaceMissing {
					objs = append(objs, ns)
				}
				secretReads, namespaceReads := 0, 0
				kubeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(objs...).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							switch obj.(type) {
							case *corev1.Secret:
								secretReads++
							case *corev1.Namespace:
								namespaceReads++
								if tc.namespaceGetErr != nil {
									return tc.namespaceGetErr
								}
							}
							return c.Get(ctx, key, obj, opts...)
						},
					}).
					Build()

				// The mock fails the test on any credential creation that is not expected below.
				cache := mock_azure.NewMockCredentialCache(gomock.NewController(t))

				ref := &corev1.ObjectReference{Name: identity.Name, Namespace: tc.identityNamespace}
				provider, err := NewAzureCredentialsProvider(t.Context(), cache, kubeClient, ref, clusterNS)

				if !tc.wantAllowed {
					g.Expect(err).To(HaveOccurred())
					g.Expect(errors.Is(err, ErrNamespaceNotAllowedByIdentity)).To(Equal(tc.wantDenied))
					if tc.wantDenied {
						g.Expect(err).To(MatchError(ContainSubstring(`allowedNamespaces doesn't allow namespace "` + clusterNS + `"`)))
					}
					g.Expect(provider).To(BeNil())
					g.Expect(secretReads).To(BeZero(), "no Secret may be read before the allowedNamespaces decision")
					if tc.namespaceGetErr != nil {
						g.Expect(err).To(MatchError(ContainSubstring("get failed")))
						g.Expect(namespaceReads).To(Equal(1), "the failure must come from the Namespace read")
					}
					return
				}

				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(provider.Identity.Name).To(Equal(identity.Name))
				cache.EXPECT().GetOrStoreWorkloadIdentity(gomock.Any()).AnyTimes()
				cache.EXPECT().GetOrStoreClientSecret(fakeTenantID, fakeClientID, "fooSecret", gomock.Any()).AnyTimes()
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("fooSecret"), gomock.Any(), gomock.Any()).AnyTimes()
				cache.EXPECT().GetOrStoreManagedIdentity(gomock.Any()).AnyTimes()
				cache.EXPECT().GetOrStoreAzureCLI(gomock.Any()).AnyTimes()
				cache.EXPECT().GetOrStoreUserAssignedManagedIdentityCredentials(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
				_, err = provider.GetTokenCredential(t.Context(), "", "", "", "")
				g.Expect(err).NotTo(HaveOccurred())
			})
		}
	}
}

func TestGetAllowedClusterIdentityPreservesNotFound(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	_, err := GetAllowedClusterIdentity(t.Context(), kubeClient, &corev1.ObjectReference{Name: "missing", Namespace: "identity-ns"}, "cluster-ns")
	g.Expect(err).To(MatchError(ContainSubstring(`failed to retrieve AzureClusterIdentity external object "identity-ns"/"missing"`)))
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "callers must be able to tell a deleted identity from other failures")
	g.Expect(errors.Is(err, ErrAzureClusterIdentityNotFound)).To(BeTrue())
	g.Expect(errors.Is(err, ErrNamespaceNotAllowedByIdentity)).To(BeFalse())
}

func TestAzureCLICredentialOptions(t *testing.T) {
	g := NewWithT(t)
	g.Expect(azureCLICredentialOptions("sub", "tenant").Subscription).To(Equal("sub"))
	g.Expect(azureCLICredentialOptions("sub", "tenant").TenantID).To(BeEmpty())
	g.Expect(azureCLICredentialOptions("", "tenant").TenantID).To(Equal("tenant"))
	g.Expect(azureCLICredentialOptions("", "").TenantID).To(BeEmpty())
	g.Expect(azureCLICredentialOptions("", "").Subscription).To(BeEmpty())
}

func TestParseCloudType(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		envFile   string
		expected  cloud.Configuration
		expectErr bool
	}{
		{
			name:     "when the input is public, expect AzurePublic",
			input:    "public",
			expected: cloud.AzurePublic,
		},
		{
			name:     "when the input is China, expect AzureChina",
			input:    "china",
			expected: cloud.AzureChina,
		},
		{
			name:     "when the input is usgovernment, expect AzureGovernment",
			input:    "usgovernment",
			expected: cloud.AzureGovernment,
		},
		{
			name:     "when the input is empty, expect AzurePublic",
			input:    "", // Test case for default value
			expected: cloud.AzurePublic,
		},
		{
			name:     "when the input is PUBLIC, expect AzurePublic",
			input:    "PUBLIC", // Test case for uppercased input
			expected: cloud.AzurePublic,
		},
		{
			name:      "when the input is USSEC without an environment file, expect an error",
			input:     "USSEC",
			expectErr: true,
		},
		{
			name:     "when the input is USSEC with a valid environment file, expect the configured authority host",
			input:    "USSEC",
			envFile:  validUSSecEnvFile,
			expected: cloud.Configuration{ActiveDirectoryAuthorityHost: "https://login.example.com/"},
		},
		{
			name:     "Azure Stack alias loads the configured authority",
			input:    "AZURESTACK",
			envFile:  validASHEnvFile,
			expected: cloud.Configuration{ActiveDirectoryAuthorityHost: "https://login.ash.example.com/"},
		},
		{
			name:     "Azure Stack cloud name loads the configured authority",
			input:    "AzureStackCloud",
			envFile:  validASHEnvFile,
			expected: cloud.Configuration{ActiveDirectoryAuthorityHost: "https://login.ash.example.com/"},
		},
		{
			name:     "unknown cloud keeps the public default even when a file is set",
			input:    "AzurePrivateCloud",
			envFile:  validASHEnvFile,
			expected: cloud.AzurePublic,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			if tt.envFile != "" {
				path := filepath.Join(t.TempDir(), "environment.json")
				g.Expect(os.WriteFile(path, []byte(tt.envFile), 0o600)).To(Succeed())
				t.Setenv("AZURE_ENVIRONMENT_FILEPATH", path)
			} else {
				t.Setenv("AZURE_ENVIRONMENT_FILEPATH", "")
			}
			got, err := parseCloudType(tt.input)
			if tt.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.expected))
		})
	}
}

// TestGetTokenCredentialKeepsCacheErrors checks that an error from the
// credential cache, such as a credentials file that resolves outside the
// allowed directories, can still be matched by callers.
func TestGetTokenCredentialKeepsCacheErrors(t *testing.T) {
	g := NewWithT(t)
	credsDir := t.TempDir()
	setTestIdentityCredentialsDirs(t, credsDir)

	identity := &infrav1.AzureClusterIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "uai-identity", Namespace: "default"},
		Spec: infrav1.AzureClusterIdentitySpec{
			Type:                                infrav1.UserAssignedIdentityCredential,
			UserAssignedIdentityCredentialsPath: filepath.Join(credsDir, "escape.json"),
		},
	}
	cacheErr := errors.Wrap(azure.ErrCredentialsPathNotAllowed, "goes through an absolute symlink")
	cache := mock_azure.NewMockCredentialCache(gomock.NewController(t))
	cache.EXPECT().GetOrStoreUserAssignedManagedIdentityCredentials(gomock.Any(), identity.Spec.UserAssignedIdentityCredentialsPath, gomock.Any(), gomock.Any()).
		Return(nil, cacheErr)

	provider := &AzureCredentialsProvider{Identity: identity, cache: cache}
	cred, err := provider.GetTokenCredential(t.Context(), "", "", "", "")
	g.Expect(cred).To(BeNil())
	g.Expect(err).To(MatchError(ContainSubstring("failed to create credential: goes through an absolute symlink")))
	g.Expect(errors.Is(err, azure.ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", err)
}

// TestAzureClientsHashKeyCredentialsSource checks that clients cached by
// AzureClients.HashKey, such as the resource SKU client, are not shared
// between UserAssignedIdentityCredential identities that differ only in their
// credentials file.
func TestAzureClientsHashKeyCredentialsSource(t *testing.T) {
	credsDir := t.TempDir()
	setTestIdentityCredentialsDirs(t, credsDir)

	hashKey := func(t *testing.T, identity *infrav1.AzureClusterIdentity) string {
		t.Helper()
		g := NewWithT(t)
		cache := mock_azure.NewMockCredentialCache(gomock.NewController(t))
		cache.EXPECT().GetOrStoreUserAssignedManagedIdentityCredentials(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		cache.EXPECT().GetOrStoreManagedIdentity(gomock.Any()).AnyTimes()
		var clients AzureClients
		provider := &AzureCredentialsProvider{Identity: identity, cache: cache}
		g.Expect(clients.setCredentialsWithProvider(t.Context(), "sub", "", provider)).To(Succeed())
		return clients.HashKey()
	}
	uai := func(credsPath string) *infrav1.AzureClusterIdentity {
		return &infrav1.AzureClusterIdentity{Spec: infrav1.AzureClusterIdentitySpec{
			Type:                                infrav1.UserAssignedIdentityCredential,
			TenantID:                            fakeTenantID,
			ClientID:                            fakeClientID,
			UserAssignedIdentityCredentialsPath: credsPath,
		}}
	}

	g := NewWithT(t)
	teamA := hashKey(t, uai(filepath.Join(credsDir, "team-a.json")))
	teamB := hashKey(t, uai(filepath.Join(credsDir, "team-b.json")))
	g.Expect(teamB).NotTo(Equal(teamA))
	g.Expect(hashKey(t, uai(credsDir+"//./team-a.json"))).To(Equal(teamA))

	// Other identity types keep the hash they had before.
	msi := &infrav1.AzureClusterIdentity{Spec: infrav1.AzureClusterIdentitySpec{
		Type:     infrav1.UserAssignedMSI,
		TenantID: fakeTenantID,
		ClientID: fakeClientID,
	}}
	before := &AzureClients{
		cloudEnvironment: azure.PublicCloudName,
		tenantID:         fakeTenantID,
		clientID:         fakeClientID,
		subscriptionID:   "sub",
		authType:         infrav1.UserAssignedMSI,
	}
	g.Expect(hashKey(t, msi)).To(Equal(before.HashKey()))
}

// TestGetTokenCredentialClientSecretNamespace verifies that an identity can
// only use a client Secret in its own namespace, and that a reference to
// another namespace fails before the Secret is read.
func TestGetTokenCredentialClientSecretNamespace(t *testing.T) {
	const (
		identityNamespace  = "tenant-a"
		protectedNamespace = "capz-system"
		secretName         = "identity-secret"
	)
	secretTypes := []infrav1.IdentityType{
		infrav1.ServicePrincipal,
		infrav1.ManualServicePrincipal,
		infrav1.ServicePrincipalCertificate,
	}
	refs := []struct {
		name            string
		secretNamespace string
		wantErr         bool
	}{
		{name: "same namespace", secretNamespace: identityNamespace},
		{name: "empty namespace defaults to identity namespace", secretNamespace: ""},
		{name: "protected namespace", secretNamespace: protectedNamespace, wantErr: true},
	}

	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	for _, identityType := range secretTypes {
		for _, ref := range refs {
			t.Run(string(identityType)+"/"+ref.name, func(t *testing.T) {
				g := NewWithT(t)
				identity := &infrav1.AzureClusterIdentity{
					ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: identityNamespace},
					Spec: infrav1.AzureClusterIdentitySpec{
						Type:         identityType,
						TenantID:     fakeTenantID,
						ClientID:     fakeClientID,
						ClientSecret: corev1.SecretReference{Name: secretName, Namespace: ref.secretNamespace},
						// Allow the cluster's namespace, so only the clientSecret rule decides.
						AllowedNamespaces: &infrav1.AllowedNamespaces{NamespaceList: []string{identityNamespace}},
					},
				}
				ownSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: identityNamespace},
					Data:       map[string][]byte{AzureSecretKey: []byte("tenant-secret")},
				}
				protectedSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: protectedNamespace},
					Data:       map[string][]byte{AzureSecretKey: []byte("protected-secret")},
				}
				var secretReads []client.ObjectKey
				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(identity, ownSecret, protectedSecret).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if _, ok := obj.(*corev1.Secret); ok {
								secretReads = append(secretReads, key)
							}
							return c.Get(ctx, key, obj, opts...)
						},
					}).
					Build()

				mockCtrl := gomock.NewController(t)
				cache := mock_azure.NewMockCredentialCache(mockCtrl)
				if !ref.wantErr {
					if identityType == infrav1.ServicePrincipalCertificate {
						cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("tenant-secret"), gomock.Nil(), gomock.Any())
					} else {
						cache.EXPECT().GetOrStoreClientSecret(fakeTenantID, fakeClientID, "tenant-secret", gomock.Any())
					}
				}

				provider, err := NewAzureCredentialsProvider(t.Context(), cache, fakeClient,
					&corev1.ObjectReference{Name: identity.Name, Namespace: identity.Namespace}, identityNamespace)
				g.Expect(err).NotTo(HaveOccurred())
				_, err = provider.GetTokenCredential(t.Context(), "", "", "", "")
				if ref.wantErr {
					g.Expect(err).To(MatchError(ContainSubstring("spec.clientSecret.namespace must be empty or match")))
					g.Expect(secretReads).To(BeEmpty())
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(secretReads).To(ConsistOf(client.ObjectKey{Namespace: identityNamespace, Name: secretName}))
			})
		}
	}
}

// TestGetIdentitySecretNamespace pins the namespace check to the helper that
// every read of the spec.clientSecret Secret goes through, including callers
// that do not use GetClientSecret.
func TestGetIdentitySecretNamespace(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())

	ownSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "identity-secret", Namespace: "tenant-a"},
		Data: map[string][]byte{
			AzureSecretKey: []byte("tenant-secret"),
			"certificate":  []byte("tenant-cert"),
		},
	}
	protectedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "identity-secret", Namespace: "capz-system"},
		Data: map[string][]byte{
			AzureSecretKey: []byte("protected-secret"),
			"certificate":  []byte("protected-cert"),
		},
	}

	for _, identityType := range []infrav1.IdentityType{infrav1.ServicePrincipal, infrav1.ManualServicePrincipal, infrav1.ServicePrincipalCertificate} {
		t.Run(string(identityType), func(t *testing.T) {
			g := NewWithT(t)
			secretReads := 0
			kubeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(ownSecret, protectedSecret).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.Secret); ok {
							secretReads++
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()
			provider := func(secretNamespace string) *AzureCredentialsProvider {
				return &AzureCredentialsProvider{
					Client: kubeClient,
					Identity: &infrav1.AzureClusterIdentity{
						ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: "tenant-a"},
						Spec: infrav1.AzureClusterIdentitySpec{
							Type:         identityType,
							ClientSecret: corev1.SecretReference{Name: "identity-secret", Namespace: secretNamespace},
						},
					},
				}
			}

			secret, err := provider("capz-system").getIdentitySecret(t.Context())
			g.Expect(err).To(MatchError(infrav1.ErrClientSecretNamespaceNotAllowed))
			g.Expect(secret).To(BeNil())
			g.Expect(secretReads).To(BeZero())

			for _, ns := range []string{"tenant-a", ""} {
				secret, err = provider(ns).getIdentitySecret(t.Context())
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(secret.Namespace).To(Equal("tenant-a"))
				g.Expect(secret.Data).To(HaveKeyWithValue("certificate", []byte("tenant-cert")))
			}
		})
	}
}

// TestGetTokenCredentialClientSecretDefaultsToIdentityNamespace covers a
// cluster that uses an identity from another namespace with the Secret
// reference namespace omitted. The Secret must be read from the identity's
// namespace, not the cluster's.
func TestGetTokenCredentialClientSecretDefaultsToIdentityNamespace(t *testing.T) {
	const (
		clusterNamespace  = "cluster-ns"
		identityNamespace = "identity-ns"
		secretName        = "identity-secret"
	)
	scheme := runtime.NewScheme()
	_ = infrav1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	for _, identityType := range []infrav1.IdentityType{infrav1.ServicePrincipal, infrav1.ManualServicePrincipal, infrav1.ServicePrincipalCertificate} {
		t.Run(string(identityType), func(t *testing.T) {
			g := NewWithT(t)
			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: identityNamespace},
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:              identityType,
					TenantID:          fakeTenantID,
					ClientID:          fakeClientID,
					ClientSecret:      corev1.SecretReference{Name: secretName},
					AllowedNamespaces: &infrav1.AllowedNamespaces{NamespaceList: []string{clusterNamespace}},
				},
			}
			identitySecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: identityNamespace},
				Data:       map[string][]byte{AzureSecretKey: []byte("identity-ns-secret")},
			}
			// A same-named Secret in the cluster namespace must not be used.
			clusterSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: clusterNamespace},
				Data:       map[string][]byte{AzureSecretKey: []byte("cluster-ns-secret")},
			}
			var secretReads []client.ObjectKey
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(identity, identitySecret, clusterSecret).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.Secret); ok {
							secretReads = append(secretReads, key)
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()

			mockCtrl := gomock.NewController(t)
			cache := mock_azure.NewMockCredentialCache(mockCtrl)
			if identityType == infrav1.ServicePrincipalCertificate {
				cache.EXPECT().GetOrStoreClientCert(fakeTenantID, fakeClientID, []byte("identity-ns-secret"), gomock.Nil(), gomock.Any())
			} else {
				cache.EXPECT().GetOrStoreClientSecret(fakeTenantID, fakeClientID, "identity-ns-secret", gomock.Any())
			}

			provider, err := NewAzureCredentialsProvider(t.Context(), cache, fakeClient,
				&corev1.ObjectReference{Name: identity.Name, Namespace: identityNamespace}, clusterNamespace)
			g.Expect(err).NotTo(HaveOccurred())
			_, err = provider.GetTokenCredential(t.Context(), "", "", "", "")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(secretReads).To(ConsistOf(client.ObjectKey{Namespace: identityNamespace, Name: secretName}))
		})
	}
}
