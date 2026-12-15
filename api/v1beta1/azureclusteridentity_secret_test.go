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
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAzureClusterIdentityClientSecretNamespace(t *testing.T) {
	tests := []struct {
		name              string
		identityNamespace string
		secretNamespace   string
		want              string
		wantErr           bool
	}{
		{
			name:              "empty secret namespace resolves to the identity namespace",
			identityNamespace: "tenant-a",
			want:              "tenant-a",
		},
		{
			name:              "matching secret namespace is allowed",
			identityNamespace: "tenant-a",
			secretNamespace:   "tenant-a",
			want:              "tenant-a",
		},
		{
			name:              "secret in another namespace is rejected",
			identityNamespace: "tenant-a",
			secretNamespace:   "capz-system",
			wantErr:           true,
		},
		{
			name:            "secret namespace on an identity without a namespace is rejected",
			secretNamespace: "capz-system",
			wantErr:         true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			identity := &AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: tc.identityNamespace},
				Spec: AzureClusterIdentitySpec{
					ClientSecret: corev1.SecretReference{Name: "secret", Namespace: tc.secretNamespace},
				},
			}
			got, err := identity.ClientSecretNamespace()
			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
				g.Expect(errors.Is(err, ErrClientSecretNamespaceNotAllowed)).To(BeTrue())
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tc.want))
		})
	}
}
