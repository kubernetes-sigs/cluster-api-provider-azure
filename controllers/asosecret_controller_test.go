/*
Copyright 2023 The Kubernetes Authors.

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

package controllers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
)

// userAssignedIdentityCredentialsTestPath is a sample UserAssignedIdentityCredentials file.
const userAssignedIdentityCredentialsTestPath = "../test/setup/credentials.json"

func TestASOSecretReconcile(t *testing.T) {
	os.Setenv("AZURE_CLIENT_ID", "fooClient")             //nolint:gosec,usetesting // we want to use os.Setenv here instead of t.Setenv
	os.Setenv("AZURE_CLIENT_SECRET", "fooSecret")         //nolint:gosec,usetesting // we want to use os.Setenv here instead of t.Setenv
	os.Setenv("AZURE_TENANT_ID", "fooTenant")             //nolint:gosec,usetesting // we want to use os.Setenv here instead of t.Setenv
	os.Setenv("AZURE_SUBSCRIPTION_ID", "fooSubscription") //nolint:gosec,usetesting // we want to use os.Setenv here instead of t.Setenv

	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)

	defaultCluster := getASOCluster()
	defaultAzureCluster := getASOAzureCluster()
	defaultAzureManagedControlPlane := getASOAzureManagedControlPlane()
	defaultASOSecret := getASOSecret(defaultAzureCluster)
	defaultClusterIdentityType := infrav1.ServicePrincipal

	// spec.certPath is only read inside an operator-allowed directory. Put a
	// valid certificate there, and a manager-readable file with secret content
	// outside of it.
	testCert, err := os.ReadFile("../test/setup/certificate")
	if err != nil {
		t.Fatal(err)
	}
	allowedCertDir := t.TempDir()
	allowedCertPath := filepath.Join(allowedCertDir, "certificate")
	if err := os.WriteFile(allowedCertPath, testCert, 0o600); err != nil { //nolint:gosec // path is under t.TempDir()
		t.Fatal(err)
	}
	const outsideFileContent = "manager-readable-secret-content"
	outsideCertPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(outsideCertPath, []byte(outsideFileContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// A relative symlink inside the allowed dir that resolves to the outside file.
	escapeCertPath := filepath.Join(allowedCertDir, "escape.pem")
	if err := os.Symlink(filepath.Join("..", filepath.Base(filepath.Dir(outsideCertPath)), filepath.Base(outsideCertPath)), escapeCertPath); err != nil {
		t.Fatal(err)
	}
	// A symlink inside the allowed dir pointing outside to a file that no longer
	// exists, though an earlier CAPZ version may have copied it.
	danglingCertPath := filepath.Join(allowedCertDir, "dangling.pem")
	if err := os.Symlink(filepath.Join("..", "gone", "token"), danglingCertPath); err != nil {
		t.Fatal(err)
	}
	// testPFX is the PKCS#12 bundle the identities guide tells users to create:
	//   openssl pkcs12 -export -in certificate -out certificate.pfx -passout pass:test-password \
	//     -certpbe PBE-SHA1-3DES -keypbe PBE-SHA1-3DES -macalg sha1
	testPFX, err := os.ReadFile("../test/setup/certificate.pfx")
	if err != nil {
		t.Fatal(err)
	}
	certSecretIdentity := getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
		identity.Spec.Type = infrav1.ServicePrincipalCertificate
		identity.Spec.ClientSecret = corev1.SecretReference{
			Name:      "fooSecret",
			Namespace: "default",
		}
	})
	certSecret := func(data map[string][]byte) *corev1.Secret {
		return getASOAzureClusterIdentitySecret(func(s *corev1.Secret) {
			s.Data = data
		})
	}
	certASOSecret := func(cert, password []byte) *corev1.Secret {
		return getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
			s.Data = map[string][]byte{
				"AZURE_SUBSCRIPTION_ID":             []byte("123"),
				"AZURE_TENANT_ID":                   []byte("fooTenant"),
				"AZURE_CLIENT_ID":                   []byte("fooClient"),
				"AZURE_CLIENT_CERTIFICATE":          cert,
				"AZURE_CLIENT_CERTIFICATE_PASSWORD": password,
			}
		})
	}
	certPathIdentity := func(certPath string) *infrav1.AzureClusterIdentity {
		return getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
			identity.Spec.Type = infrav1.ServicePrincipalCertificate
			identity.Spec.CertPath = certPath
		})
	}
	identityRef := func(c *infrav1.AzureCluster) {
		c.Spec.IdentityRef = &corev1.ObjectReference{
			Name:      "my-azure-cluster-identity",
			Namespace: "default",
		}
	}
	// staleCertSecret is an ASO secret written before the certPath
	// restriction, holding the contents of the file outside the allowed dir.
	staleCertSecret := func(changes ...func(*corev1.Secret)) *corev1.Secret {
		return getASOSecret(defaultAzureCluster, append([]func(*corev1.Secret){func(s *corev1.Secret) {
			s.Data = map[string][]byte{
				"AZURE_SUBSCRIPTION_ID":             []byte("123"),
				"AZURE_TENANT_ID":                   []byte("fooTenant"),
				"AZURE_CLIENT_ID":                   []byte("fooClient"),
				"AZURE_CLIENT_CERTIFICATE":          []byte(outsideFileContent),
				"AZURE_CLIENT_CERTIFICATE_PASSWORD": []byte(""),
			}
		}}, changes...)...)
	}

	// legacyCredentialsIdentity is a UserAssignedIdentityCredential identity
	// that also sets certPath, as an older CAPZ version accepted. Its
	// credentials path is not allowed, so creating the cluster scope fails
	// before the ASO secret is built.
	legacyCredentialsIdentity := func(certPath string) *infrav1.AzureClusterIdentity {
		return getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
			identity.Spec.Type = infrav1.UserAssignedIdentityCredential
			identity.Spec.UserAssignedIdentityCredentialsPath = "/etc/capz/identity-credentials/credentials.json"
			identity.Spec.CertPath = certPath
		})
	}

	// unusedCertPathASOSecret is a valid ASO secret for an identity type that
	// never reads certPath.
	unusedCertPathASOSecret := func(authMode string) *corev1.Secret {
		return getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
			s.Data = map[string][]byte{
				"AZURE_SUBSCRIPTION_ID": []byte("123"),
				"AZURE_TENANT_ID":       []byte("fooTenant"),
				"AZURE_CLIENT_ID":       []byte("fooClient"),
				"AUTH_MODE":             []byte(authMode),
			}
		})
	}

	cases := map[string]struct {
		clusterName string
		objects     []runtime.Object
		env         map[string]string
		certDirs    []string
		err         string
		event       string
		noEvent     string
		// staleContent allows outsideFileContent to remain in the ASO secret.
		staleContent bool
		asoSecret    *corev1.Secret
	}{
		"should not fail if the azure cluster is not found": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOCluster(func(c *clusterv1.Cluster) {
					c.Spec.InfrastructureRef.Name = defaultAzureCluster.Name
					c.Spec.InfrastructureRef.Kind = defaultAzureCluster.Kind
				}),
			},
		},
		"should not fail for AzureCluster without ownerRef set yet": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.ObjectMeta.OwnerReferences = nil
				}),
				defaultCluster,
			},
		},
		"should reconcile normally for AzureCluster with IdentityRef configured": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = defaultClusterIdentityType
					identity.Spec.ClientSecret = corev1.SecretReference{
						Name:      "fooSecret",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentitySecret(),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AZURE_CLIENT_SECRET":   []byte("fooSecret"),
				}
			}),
		},
		"should reconcile normally for AzureManagedControlPlane with IdentityRef configured": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = defaultClusterIdentityType
					identity.Spec.ClientSecret = corev1.SecretReference{
						Name:      "fooSecret",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentitySecret(),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureManagedControlPlane, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AZURE_CLIENT_SECRET":   []byte("fooSecret"),
				}
			}),
		},
		"should reconcile normally for AzureManagedControlPlane with IdentityRef configured of type Service Principal with Certificate": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.ServicePrincipalCertificate
					identity.Spec.CertPath = allowedCertPath
				}),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			asoSecret: getASOSecret(defaultAzureManagedControlPlane, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID":             []byte("fooSubscription"),
					"AZURE_TENANT_ID":                   []byte("fooTenant"),
					"AZURE_CLIENT_ID":                   []byte("fooClient"),
					"AZURE_CLIENT_CERTIFICATE_PASSWORD": []byte(""),
					"AZURE_CLIENT_CERTIFICATE":          []byte("-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQDjrdEr9P0TaUES\ndspE6cyo22NU8yhRrbYlV9VH2vWvnPsThXcxhnd+cUqdNEBswhwgFlUQcg/eSVxw\nrr+3nh+bFTZWPcY+1LQYxfpKGsrCXQfB82LDJIZDX4gHYrWf3Z272jXN1XeFAKti\nwDKgDXXuPH7r5lH7vC3RXeAffqLwQJhZf+NoHNtv9MH9IdUkQfmDFZtI/CQzCrb6\n+vOS6EmUD/Q2FNHBzgxCguGqgNyBcQbxJ9Qng+ZjIFuhGYXJlsyRUtexyzTR5/v0\nVNK8UsZgRBFhXqrBv/RoCCG+xVJYtmd0QsrvNzDqG6QnjUB21zVXqzKEkW2gRtjX\ncw4vYQehAgMBAAECggEAS6xtjg0nAokk0jS+ZOpKlkMZAFaza3ZvyHipkHDz4PMt\ntl7Rb5oQZGvWT2rbEOrxey7BBi7LHGhIu8ExQp/hRGPoBAETP7XlyCghWPkPtEtE\ndU/mXxLoN0NszHuf/2si7pmH8YqGZ6QB0tgr22ut60mbK+AJFsEEf4aSpBUspepJ\n2800sQHsqPE6L6kYkfZ2GRRY1V9vUrYEODKZpWzMhN3UA9nAKH9PB6xvP2OdyMNh\nhKgmUUMNIFtwr8pZlJn60cf0UrWrc5CvqQLuaGYlzDgUQGV4JEVjqm9F6lMfEPUw\neN70MVe1pcLeLq2rGCVWU3gakh/HvJqlR/sa546HgwKBgQDyf1vkyX4w5sboi6DJ\ncl5dMULtMMRpB1OaMFVOJjI9gZJ8mCdRjqXdYo5aS2KIqxie8tGG9+SohxDAWl4t\nlSUtDsE44fSmILqC5zIawNRQnnkv0X8LwmYu0Qd7YAjJMlLTWyDRsjD9XRq4nsR+\nmJVwrt85iSpS5UFyryEzPbFj0wKBgQDwWzraeN0Eccf1iIYmQsYy+yMEAlHNR5yi\ngPXuAhSybv2JReRhdUb39hLr/LvKw0ZeXiLWXmYUGpbyzPyXIm0s+PL3LWl65GTF\nl+cfV5wfAdDkk6rAdEPEE2pxN85ChyaPYPoYr0ohmV97VQcYc5FqY+j1tM6R1RDt\n/fWBSa8iOwKBgQCpa1dtWWTDj4gqUdrswu2wmEkU47xlUIwVLm164u64z/zi9X6K\n2WmCaWfhJ8fYigjyi9zdOfXT1EFc0gX4PLozZ5qRPjQpmLYV3KbB0DTFemJaiTgE\npDW1wa5DgQ3CW1lIduNP/fmCGfkgQTQw6jOF/XbRgMZEEg2OrVI5tYFopwKBgER9\niqjEth5VGejCjY+LiZTvcUvsKUk4tc6stueqmiE6dW7PhsOqup1f9oZej1i5Cm1L\nn9u8LJRf+1GWzgd3HOsqyXlb7GnDeV/A6HBK88b2KoNn/Mk4mDLgYX1/rHvSrU9A\nECRGlvY6ETZAxXPXQsGxVKnnatGtiFR5AKNlzs0PAoGAa5+X+DUqGh9aE5ID3wrv\njkjxQ2KLFJCNSq8f9GSuvpvgXstHh6wKoM6vMwIShjgXuURH8Ub4uhRsWnxMildF\n7EE+QaWU9jnCm2HQYArfXrAWw6DBudiSkBqgKc6HjDHun5fXlYUo8UesNMQOrg7b\nbydQZ5/4V/1oSWPETk7jSr0=\n-----END PRIVATE KEY-----\n-----BEGIN CERTIFICATE-----\nMIIDCTCCAfGgAwIBAgIUFSntEn+Tv6HM2xJReECJpJcC7iUwDQYJKoZIhvcNAQEL\nBQAwFDESMBAGA1UEAwwJbG9jYWxob3N0MB4XDTI0MDEwODE5NTQxNFoXDTM0MDEw\nNTE5NTQxNFowFDESMBAGA1UEAwwJbG9jYWxob3N0MIIBIjANBgkqhkiG9w0BAQEF\nAAOCAQ8AMIIBCgKCAQEA463RK/T9E2lBEnbKROnMqNtjVPMoUa22JVfVR9r1r5z7\nE4V3MYZ3fnFKnTRAbMIcIBZVEHIP3klccK6/t54fmxU2Vj3GPtS0GMX6ShrKwl0H\nwfNiwySGQ1+IB2K1n92du9o1zdV3hQCrYsAyoA117jx+6+ZR+7wt0V3gH36i8ECY\nWX/jaBzbb/TB/SHVJEH5gxWbSPwkMwq2+vrzkuhJlA/0NhTRwc4MQoLhqoDcgXEG\n8SfUJ4PmYyBboRmFyZbMkVLXscs00ef79FTSvFLGYEQRYV6qwb/0aAghvsVSWLZn\ndELK7zcw6hukJ41Adtc1V6syhJFtoEbY13MOL2EHoQIDAQABo1MwUTAdBgNVHQ4E\nFgQUfry/KDtamwMlRQsFPbBhzdv2U5cwHwYDVR0jBBgwFoAUfry/KDtamwMlRQsF\nPbBhzdv2U5cwDwYDVR0TAQH/BAUwAwEB/zANBgkqhkiG9w0BAQsFAAOCAQEAyYst\nVvewKRRpuYRWc4XG6WnYphUdyZLMoIlq0syZ1aj6YbqoK9NMHAYEnCvSov6zIZOa\ntrhuUcf9GFz5e0iJ2zIlDc312Iwsv41xiC/bs16kEn8Yf/SujEXasj7vmA3HrFWf\nwZTH/yFL5azo/f+lA1Q28YwqFpHmle0y0O53Uth4p0tmwlnu+CrO9fHp3kTlb7fD\n6mqfk9Nrt8tOC4aHYDoqtYUgZhx58xsHMOTetKeRlp8HMF9oROtriz4nYm6IhTwo\n5k1A13S3BjaxkZCyPXCgXssuXagNLasrr5Qq+Vgdb/nDhVehV8+Z4J0Ynzy9MZsE\nH1N1NfMtsA+PEqtPXA==\n-----END CERTIFICATE-----\n"),
				}
			}),
		},
		// The Secret layout from the identities guide must work for both CAPZ
		// (scope creation parses the certificate with the real credential
		// cache) and ASO (the copied keys).
		"should reconcile the documented certificate Secret layout": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certSecretIdentity,
				certSecret(map[string][]byte{
					"certificate": testPFX,
					"password":    []byte("test-password"),
				}),
				defaultCluster,
			},
			asoSecret: certASOSecret(testPFX, []byte("test-password")),
		},
		"should fail the documented certificate Secret layout with a wrong password": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certSecretIdentity,
				certSecret(map[string][]byte{
					"certificate": testPFX,
					"password":    []byte("wrong-password"),
				}),
				defaultCluster,
			},
			err: "decryption password incorrect",
		},
		"should reconcile a PEM certificate Secret without a password": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certSecretIdentity,
				certSecret(map[string][]byte{
					"certificate": testCert,
				}),
				defaultCluster,
			},
			asoSecret: certASOSecret(testCert, []byte("")),
		},
		"should reconcile a certificate Secret using the older clientSecret key": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certSecretIdentity,
				certSecret(map[string][]byte{
					"clientSecret": testCert,
				}),
				defaultCluster,
			},
			asoSecret: certASOSecret(testCert, []byte("")),
		},
		"should reconcile normally for AzureCluster with a certPath inside an allowed dir": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(allowedCertPath),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID":             []byte("123"),
					"AZURE_TENANT_ID":                   []byte("fooTenant"),
					"AZURE_CLIENT_ID":                   []byte("fooClient"),
					"AZURE_CLIENT_CERTIFICATE":          testCert,
					"AZURE_CLIENT_CERTIFICATE_PASSWORD": []byte(""),
				}
			}),
		},
		"should not copy a certPath file when certPath is disabled": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(outsideCertPath),
				defaultCluster,
			},
			err:   "reading certificates from the manager filesystem is disabled",
			event: "CertPathNotAllowed",
		},
		"should not copy a certPath file outside the allowed dirs": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(outsideCertPath),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      "is not inside a directory allowed by --identity-cert-path-allowed-dirs",
			event:    "CertPathNotAllowed",
		},
		"should not copy a certPath file that traverses out of the allowed dirs": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				certPathIdentity(allowedCertDir + "/../" + filepath.Base(filepath.Dir(outsideCertPath)) + "/token"),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      `must not contain ".."`,
		},
		"should delete a CAPZ-owned ASO secret holding a disallowed certPath file": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(outsideCertPath),
				staleCertSecret(),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      "is not inside a directory allowed by --identity-cert-path-allowed-dirs",
		},
		"should delete a CAPZ-owned ASO secret when certPath symlinks outside the allowed dir": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(escapeCertPath),
				staleCertSecret(),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      "resolves to a file outside the directory allowed by --identity-cert-path-allowed-dirs",
			event:    "CertPathNotAllowed",
		},
		"should delete a CAPZ-owned ASO secret when certPath is a dangling symlink outside the allowed dir": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(danglingCertPath),
				staleCertSecret(),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      "resolves to a file outside the directory allowed by --identity-cert-path-allowed-dirs",
			event:    "CertPathNotAllowed",
		},
		"should delete a CAPZ-owned ASO secret holding a disallowed certPath file when creating the scope fails first": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				legacyCredentialsIdentity(outsideCertPath),
				staleCertSecret(),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      "spec.userAssignedIdentityCredentialsPath is not allowed",
			event:    "CertPathNotAllowed",
		},
		"should delete a CAPZ-owned ASO secret for an AzureManagedControlPlane when creating the scope fails first": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				legacyCredentialsIdentity(escapeCertPath),
				getASOSecret(defaultAzureManagedControlPlane, func(s *corev1.Secret) {
					s.Data = map[string][]byte{"AZURE_CLIENT_CERTIFICATE": []byte(outsideFileContent)}
				}),
				defaultCluster,
			},
			certDirs: []string{allowedCertDir},
			err:      "resolves to a file outside the directory allowed by --identity-cert-path-allowed-dirs",
			event:    "CertPathNotAllowed",
		},
		"should defer deleting the ASO secret while paused when creating the scope fails first": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				legacyCredentialsIdentity(outsideCertPath),
				staleCertSecret(),
				getASOCluster(func(c *clusterv1.Cluster) {
					c.Spec.Paused = ptr.To(true)
				}),
			},
			certDirs:     []string{allowedCertDir},
			err:          "spec.userAssignedIdentityCredentialsPath is not allowed",
			event:        "CertPathNotAllowed",
			staleContent: true,
			asoSecret:    staleCertSecret(),
		},
		"should keep the ASO secret when creating the scope fails and certPath is allowed": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				legacyCredentialsIdentity(allowedCertPath),
				certASOSecret(testCert, []byte("")),
				defaultCluster,
			},
			certDirs:  []string{allowedCertDir},
			err:       "spec.userAssignedIdentityCredentialsPath is not allowed",
			noEvent:   "CertPathNotAllowed",
			asoSecret: certASOSecret(testCert, []byte("")),
		},
		"should keep the ASO secret of a WorkloadIdentity identity with an unused certPath when creating the scope fails": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef, func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = ""
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.WorkloadIdentity
					identity.Spec.CertPath = outsideCertPath
				}),
				unusedCertPathASOSecret("workloadidentity"),
				defaultCluster,
			},
			env:       map[string]string{"AZURE_SUBSCRIPTION_ID": ""},
			certDirs:  []string{allowedCertDir},
			err:       "subscriptionID is not set",
			noEvent:   "CertPathNotAllowed",
			asoSecret: unusedCertPathASOSecret("workloadidentity"),
		},
		"should keep the ASO secret of a UserAssignedMSI identity with an unused certPath when creating the scope fails": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef, func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = ""
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.UserAssignedMSI
					identity.Spec.CertPath = outsideCertPath
				}),
				unusedCertPathASOSecret("podidentity"),
				defaultCluster,
			},
			env:       map[string]string{"AZURE_SUBSCRIPTION_ID": ""},
			certDirs:  []string{allowedCertDir},
			err:       "subscriptionID is not set",
			noEvent:   "CertPathNotAllowed",
			asoSecret: unusedCertPathASOSecret("podidentity"),
		},
		"should keep the ASO secret when an allowed certPath cannot be read": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(filepath.Join(allowedCertDir, "missing.pem")),
				certASOSecret(testCert, []byte("")),
				defaultCluster,
			},
			certDirs:  []string{allowedCertDir},
			err:       "failed to read certificate file",
			noEvent:   "CertPathNotAllowed",
			asoSecret: certASOSecret(testCert, []byte("")),
		},
		"should defer deleting the ASO secret while the cluster is paused": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(outsideCertPath),
				staleCertSecret(),
				getASOCluster(func(c *clusterv1.Cluster) {
					c.Spec.Paused = ptr.To(true)
				}),
			},
			certDirs:     []string{allowedCertDir},
			err:          "is not inside a directory allowed by --identity-cert-path-allowed-dirs",
			event:        "CertPathNotAllowed",
			staleContent: true,
			asoSecret:    staleCertSecret(),
		},
		"should not delete a user-managed Secret when certPath is not allowed": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(identityRef),
				certPathIdentity(outsideCertPath),
				getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
					s.OwnerReferences = nil
					s.Data = map[string][]byte{"AZURE_SUBSCRIPTION_ID": []byte("user")}
				}),
				defaultCluster,
			},
			err: "reading certificates from the manager filesystem is disabled",
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.OwnerReferences = nil
				s.Data = map[string][]byte{"AZURE_SUBSCRIPTION_ID": []byte("user")}
			}),
		},
		"should reconcile normally for AzureCluster with an IdentityRef of type WorkloadIdentity": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = "WorkloadIdentity"
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AUTH_MODE":             []byte("workloadidentity"),
				}
			}),
		},
		"should reconcile normally for AzureManagedControlPlane with an IdentityRef of type WorkloadIdentity": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.WorkloadIdentity
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureManagedControlPlane, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AUTH_MODE":             []byte("workloadidentity"),
				}
			}),
		},
		"should delete leftover ASO secret when AzureCLI has no namespace credential": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
					s.Data = map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("123"),
					}
				}),
				defaultCluster,
			},
		},
		"should reconcile normally for AzureCluster with an IdentityRef of type AzureCLI": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				getASOCredentialSecret(),
				defaultCluster,
			},
		},
		"should delete leftover ASO secret when AzureCluster IdentityRef is AzureCLI": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				getASOCredentialSecret(),
				getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
					s.Data = map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("123"),
						"AZURE_TENANT_ID":       []byte("fooTenant"),
						"AZURE_CLIENT_ID":       []byte("fooClient"),
						"AZURE_CLIENT_SECRET":   []byte("fooSecret"),
					}
				}),
				defaultCluster,
			},
		},
		"should keep the ASO secret when AzureCLI subscription differs from ASO": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				getASOCredentialSecret(),
				getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
					s.Data = map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("123"),
						"AZURE_TENANT_ID":       []byte("fooTenant"),
						"AZURE_CLIENT_ID":       []byte("fooClient"),
						"AZURE_CLIENT_SECRET":   []byte("fooSecret"),
					}
				}),
				defaultCluster,
			},
			err: "does not match",
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AZURE_CLIENT_SECRET":   []byte("fooSecret"),
				}
			}),
		},
		"should reject AzureCLI when the namespace aso-credential subscription differs": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "aso-credential",
						Namespace: "default",
					},
					Data: map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("other-subscription"),
						"AZURE_TENANT_ID":       []byte("fooTenant"),
						"AZURE_CLIENT_ID":       []byte("fooClient"),
					},
				},
				defaultCluster,
			},
			err: "does not match",
		},
		"should reject AzureCLI when namespace aso-credential is missing client fields": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "aso-credential",
						Namespace: "default",
					},
					Data: map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
					},
				},
				defaultCluster,
			},
			err: "does not contain key",
		},
		"should not delete a user-managed Secret when AzureCLI has no per-cluster credential": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
				}),
				getASOCredentialSecret(),
				getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
					// The spoofed CAPZ label alone must not authorize deletion.
					s.OwnerReferences = nil
					s.Data = map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("user"),
					}
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.OwnerReferences = nil
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("user"),
				}
			}),
		},
		"should not use AzureCLI when the cluster namespace is not allowed": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.SubscriptionID = "fooSubscription"
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.AzureCLI
					identity.Spec.ClientID = ""
					identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{
						NamespaceList: []string{"other"},
					}
				}),
				getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
					s.Data = map[string][]byte{
						"AZURE_SUBSCRIPTION_ID": []byte("123"),
					}
				}),
				defaultCluster,
			},
			err: "allowed namespaces",
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
				}
			}),
		},
		"should reconcile normally for AzureCluster with an IdentityRef of type UserAssignedMSI": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.UserAssignedMSI
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AUTH_MODE":             []byte("podidentity"),
				}
			}),
		},
		"should reconcile normally for AzureManagedControlPlane with an IdentityRef of type UserAssignedMSI": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.UserAssignedMSI
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureManagedControlPlane, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
					"AUTH_MODE":             []byte("podidentity"),
				}
			}),
		},
		"should reconcile normally for AzureCluster with an IdentityRef of type UserAssignedIdentityCredential and no clientSecret": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.UserAssignedIdentityCredential
					identity.Spec.UserAssignedIdentityCredentialsPath = userAssignedIdentityCredentialsTestPath
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
				}
			}),
		},
		"should reconcile normally for AzureManagedControlPlane with an IdentityRef of type UserAssignedIdentityCredential and no clientSecret": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.UserAssignedIdentityCredential
					identity.Spec.UserAssignedIdentityCredentialsPath = userAssignedIdentityCredentialsTestPath
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureManagedControlPlane, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
				}
			}),
		},
		"should not read clientSecret for an IdentityRef of type UserAssignedIdentityCredential": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = infrav1.UserAssignedIdentityCredential
					identity.Spec.UserAssignedIdentityCredentialsPath = userAssignedIdentityCredentialsTestPath
					// The referenced Secret does not exist. Nothing from it is used for this type.
					identity.Spec.ClientSecret = corev1.SecretReference{
						Name:      "fooSecret",
						Namespace: "default",
					}
				}),
				defaultCluster,
			},
			asoSecret: getASOSecret(defaultAzureCluster, func(s *corev1.Secret) {
				s.Data = map[string][]byte{
					"AZURE_SUBSCRIPTION_ID": []byte("123"),
					"AZURE_TENANT_ID":       []byte("fooTenant"),
					"AZURE_CLIENT_ID":       []byte("fooClient"),
				}
			}),
		},
		"should fail if IdentityRef secret doesn't exist": {
			clusterName: defaultAzureManagedControlPlane.Name,
			objects: []runtime.Object{
				getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = defaultClusterIdentityType
					identity.Spec.ClientSecret = corev1.SecretReference{
						Name:      "fooSecret",
						Namespace: "default",
					}
				}),
				defaultCluster,
			},
			err: "secrets \"fooSecret\" not found",
		},
		"should return if cluster does not exist": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				defaultAzureCluster,
			},
			err: "failed to get Cluster default/my-cluster: clusters.cluster.x-k8s.io \"my-cluster\" not found",
		},
		"should return if cluster is paused": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				getASOCluster(func(c *clusterv1.Cluster) {
					c.Spec.Paused = ptr.To(true)
				}),
				getASOAzureCluster(func(c *infrav1.AzureCluster) {
					c.Spec.IdentityRef = &corev1.ObjectReference{
						Name:      "my-azure-cluster-identity",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
					identity.Spec.Type = defaultClusterIdentityType
					identity.Spec.ClientSecret = corev1.SecretReference{
						Name:      "fooSecret",
						Namespace: "default",
					}
				}),
				getASOAzureClusterIdentitySecret(),
			},
			event: "AzureCluster or linked Cluster is marked as paused. Won't reconcile",
		},
		"should return if azureCluster is not yet available": {
			clusterName: defaultAzureCluster.Name,
			objects: []runtime.Object{
				defaultCluster,
			},
			event: "AzureClusterObjectNotFound AzureCluster object default/my-azure-cluster not found",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			g.Expect(azure.SetIdentityCertPathAllowedDirs(tc.certDirs)).To(Succeed())
			t.Cleanup(func() { _ = azure.SetIdentityCertPathAllowedDirs(nil) })
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.objects...).Build()

			reconciler := &ASOSecretReconciler{
				Client:          clientBuilder,
				Recorder:        record.NewFakeRecorder(128),
				CredentialCache: azure.NewCredentialCache(),
			}

			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
				NamespacedName: types.NamespacedName{
					Namespace: "default",
					Name:      tc.clusterName,
				},
			})

			existingASOSecret := &corev1.Secret{}
			asoSecretErr := clientBuilder.Get(t.Context(), types.NamespacedName{
				Namespace: defaultASOSecret.Namespace,
				Name:      defaultASOSecret.Name,
			}, existingASOSecret)

			if tc.asoSecret != nil {
				g.Expect(asoSecretErr).NotTo(HaveOccurred())
				g.Expect(tc.asoSecret.Data).To(BeEquivalentTo(existingASOSecret.Data))
			} else {
				g.Expect(asoSecretErr).To(HaveOccurred())
			}

			if tc.err != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.err)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			if tc.event != "" {
				g.Expect(reconciler.Recorder.(*record.FakeRecorder).Events).To(Receive(ContainSubstring(tc.event)))
			}
			if tc.noEvent != "" {
				events := reconciler.Recorder.(*record.FakeRecorder).Events
				for len(events) > 0 {
					g.Expect(<-events).NotTo(ContainSubstring(tc.noEvent))
				}
			}
			if tc.staleContent {
				return
			}

			// A file outside the allowed dirs must never end up in any Secret.
			secrets := &corev1.SecretList{}
			g.Expect(clientBuilder.List(t.Context(), secrets)).To(Succeed())
			for _, secret := range secrets.Items {
				for key, value := range secret.Data {
					g.Expect(string(value)).NotTo(ContainSubstring(outsideFileContent), "Secret %s/%s key %s", secret.Namespace, secret.Name, key)
				}
			}
			if err != nil {
				g.Expect(err.Error()).NotTo(ContainSubstring(outsideFileContent))
			}
		})
	}
}

// TestCreateSecretFromClusterIdentityCertPathNotAllowed checks the ASO secret
// read site on its own. Reconcile also fails earlier, while building the
// cluster scope, so this guards the copy into the Secret if that changes.
func TestCreateSecretFromClusterIdentityCertPathNotAllowed(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())

	const outsideFileContent = "manager-readable-secret-content"
	outsideCertPath := filepath.Join(t.TempDir(), "token")
	g.Expect(os.WriteFile(outsideCertPath, []byte(outsideFileContent), 0o600)).To(Succeed())
	allowedCertDir := t.TempDir()

	for name, certDirs := range map[string][]string{
		"certPath disabled":        nil,
		"certPath outside allowed": {allowedCertDir},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(azure.SetIdentityCertPathAllowedDirs(certDirs)).To(Succeed())
			t.Cleanup(func() { _ = azure.SetIdentityCertPathAllowedDirs(nil) })

			identity := getASOAzureClusterIdentity(func(identity *infrav1.AzureClusterIdentity) {
				identity.Spec.Type = infrav1.ServicePrincipalCertificate
				identity.Spec.CertPath = outsideCertPath
			})
			reconciler := &ASOSecretReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(identity).Build(),
			}
			secret, err := reconciler.createSecretFromClusterIdentity(t.Context(),
				&corev1.ObjectReference{Name: identity.Name, Namespace: identity.Namespace},
				getASOCluster(), scope.AzureClients{})
			g.Expect(errors.Is(err, azure.ErrCertPathNotAllowed)).To(BeTrue(), "got %v", err)
			g.Expect(secret).To(BeNil())
		})
	}
}

func getASOCluster(changes ...func(*clusterv1.Cluster)) *clusterv1.Cluster {
	input := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-cluster",
			Namespace: "default",
		},
		Spec: clusterv1.ClusterSpec{
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrav1.GroupVersion.Group,
			},
		},
		Status: clusterv1.ClusterStatus{
			Initialization: clusterv1.ClusterInitializationStatus{
				InfrastructureProvisioned: ptr.To(true),
			},
		},
	}

	for _, change := range changes {
		change(input)
	}

	return input
}

func getASOAzureCluster(changes ...func(*infrav1.AzureCluster)) *infrav1.AzureCluster {
	input := &infrav1.AzureCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-azure-cluster",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "Cluster",
					Name:       "my-cluster",
				},
			},
		},
		Spec: infrav1.AzureClusterSpec{
			AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
				SubscriptionID: "123",
			},
		},
	}
	for _, change := range changes {
		change(input)
	}

	return input
}

func getASOAzureManagedControlPlane(changes ...func(*infrav1.AzureManagedControlPlane)) *infrav1.AzureManagedControlPlane {
	input := &infrav1.AzureManagedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-azure-managed-control-plane",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					Name:       "my-cluster",
					Kind:       "Cluster",
					APIVersion: clusterv1.GroupVersion.String(),
				},
			},
		},
		Spec: infrav1.AzureManagedControlPlaneSpec{},
		Status: infrav1.AzureManagedControlPlaneStatus{
			Ready:       true,
			Initialized: true,
		},
	}
	for _, change := range changes {
		change(input)
	}

	return input
}

func getASOAzureClusterIdentity(changes ...func(identity *infrav1.AzureClusterIdentity)) *infrav1.AzureClusterIdentity {
	input := &infrav1.AzureClusterIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-azure-cluster-identity",
			Namespace: "default",
		},
		Spec: infrav1.AzureClusterIdentitySpec{
			ClientID: "fooClient",
			TenantID: "fooTenant",
		},
	}

	for _, change := range changes {
		change(input)
	}

	return input
}

func getASOAzureClusterIdentitySecret(changes ...func(secret *corev1.Secret)) *corev1.Secret {
	input := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fooSecret",
			Namespace: "default",
		},
		Data: map[string][]byte{
			"clientSecret": []byte("fooSecret"),
		},
	}

	for _, change := range changes {
		change(input)
	}

	return input
}

func getASOSecret(cluster client.Object, changes ...func(secret *corev1.Secret)) *corev1.Secret {
	input := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-cluster-aso-secret",
			Namespace: "default",
			Labels: map[string]string{
				"my-cluster": "owned",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: cluster.GetObjectKind().GroupVersionKind().GroupVersion().String(),
					Kind:       cluster.GetObjectKind().GroupVersionKind().Kind,
					Name:       cluster.GetName(),
					UID:        cluster.GetUID(),
					Controller: ptr.To(true),
				},
			},
		},
		Data: map[string][]byte{
			"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
		},
	}

	for _, change := range changes {
		change(input)
	}

	return input
}

func getASOCredentialSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "aso-credential",
			Namespace: "default",
		},
		Data: map[string][]byte{
			"AZURE_SUBSCRIPTION_ID": []byte("fooSubscription"),
			"AZURE_TENANT_ID":       []byte("fooTenant"),
			"AZURE_CLIENT_ID":       []byte("fooClient"),
		},
	}
}

// TestDeleteOwnedASOSecretPreconditions checks that the delete only removes the
// Secret whose ownership was checked: here a user takes the Secret over between
// the reconciler's GET and DELETE.
func TestDeleteOwnedASOSecretPreconditions(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())

	azureCluster := getASOAzureCluster()
	asoSecret := getASOSecret(azureCluster)
	handedOver := false
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(asoSecret).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*corev1.Secret); ok && !handedOver {
					handedOver = true
					userSecret := obj.DeepCopyObject().(*corev1.Secret)
					userSecret.OwnerReferences = nil
					userSecret.Data = map[string][]byte{"user": []byte("data")}
					return c.Update(ctx, userSecret)
				}
				return nil
			},
		}).
		Build()

	reconciler := &ASOSecretReconciler{Client: kubeClient}
	err := reconciler.deleteOwnedASOSecret(t.Context(), getASOCluster(), asoSecretOwnerRef(azureCluster))
	g.Expect(apierrors.IsConflict(errors.Cause(err))).To(BeTrue(), "got %v", err)

	remaining := &corev1.Secret{}
	g.Expect(kubeClient.Get(t.Context(), client.ObjectKeyFromObject(asoSecret), remaining)).To(Succeed())
	g.Expect(remaining.Data).To(HaveKey("user"))
}
