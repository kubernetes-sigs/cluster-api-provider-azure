/*
Copyright 2024 The Kubernetes Authors.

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
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/cluster-api/controllers/remote"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/cluster-api-provider-azure/azure"
)

const workloadKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: workload
  cluster:
    server: https://workload.example.com
contexts:
- name: workload
  context:
    cluster: workload
current-context: workload`

func TestWorkloadRESTConfig(t *testing.T) {
	for _, source := range []string{MachinePoolMachineScopeName, managedControlPlaneScopeName} {
		t.Run(source, func(t *testing.T) {
			g := NewWithT(t)
			config, err := workloadRESTConfig([]byte(workloadKubeconfig), source)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(config.UserAgent).To(Equal(remote.DefaultClusterAPIUserAgent(source)))
			g.Expect(config.Timeout).To(Equal(10 * time.Second))
		})
	}
}

func TestGetWorkloadClient(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	key := client.ObjectKey{Namespace: "test", Name: "workload"}
	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	_, err := getWorkloadClient(ctx, MachinePoolMachineScopeName, c, key)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secret.Name(key.Name, secret.Kubeconfig), Namespace: key.Namespace},
		Data:       map[string][]byte{secret.KubeconfigDataName: []byte("invalid")},
	}
	g.Expect(c.Create(ctx, s)).To(Succeed())
	_, err = getWorkloadClient(ctx, MachinePoolMachineScopeName, c, key)
	g.Expect(err).To(MatchError(ContainSubstring("parse kubeconfig for cluster test/workload")))

	s.Data[secret.KubeconfigDataName] = []byte(workloadKubeconfig)
	g.Expect(c.Update(ctx, s)).To(Succeed())
	workload, err := getWorkloadClient(ctx, MachinePoolMachineScopeName, c, key)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(workload.Scheme()).To(BeIdenticalTo(c.Scheme()))

	// Malformed CA data parses as kubeconfig but fails when client.New sets up TLS.
	s.Data[secret.KubeconfigDataName] = bytes.Replace(s.Data[secret.KubeconfigDataName],
		[]byte("    server:"), []byte("    certificate-authority-data: YmFk\n    server:"), 1)
	g.Expect(c.Update(ctx, s)).To(Succeed())
	_, err = getWorkloadClient(ctx, MachinePoolMachineScopeName, c, key)
	g.Expect(err).To(MatchError(ContainSubstring("create workload client for cluster test/workload:")))
	g.Expect(errors.Unwrap(err)).To(HaveOccurred())
}

// validUSSecEnvFile is a sample Azure environment file for the USSec (IL6)
// cloud. The endpoints use example.com placeholders rather than real IL6
// domains so the fixture is safe to commit.
const validUSSecEnvFile = `{
	"name": "AzureUSSecCloud",
	"resourceManagerEndpoint": "https://management.example.com/",
	"activeDirectoryEndpoint": "https://login.example.com/",
	"tokenAudience": "https://management.example.com/",
	"resourceManagerVMDNSSuffix": "cloudapp.example.com"
}`

// validUSNatEnvFile is a sample Azure environment file for the USNat (IL7)
// cloud. The endpoints use example.net placeholders rather than real IL7
// domains so the fixture is safe to commit. They are deliberately different
// from the USSec fixture, and the token audience differs from the resource
// manager endpoint, so a test fails if a value is read from the wrong field.
const validUSNatEnvFile = `{
	"name": "AzureUSNatCloud",
	"resourceManagerEndpoint": "https://management.example.net/",
	"activeDirectoryEndpoint": "https://login.example.net/",
	"tokenAudience": "https://audience.example.net/",
	"resourceManagerVMDNSSuffix": "cloudapp.example.net"
}`

// writeEnvFile writes contents to a temporary environment file and points
// AZURE_ENVIRONMENT_FILEPATH at it for the duration of the test.
func writeEnvFile(t *testing.T, g *WithT, contents string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "environment.json")
	g.Expect(os.WriteFile(path, []byte(contents), 0o600)).To(Succeed())
	t.Setenv("AZURE_ENVIRONMENT_FILEPATH", path)
}

func TestLoadCloudEnvironmentFromFile(t *testing.T) {
	tests := []struct {
		name        string
		contents    string
		setEnv      bool
		expectErr   bool
		expectedRM  string
		expectedAD  string
		expectedAud string
	}{
		{
			name:        "valid USSec environment file loads all endpoints",
			contents:    validUSSecEnvFile,
			setEnv:      true,
			expectedRM:  "https://management.example.com/",
			expectedAD:  "https://login.example.com/",
			expectedAud: "https://management.example.com/",
		},
		{
			name:        "valid USNat environment file loads all endpoints",
			contents:    validUSNatEnvFile,
			setEnv:      true,
			expectedRM:  "https://management.example.net/",
			expectedAD:  "https://login.example.net/",
			expectedAud: "https://audience.example.net/",
		},
		{
			name:      "unset environment variable returns an error",
			setEnv:    false,
			expectErr: true,
		},
		{
			name:      "malformed JSON returns an error",
			contents:  `{not valid json`,
			setEnv:    true,
			expectErr: true,
		},
		{
			name: "missing resourceManagerEndpoint returns an error",
			contents: `{
				"name": "AzureUSSecCloud",
				"activeDirectoryEndpoint": "https://login.example.com/",
				"tokenAudience": "https://management.example.com/"
			}`,
			setEnv:    true,
			expectErr: true,
		},
		{
			name: "missing activeDirectoryEndpoint returns an error",
			contents: `{
				"name": "AzureUSSecCloud",
				"resourceManagerEndpoint": "https://management.example.com/",
				"tokenAudience": "https://management.example.com/"
			}`,
			setEnv:    true,
			expectErr: true,
		},
		{
			name: "missing tokenAudience returns an error",
			contents: `{
				"name": "AzureUSSecCloud",
				"resourceManagerEndpoint": "https://management.example.com/",
				"activeDirectoryEndpoint": "https://login.example.com/"
			}`,
			setEnv:    true,
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			if tt.setEnv {
				writeEnvFile(t, g, tt.contents)
			} else {
				t.Setenv("AZURE_ENVIRONMENT_FILEPATH", "")
			}
			env, err := loadCloudEnvironmentFromFile()
			if tt.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(env.ResourceManagerEndpoint).To(Equal(tt.expectedRM))
			g.Expect(env.ActiveDirectoryEndpoint).To(Equal(tt.expectedAD))
			g.Expect(env.TokenAudience).To(Equal(tt.expectedAud))
		})
	}
}

func TestLoadCloudEnvironmentFromFileMissingFile(t *testing.T) {
	g := NewWithT(t)
	t.Setenv("AZURE_ENVIRONMENT_FILEPATH", filepath.Join(t.TempDir(), "does-not-exist.json"))
	_, err := loadCloudEnvironmentFromFile()
	g.Expect(err).To(HaveOccurred())
}

func TestGetSettingsFromEnvironmentAirGapped(t *testing.T) {
	tests := []struct {
		name             string
		cloudName        string
		envFile          string
		expectedRM       string
		expectedVMDNS    string
		expectedAD       string
		expectedAudience string
	}{
		{
			name:             "USSec",
			cloudName:        azure.USSecCloudName,
			envFile:          validUSSecEnvFile,
			expectedRM:       "https://management.example.com/",
			expectedVMDNS:    "cloudapp.example.com",
			expectedAD:       "https://login.example.com/",
			expectedAudience: "https://management.example.com/",
		},
		{
			name:             "USNat",
			cloudName:        azure.USNatCloudName,
			envFile:          validUSNatEnvFile,
			expectedRM:       "https://management.example.net/",
			expectedVMDNS:    "cloudapp.example.net",
			expectedAD:       "https://login.example.net/",
			expectedAudience: "https://audience.example.net/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			writeEnvFile(t, g, tt.envFile)

			c := &AzureClients{}
			g.Expect(c.getSettingsFromEnvironment(tt.cloudName)).To(Succeed())

			g.Expect(c.CloudEnvironment()).To(Equal(tt.cloudName))
			g.Expect(c.ResourceManagerEndpoint).To(Equal(tt.expectedRM))
			g.Expect(c.ResourceManagerVMDNSSuffix).To(Equal(tt.expectedVMDNS))

			cfg := c.CloudConfiguration()
			g.Expect(cfg.ActiveDirectoryAuthorityHost).To(Equal(tt.expectedAD))
			g.Expect(cfg.Services[cloud.ResourceManager].Endpoint).To(Equal(tt.expectedRM))
			g.Expect(cfg.Services[cloud.ResourceManager].Audience).To(Equal(tt.expectedAudience))
		})

		t.Run(tt.name+" missing environment file", func(t *testing.T) {
			g := NewWithT(t)
			t.Setenv("AZURE_ENVIRONMENT_FILEPATH", "")

			c := &AzureClients{}
			g.Expect(c.getSettingsFromEnvironment(tt.cloudName)).To(MatchError(ContainSubstring(tt.cloudName)))
		})
	}
}
