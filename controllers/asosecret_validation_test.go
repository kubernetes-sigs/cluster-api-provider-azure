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

package controllers

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
)

// TestASOSecretCredentialValidation checks that CAPZ only copies a credential it has validated.
func TestASOSecretCredentialValidation(t *testing.T) {
	const identityNS = "identity-ns"
	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)

	// ASO's certificate credential only accepts RSA keys.
	newKey := func() *rsa.PrivateKey {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	newECDSAKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	keyPEM := func(key crypto.Signer) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	certPEM := func(key crypto.Signer) []byte {
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	key := newKey()
	matchingPair := append(keyPEM(key), certPEM(key)...)
	mismatchedPair := append(keyPEM(newKey()), certPEM(key)...)
	ecdsaKey := newECDSAKey()
	ecdsaPair := append(keyPEM(ecdsaKey), certPEM(ecdsaKey)...)
	writeFile := func(t *testing.T, content []byte) string {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "cert.pem")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		// certPath is read only inside directories the operator allows.
		if err := azure.SetIdentityCertPathAllowedDirs([]string{dir}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = azure.SetIdentityCertPathAllowedDirs(nil) })
		return path
	}

	owner := getASOAzureCluster(func(c *infrav1.AzureCluster) {
		c.Spec.IdentityRef = &corev1.ObjectReference{Name: "current", Namespace: identityNS}
	})
	identity := func(idType infrav1.IdentityType, changes ...func(*infrav1.AzureClusterIdentity)) *infrav1.AzureClusterIdentity {
		i := getASOAzureClusterIdentity(func(i *infrav1.AzureClusterIdentity) {
			i.Name, i.Namespace, i.UID = "current", identityNS, "current-uid"
			i.Spec.Type = idType
			i.Spec.ClientSecret = corev1.SecretReference{Name: "fooSecret", Namespace: identityNS}
			i.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{}
		})
		for _, change := range changes {
			change(i)
		}
		return i
	}
	identitySecret := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fooSecret", Namespace: identityNS}, Data: data}
	}
	run := func(t *testing.T, objs ...client.Object) (*corev1.Secret, error) {
		t.Helper()
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, owner.DeepCopy(), getASOCluster())...).Build()
		r := &ASOSecretReconciler{Client: c, Recorder: record.NewFakeRecorder(16), CredentialCache: azure.NewCredentialCache()}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
		s := &corev1.Secret{}
		if getErr := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "my-cluster-aso-secret"}, s); getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				t.Fatal(getErr)
			}
			return nil, err
		}
		return s, err
	}

	t.Run("a missing client secret doesn't replace a working credential", func(t *testing.T) {
		working := getASOSecret(owner, func(s *corev1.Secret) {
			s.Annotations = map[string]string{asoSecretIdentityAnnotation: identityNS + "/current", asoSecretIdentityUIDAnnotation: "current-uid"}
			s.Data["AZURE_CLIENT_SECRET"] = []byte("old-password")
		})
		for name, data := range map[string]map[string][]byte{
			"key missing": {"other": []byte("x")},
			"key empty":   {"clientSecret": {}},
		} {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				s, err := run(t, identity(infrav1.ServicePrincipal), identitySecret(data), working.DeepCopy())
				g.Expect(err).To(MatchError(ContainSubstring("has no clientSecret")))
				g.Expect(s).NotTo(BeNil())
				g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_SECRET", []byte("old-password")))
			})
		}
	})

	t.Run("certPath is ignored for a non-certificate identity", func(t *testing.T) {
		g := NewWithT(t)
		path := writeFile(t, []byte("not a certificate, maybe someone's file"))
		s, err := run(t, identity(infrav1.ServicePrincipal, func(i *infrav1.AzureClusterIdentity) { i.Spec.CertPath = path }),
			identitySecret(map[string][]byte{"clientSecret": []byte("fooSecret")}))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_SECRET", []byte("fooSecret")))
		g.Expect(s.Data).NotTo(HaveKey("AZURE_CLIENT_CERTIFICATE"))
	})

	certIdentity := func(path string) *infrav1.AzureClusterIdentity {
		return identity(infrav1.ServicePrincipalCertificate, func(i *infrav1.AzureClusterIdentity) {
			i.Spec.CertPath = path
			i.Spec.ClientSecret = corev1.SecretReference{}
		})
	}

	t.Run("a valid certificate file is copied", func(t *testing.T) {
		g := NewWithT(t)
		s, err := run(t, certIdentity(writeFile(t, matchingPair)))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_CERTIFICATE", matchingPair))
	})

	t.Run("the validation matches what the Azure SDK's certificate credential accepts", func(t *testing.T) {
		g := NewWithT(t)
		credential := func(pair []byte) error {
			certs, key, err := azidentity.ParseCertificates(pair, nil)
			if err != nil {
				return err
			}
			_, err = azidentity.NewClientCertificateCredential("fooTenant", "fooClient", certs, key, nil)
			return err
		}
		g.Expect(credential(matchingPair)).To(Succeed())
		g.Expect(validateASOSecretCredential(infrav1.ServicePrincipalCertificate, map[string][]byte{"AZURE_CLIENT_CERTIFICATE": matchingPair})).To(Succeed())
		g.Expect(credential(ecdsaPair)).To(MatchError(ContainSubstring("RSA")))
		g.Expect(validateASOSecretCredential(infrav1.ServicePrincipalCertificate, map[string][]byte{"AZURE_CLIENT_CERTIFICATE": ecdsaPair})).NotTo(Succeed())
	})

	t.Run("a certificate file that isn't a valid certificate and key is not published", func(t *testing.T) {
		for name, content := range map[string][]byte{
			"unrelated file":                    []byte("root:x:0:0:root:/root:/bin/bash\n"),
			"certificate without its key":       certPEM(key),
			"key that doesn't match the cert":   mismatchedPair,
			"matching ECDSA pair ASO can't use": ecdsaPair,
		} {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				s, err := run(t, certIdentity(writeFile(t, content)))
				g.Expect(err).To(MatchError(ContainSubstring("AzureClusterIdentity certificate")))
				g.Expect(s).To(BeNil(), "nothing may be published")
			})
		}
	})

	t.Run("rotating to an ECDSA certificate leaves a working credential untouched", func(t *testing.T) {
		g := NewWithT(t)
		working := getASOSecret(owner, func(s *corev1.Secret) {
			s.Annotations = map[string]string{asoSecretIdentityAnnotation: identityNS + "/current", asoSecretIdentityUIDAnnotation: "current-uid"}
			s.Data["AZURE_CLIENT_CERTIFICATE"] = matchingPair
			s.Data["AZURE_CLIENT_CERTIFICATE_PASSWORD"] = []byte{}
		})
		s, err := run(t, identity(infrav1.ServicePrincipalCertificate), identitySecret(map[string][]byte{"certificate": ecdsaPair}), working)
		g.Expect(err).To(MatchError(ContainSubstring("must be an RSA key")))
		g.Expect(s).NotTo(BeNil())
		g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_CERTIFICATE", matchingPair))
	})

	t.Run("a certificate Secret is validated too", func(t *testing.T) {
		g := NewWithT(t)
		s, err := run(t, identity(infrav1.ServicePrincipalCertificate), identitySecret(map[string][]byte{"certificate": mismatchedPair}))
		g.Expect(err).To(MatchError(ContainSubstring("doesn't match its private key")))
		g.Expect(s).To(BeNil())

		s, err = run(t, identity(infrav1.ServicePrincipalCertificate), identitySecret(map[string][]byte{"certificate": matchingPair}))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_CERTIFICATE", matchingPair))
	})
}
