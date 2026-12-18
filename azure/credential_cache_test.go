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

package azure

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
)

type fakeTokenCredential struct {
	tenantID string
}

func (t fakeTokenCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{}, nil
}

func TestGetOrStore(t *testing.T) {
	g := NewGomegaWithT(t)

	credCache := &credentialCache{
		mut:   new(sync.Mutex),
		cache: make(map[credentialCacheKey]azcore.TokenCredential),
	}

	newCredCount := 0
	newCredFunc := func(cred fakeTokenCredential, err error) func() (azcore.TokenCredential, error) {
		return func() (azcore.TokenCredential, error) {
			newCredCount++
			return cred, err
		}
	}

	// the first call for a new key should invoke newCredFunc
	cred, err := credCache.getOrStore(credentialCacheKey{tenantID: "1"}, newCredFunc(fakeTokenCredential{tenantID: "1"}, nil))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cred).To(Equal(fakeTokenCredential{tenantID: "1"}))
	g.Expect(newCredCount).To(Equal(1))

	// subsequent calls for the same key should not create a new credential
	cred, err = credCache.getOrStore(credentialCacheKey{tenantID: "1"}, newCredFunc(fakeTokenCredential{tenantID: "1"}, nil))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cred).To(Equal(fakeTokenCredential{tenantID: "1"}))
	g.Expect(newCredCount).To(Equal(1))
	cred, err = credCache.getOrStore(credentialCacheKey{tenantID: "1"}, newCredFunc(fakeTokenCredential{tenantID: "1"}, nil))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cred).To(Equal(fakeTokenCredential{tenantID: "1"}))
	g.Expect(newCredCount).To(Equal(1))

	expectedErr := errors.New("an error")
	cred, err = credCache.getOrStore(credentialCacheKey{tenantID: "2"}, newCredFunc(fakeTokenCredential{tenantID: "2"}, expectedErr))
	g.Expect(err).To(MatchError(expectedErr))
	g.Expect(cred).To(BeNil())
	g.Expect(newCredCount).To(Equal(2))
}

func TestGetOrStoreRace(t *testing.T) {
	// This test makes no assertions, it only fails when the race detector finds race conditions.

	credCache := &credentialCache{
		mut:   new(sync.Mutex),
		cache: make(map[credentialCacheKey]azcore.TokenCredential),
	}
	newCredFunc := func(cred fakeTokenCredential, err error) func() (azcore.TokenCredential, error) {
		return func() (azcore.TokenCredential, error) {
			return cred, err
		}
	}

	wg := new(sync.WaitGroup)
	n := 1000
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = credCache.getOrStore(credentialCacheKey{tenantID: strconv.Itoa(i % 100)}, newCredFunc(fakeTokenCredential{}, nil))
		}()
	}
	wg.Wait()
}

func TestGetOrStoreAzureCLI(t *testing.T) {
	g := NewGomegaWithT(t)
	cache := NewCredentialCache()

	first, err := cache.GetOrStoreAzureCLI(&azidentity.AzureCLICredentialOptions{TenantID: "tenant-a"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(first).NotTo(BeNil())

	second, err := cache.GetOrStoreAzureCLI(&azidentity.AzureCLICredentialOptions{TenantID: "tenant-a"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(second).To(BeIdenticalTo(first))

	other, err := cache.GetOrStoreAzureCLI(&azidentity.AzureCLICredentialOptions{TenantID: "tenant-b"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(other).NotTo(BeIdenticalTo(first))

	empty, err := cache.GetOrStoreAzureCLI(nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(empty).NotTo(BeIdenticalTo(first))

	withSub, err := cache.GetOrStoreAzureCLI(&azidentity.AzureCLICredentialOptions{Subscription: "sub-a"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(withSub).NotTo(BeIdenticalTo(first))
	g.Expect(withSub).NotTo(BeIdenticalTo(empty))

	withSubAgain, err := cache.GetOrStoreAzureCLI(&azidentity.AzureCLICredentialOptions{Subscription: "sub-a"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(withSubAgain).To(BeIdenticalTo(withSub))

	otherSub, err := cache.GetOrStoreAzureCLI(&azidentity.AzureCLICredentialOptions{Subscription: "sub-b"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(otherSub).NotTo(BeIdenticalTo(withSub))
}

// uamiCountingFactory counts user-assigned identity credentials it creates.
// Other credential types are not used by the test and would panic.
type uamiCountingFactory struct {
	credentialFactory
	paths []string
}

func (f *uamiCountingFactory) newUserAssignedManagedIdentityCredentials(_ context.Context, credsPath string, _ azcore.ClientOptions, _ *logr.Logger) (azcore.TokenCredential, error) {
	f.paths = append(f.paths, credsPath)
	return &fakeTokenCredential{tenantID: credsPath}, nil
}

// TestGetOrStoreUserAssignedManagedIdentityCredentialsKeysOnPath checks that
// identities that use different credentials files never share a credential.
func TestGetOrStoreUserAssignedManagedIdentityCredentialsKeysOnPath(t *testing.T) {
	g := NewGomegaWithT(t)
	factory := &uamiCountingFactory{}
	cache := &credentialCache{
		mut:         new(sync.Mutex),
		cache:       make(map[credentialCacheKey]azcore.TokenCredential),
		credFactory: factory,
	}
	get := func(credsPath string) azcore.TokenCredential {
		t.Helper()
		cred, err := cache.GetOrStoreUserAssignedManagedIdentityCredentials(t.Context(), credsPath, azcore.ClientOptions{}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		return cred
	}

	teamA := get("/etc/capz/mi/team-a.json")
	teamB := get("/etc/capz/mi/team-b.json")
	g.Expect(teamB).NotTo(BeIdenticalTo(teamA))
	g.Expect(factory.paths).To(Equal([]string{"/etc/capz/mi/team-a.json", "/etc/capz/mi/team-b.json"}))

	// The same file, spelled the same or with redundant separators, reuses the credential.
	g.Expect(get("/etc/capz/mi/team-a.json")).To(BeIdenticalTo(teamA))
	g.Expect(get("/etc/capz//mi/./team-a.json")).To(BeIdenticalTo(teamA))
	g.Expect(get("/etc/capz/mi/team-b.json")).To(BeIdenticalTo(teamB))
	g.Expect(factory.paths).To(HaveLen(2))

	// A different cloud still gets its own credential.
	other, err := cache.GetOrStoreUserAssignedManagedIdentityCredentials(t.Context(), "/etc/capz/mi/team-a.json",
		azcore.ClientOptions{Cloud: cloud.AzureChina}, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(other).NotTo(BeIdenticalTo(teamA))
	g.Expect(factory.paths).To(HaveLen(3))
}
