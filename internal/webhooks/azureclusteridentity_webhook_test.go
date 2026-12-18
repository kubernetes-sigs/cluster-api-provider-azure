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

package webhooks

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
)

const fakeClientID = "fake-client-id"
const fakeTenantID = "fake-tenant-id"
const fakeResourceID = "fake-resource-id"

func TestAzureClusterIdentity_ValidateCreate(t *testing.T) {
	tests := []struct {
		name            string
		clusterIdentity *infrav1.AzureClusterIdentity
		wantErr         bool
	}{
		{
			name: "azureclusteridentity with service principal",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipal,
					ClientID: fakeClientID,
					TenantID: fakeTenantID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity with service principal and empty client id",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipal,
					TenantID: fakeTenantID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity with service principal and resource id",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:       infrav1.ServicePrincipal,
					ClientID:   fakeClientID,
					TenantID:   fakeTenantID,
					ResourceID: fakeResourceID,
				},
			},
			wantErr: true,
		},
		{
			name: "azureclusteridentity with user assigned msi and resource id",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:       infrav1.UserAssignedMSI,
					ClientID:   fakeClientID,
					TenantID:   fakeTenantID,
					ResourceID: fakeResourceID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity with user assigned msi and no resource id",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.UserAssignedMSI,
					ClientID: fakeClientID,
					TenantID: fakeTenantID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity with azure cli",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity with azure cli and client secret",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
					ClientSecret: corev1.SecretReference{
						Name: "azure-cli-secret",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "azureclusteridentity with azure cli and cert path",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
					CertPath: "/tmp/cert.pem",
				},
			},
			wantErr: true,
		},
		{
			name: "azureclusteridentity with azure cli and user assigned identity credentials path",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:                                infrav1.AzureCLI,
					TenantID:                            fakeTenantID,
					UserAssignedIdentityCredentialsPath: "/tmp/uai.json",
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := (&AzureClusterIdentityWebhook{}).ValidateCreate(t.Context(), tc.clusterIdentity)
			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

// TestAzureClusterIdentity_ClientIDValidation exercises the CRD CEL rule with
// raw objects so an omitted clientID remains distinct from an empty string.
func TestAzureClusterIdentity_ClientIDValidation(t *testing.T) {
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to get test file path")
	}
	repoRoot := filepath.Join(filepath.Dir(testFile), "..", "..")
	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join(
			repoRoot,
			"config",
			"crd",
			"bases",
			"infrastructure.cluster.x-k8s.io_azureclusteridentities.yaml",
		)},
		ErrorIfCRDPathMissing: true,
	}
	config, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("failed to stop envtest: %v", err)
		}
	})

	scheme := k8sruntime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := infrav1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add CAPZ API to scheme: %v", err)
	}
	kubeClient, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("failed to create Kubernetes client: %v", err)
	}

	ctx := t.Context()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "clientid-validation-test"}}
	if err := kubeClient.Create(ctx, namespace); err != nil {
		t.Fatalf("failed to create test namespace: %v", err)
	}

	emptyClientID := ""
	nonEmptyClientID := fakeClientID
	tests := []struct {
		name     string
		typeName infrav1.IdentityType
		clientID *string
		wantErr  bool
	}{
		{name: "empty ClientID is accepted for existing identity types", typeName: infrav1.ServicePrincipal, clientID: &emptyClientID},
		{name: "non-empty ClientID is accepted", typeName: infrav1.ServicePrincipal, clientID: &nonEmptyClientID},
		{name: "missing ClientID is rejected for existing identity types", typeName: infrav1.ServicePrincipal, wantErr: true},
		{name: "missing ClientID is accepted for AzureCLI", typeName: infrav1.AzureCLI},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := fmt.Sprintf("identity-%d", i)
			var err error
			if tt.clientID != nil {
				// Use the typed API for present values. In particular, the empty
				// value must serialize as a present clientID property.
				identity := &infrav1.AzureClusterIdentity{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace.Name},
					Spec: infrav1.AzureClusterIdentitySpec{
						Type:     tt.typeName,
						ClientID: *tt.clientID,
						TenantID: fakeTenantID,
					},
				}
				err = kubeClient.Create(ctx, identity)
			} else {
				// Use raw objects to distinguish an omitted property from an empty string.
				identity := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": infrav1.GroupVersion.String(),
					"kind":       infrav1.AzureClusterIdentityKind,
					"metadata": map[string]any{
						"name":      name,
						"namespace": namespace.Name,
					},
					"spec": map[string]any{
						"type":     string(tt.typeName),
						"tenantID": fakeTenantID,
					},
				}}
				err = kubeClient.Create(ctx, identity)
			}
			if tt.wantErr {
				if err == nil || !apierrors.IsInvalid(err) {
					t.Fatalf("expected API server validation error, got: %v", err)
				}
				NewWithT(t).Expect(err.Error()).To(ContainSubstring("clientID must be present when type is not AzureCLI"))
				return
			}
			if err != nil {
				t.Fatalf("failed to create identity: %v", err)
			}
		})
	}
}

func TestAzureClusterIdentity_ValidateUpdate(t *testing.T) {
	tests := []struct {
		name               string
		oldClusterIdentity *infrav1.AzureClusterIdentity
		clusterIdentity    *infrav1.AzureClusterIdentity
		wantErr            bool
	}{
		{
			name: "azureclusteridentity with no change",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipal,
					ClientID: fakeClientID,
					TenantID: fakeTenantID,
				},
			},
			oldClusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.ServicePrincipal,
					ClientID: fakeClientID,
					TenantID: fakeTenantID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity with a change in type",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:       infrav1.ServicePrincipal,
					ClientID:   fakeClientID,
					TenantID:   fakeTenantID,
					ResourceID: fakeResourceID,
				},
			},
			oldClusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:       infrav1.WorkloadIdentity,
					ClientID:   fakeClientID,
					TenantID:   fakeTenantID,
					ResourceID: fakeResourceID,
				},
			},
			wantErr: true,
		},
		{
			name: "azureclusteridentity with a change in client ID",
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:       infrav1.ServicePrincipal,
					ClientID:   fakeClientID,
					TenantID:   fakeTenantID,
					ResourceID: fakeResourceID,
				},
			},
			oldClusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:       infrav1.WorkloadIdentity,
					ClientID:   "diff-fake-Client-ID",
					TenantID:   fakeTenantID,
					ResourceID: fakeResourceID,
				},
			},
			wantErr: true,
		},
		{
			name: "azureclusteridentity azure cli with no change",
			oldClusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
				},
			},
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
				},
			},
			wantErr: false,
		},
		{
			name: "azureclusteridentity azure cli adding client secret",
			oldClusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
				},
			},
			clusterIdentity: &infrav1.AzureClusterIdentity{
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:     infrav1.AzureCLI,
					TenantID: fakeTenantID,
					ClientSecret: corev1.SecretReference{
						Name: "azure-cli-secret",
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := (&AzureClusterIdentityWebhook{}).ValidateUpdate(t.Context(), tc.oldClusterIdentity, tc.clusterIdentity)
			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestAzureClusterIdentity_ValidateCertPath(t *testing.T) {
	const allowedDir = "/etc/capz/certs"
	certIdentity := func(certPath string) *infrav1.AzureClusterIdentity {
		return &infrav1.AzureClusterIdentity{
			Spec: infrav1.AzureClusterIdentitySpec{
				Type:     infrav1.ServicePrincipalCertificate,
				ClientID: fakeClientID,
				TenantID: fakeTenantID,
				CertPath: certPath,
			},
		}
	}

	tests := []struct {
		name        string
		allowedDirs []string
		old         *infrav1.AzureClusterIdentity
		new         *infrav1.AzureClusterIdentity
		wantErr     string
		wantWarning string
	}{
		{
			name:        "create without certPath",
			allowedDirs: nil,
			new:         certIdentity(""),
		},
		{
			name:    "create with certPath while certPath is disabled",
			new:     certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			wantErr: "reading certificates from the manager filesystem is disabled",
		},
		{
			name:        "create with certPath inside an allowed dir",
			allowedDirs: []string{allowedDir},
			new:         certIdentity(allowedDir + "/sp/tls.pem"),
		},
		{
			name:        "create with certPath outside the allowed dirs",
			allowedDirs: []string{allowedDir},
			new:         certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			wantErr:     "is not inside a directory allowed by --identity-cert-path-allowed-dirs",
		},
		{
			name:        "create with certPath traversing out of an allowed dir",
			allowedDirs: []string{allowedDir},
			new:         certIdentity(allowedDir + "/../../../var/run/secrets/kubernetes.io/serviceaccount/token"),
			wantErr:     `must not contain ".."`,
		},
		{
			name:        "create with dot-dot that stays inside an allowed dir",
			allowedDirs: []string{allowedDir},
			new:         certIdentity(allowedDir + "/sp/../tls.pem"),
			wantErr:     `must not contain ".."`,
		},
		{
			name:        "update keeping a stored dot-dot certPath only warns",
			allowedDirs: []string{allowedDir},
			old:         certIdentity(allowedDir + "/sp/../tls.pem"),
			new:         certIdentity(allowedDir + "/sp/../tls.pem"),
			wantWarning: "the controller will not read this file",
		},
		{
			name:        "create with relative certPath",
			allowedDirs: []string{allowedDir},
			new:         certIdentity("tls.pem"),
			wantErr:     "must be an absolute path",
		},
		{
			name:    "create with certPath on another identity type",
			new:     &infrav1.AzureClusterIdentity{Spec: infrav1.AzureClusterIdentitySpec{Type: infrav1.ServicePrincipal, ClientID: fakeClientID, TenantID: fakeTenantID, CertPath: "/etc/passwd"}},
			wantErr: "reading certificates from the manager filesystem is disabled",
		},
		{
			name:    "update changing certPath to a disallowed path",
			old:     certIdentity(""),
			new:     certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			wantErr: "reading certificates from the manager filesystem is disabled",
		},
		{
			name:        "update keeping a stored disallowed certPath only warns",
			old:         certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			new:         certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			wantWarning: "the controller will not read this file",
		},
		{
			name: "update removing a stored disallowed certPath",
			old:  certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			new:  certIdentity(""),
		},
		{
			name:        "update moving certPath into an allowed dir",
			allowedDirs: []string{allowedDir},
			old:         certIdentity("/var/run/secrets/kubernetes.io/serviceaccount/token"),
			new:         certIdentity(allowedDir + "/tls.pem"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(azure.SetIdentityCertPathAllowedDirs(tc.allowedDirs)).To(Succeed())
			t.Cleanup(func() { _ = azure.SetIdentityCertPathAllowedDirs(nil) })

			var warnings admission.Warnings
			var err error
			if tc.old == nil {
				warnings, err = (&AzureClusterIdentityWebhook{}).ValidateCreate(t.Context(), tc.new)
			} else {
				warnings, err = (&AzureClusterIdentityWebhook{}).ValidateUpdate(t.Context(), tc.old, tc.new)
			}
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			if tc.wantWarning != "" {
				g.Expect(warnings).To(ContainElement(ContainSubstring(tc.wantWarning)))
			} else {
				g.Expect(warnings).To(BeEmpty())
			}
		})
	}
}

func TestAzureClusterIdentity_ValidateCredentialsPath(t *testing.T) {
	const allowedDir = "/etc/capz/mi"
	const operatorCreds = "/etc/capz/operator/credentials.json"
	uaiIdentity := func(credsPath string) *infrav1.AzureClusterIdentity {
		return &infrav1.AzureClusterIdentity{
			Spec: infrav1.AzureClusterIdentitySpec{
				Type:                                infrav1.UserAssignedIdentityCredential,
				ClientID:                            fakeClientID,
				TenantID:                            fakeTenantID,
				UserAssignedIdentityCredentialsPath: credsPath,
			},
		}
	}

	tests := []struct {
		name        string
		allowedDirs []string
		old         *infrav1.AzureClusterIdentity
		new         *infrav1.AzureClusterIdentity
		wantErr     string
		wantWarning string
	}{
		{
			name:    "create while the type is disabled",
			new:     uaiIdentity(operatorCreds),
			wantErr: "reading managed identity credentials from the manager filesystem is disabled",
		},
		{
			name:        "create inside an allowed dir",
			allowedDirs: []string{allowedDir},
			new:         uaiIdentity(allowedDir + "/team-a/credentials.json"),
		},
		{
			name:        "create outside the allowed dirs",
			allowedDirs: []string{allowedDir},
			new:         uaiIdentity(operatorCreds),
			wantErr:     "is not inside a directory allowed by --identity-credentials-path-allowed-dirs",
		},
		{
			name:        "create traversing out of an allowed dir",
			allowedDirs: []string{allowedDir},
			new:         uaiIdentity(allowedDir + "/../operator/credentials.json"),
			wantErr:     `must not contain ".."`,
		},
		{
			name:        "create with a relative path",
			allowedDirs: []string{allowedDir},
			new:         uaiIdentity("credentials.json"),
			wantErr:     "must be an absolute path",
		},
		{
			name:        "create without a path",
			allowedDirs: []string{allowedDir},
			new:         uaiIdentity(""),
			wantErr:     "must be an absolute path",
		},
		{
			name:    "other identity types are not checked",
			new:     &infrav1.AzureClusterIdentity{Spec: infrav1.AzureClusterIdentitySpec{Type: infrav1.WorkloadIdentity, ClientID: fakeClientID, TenantID: fakeTenantID}},
			wantErr: "",
		},
		{
			name:    "update changing to a disallowed path",
			old:     uaiIdentity(""),
			new:     uaiIdentity(operatorCreds),
			wantErr: "reading managed identity credentials from the manager filesystem is disabled",
		},
		{
			name:        "update keeping a stored disallowed path only warns",
			old:         uaiIdentity(operatorCreds),
			new:         uaiIdentity(operatorCreds),
			wantWarning: "the controller will not read this file",
		},
		{
			name:        "update keeping a stored path outside the allowed dirs only warns",
			allowedDirs: []string{allowedDir},
			old:         uaiIdentity(operatorCreds),
			new:         uaiIdentity(operatorCreds),
			wantWarning: "spec.userAssignedIdentityCredentialsPath",
		},
		{
			name:        "update moving the path into an allowed dir",
			allowedDirs: []string{allowedDir},
			old:         uaiIdentity(operatorCreds),
			new:         uaiIdentity(allowedDir + "/credentials.json"),
		},
		{
			name:        "update moving the path from an allowed dir to the operator's file",
			allowedDirs: []string{allowedDir},
			old:         uaiIdentity(allowedDir + "/credentials.json"),
			new:         uaiIdentity(operatorCreds),
			wantErr:     "is not inside a directory allowed by --identity-credentials-path-allowed-dirs",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(azure.SetIdentityCredentialsPathAllowedDirs(tc.allowedDirs)).To(Succeed())
			t.Cleanup(func() { _ = azure.SetIdentityCredentialsPathAllowedDirs(nil) })

			var warnings admission.Warnings
			var err error
			if tc.old == nil {
				warnings, err = (&AzureClusterIdentityWebhook{}).ValidateCreate(t.Context(), tc.new)
			} else {
				warnings, err = (&AzureClusterIdentityWebhook{}).ValidateUpdate(t.Context(), tc.old, tc.new)
			}
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			if tc.wantWarning != "" {
				g.Expect(warnings).To(ContainElement(ContainSubstring(tc.wantWarning)))
			} else {
				g.Expect(warnings).To(BeEmpty())
			}
		})
	}
}

func TestAzureClusterIdentity_ValidateCreateClientSecretNamespace(t *testing.T) {
	tests := []struct {
		name            string
		identityType    infrav1.IdentityType
		secretNamespace string
		wantErr         bool
	}{
		{name: "service principal with secret in the identity namespace", identityType: infrav1.ServicePrincipal, secretNamespace: "tenant-a"},
		{name: "service principal with empty secret namespace", identityType: infrav1.ServicePrincipal},
		{name: "service principal with secret in another namespace", identityType: infrav1.ServicePrincipal, secretNamespace: "capz-system", wantErr: true},
		{name: "manual service principal with secret in another namespace", identityType: infrav1.ManualServicePrincipal, secretNamespace: "capz-system", wantErr: true},
		{name: "service principal certificate with secret in another namespace", identityType: infrav1.ServicePrincipalCertificate, secretNamespace: "capz-system", wantErr: true},
		{name: "workload identity with a stray secret in another namespace", identityType: infrav1.WorkloadIdentity, secretNamespace: "capz-system", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: "tenant-a"},
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:         tc.identityType,
					ClientID:     fakeClientID,
					TenantID:     fakeTenantID,
					ClientSecret: corev1.SecretReference{Name: "secret", Namespace: tc.secretNamespace},
				},
			}
			_, err := (&AzureClusterIdentityWebhook{}).ValidateCreate(t.Context(), identity)
			if tc.wantErr {
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("spec.clientSecret.namespace"))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
		})
	}
}

func TestAzureClusterIdentity_ValidateUpdateClientSecretNamespace(t *testing.T) {
	identity := func(secretName, secretNamespace string) *infrav1.AzureClusterIdentity {
		return &infrav1.AzureClusterIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: "tenant-a"},
			Spec: infrav1.AzureClusterIdentitySpec{
				Type:         infrav1.ServicePrincipal,
				ClientID:     fakeClientID,
				TenantID:     fakeTenantID,
				ClientSecret: corev1.SecretReference{Name: secretName, Namespace: secretNamespace},
			},
		}
	}
	tests := []struct {
		name        string
		old         *infrav1.AzureClusterIdentity
		updated     *infrav1.AzureClusterIdentity
		wantErr     bool
		wantWarning bool
	}{
		{
			name:    "moving the secret reference to another namespace is rejected",
			old:     identity("secret", "tenant-a"),
			updated: identity("secret", "capz-system"),
			wantErr: true,
		},
		{
			name:    "changing the secret name of a stored cross-namespace reference is rejected",
			old:     identity("secret", "capz-system"),
			updated: identity("other-secret", "capz-system"),
			wantErr: true,
		},
		{
			name: "metadata-only update of a stored cross-namespace reference is allowed with a warning",
			old:  identity("secret", "capz-system"),
			updated: func() *infrav1.AzureClusterIdentity {
				i := identity("secret", "capz-system")
				i.Finalizers = []string{"azurecluster.infrastructure.cluster.x-k8s.io/abc"}
				return i
			}(),
			wantWarning: true,
		},
		{
			name:    "fixing a stored cross-namespace reference is allowed",
			old:     identity("secret", "capz-system"),
			updated: identity("secret", "tenant-a"),
		},
		{
			name:    "clearing the namespace of a stored cross-namespace reference is allowed",
			old:     identity("secret", "capz-system"),
			updated: identity("secret", ""),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			warnings, err := (&AzureClusterIdentityWebhook{}).ValidateUpdate(t.Context(), tc.old, tc.updated)
			if tc.wantErr {
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("spec.clientSecret.namespace"))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			if tc.wantWarning {
				g.Expect(warnings).To(ContainElement(ContainSubstring("spec.clientSecret.namespace")))
			} else {
				g.Expect(warnings).To(BeEmpty())
			}
		})
	}
}
