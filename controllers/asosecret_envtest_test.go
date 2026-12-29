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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/internal/test"
	"sigs.k8s.io/cluster-api-provider-azure/util/aso"
)

// asoSecretEnvtestWatchFilter is the watch-filter value of the ASO secret controller in the envtest suite.
const asoSecretEnvtestWatchFilter = "aso-secret-envtest"

// These specs run the ASO secret controllers in a manager against a real API server, so the watches,
// cache indexes and the revocation controller are exercised together.
var _ = Describe("ASO credential secret revocation", func() {
	const timeout, interval = 30 * time.Second, 250 * time.Millisecond

	It("revokes and restores issued credentials as identities and namespaces change", func(ctx SpecContext) {
		c := testEnv.Client
		// Checks read from the API server: the manager's client reads from a cache that can lag.
		apiReader := testEnv.GetAPIReader()
		tenantNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   test.RandomName("tenant", 10),
			Labels: map[string]string{"team": "a"},
		}}
		identityNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: test.RandomName("identities", 10)}}
		Expect(c.Create(ctx, tenantNS)).To(Succeed())
		Expect(c.Create(ctx, identityNS)).To(Succeed())

		newIdentity := func(name string) *infrav1.AzureClusterIdentity {
			Expect(c.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-secret", Namespace: identityNS.Name},
				Data:       map[string][]byte{"clientSecret": []byte("fooSecret")},
			})).To(Succeed())
			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: identityNS.Name},
				Spec: infrav1.AzureClusterIdentitySpec{
					Type:              infrav1.ServicePrincipal,
					TenantID:          "fooTenant",
					ClientID:          "fooClient",
					ClientSecret:      corev1.SecretReference{Name: name + "-secret", Namespace: identityNS.Name},
					AllowedNamespaces: &infrav1.AllowedNamespaces{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}},
				},
			}
			Expect(c.Create(ctx, identity)).To(Succeed())
			return identity
		}
		setAllowed := func(identity *infrav1.AzureClusterIdentity, allowed *infrav1.AllowedNamespaces) {
			Eventually(func() error {
				if err := c.Get(ctx, client.ObjectKeyFromObject(identity), identity); err != nil {
					return err
				}
				identity.Spec.AllowedNamespaces = allowed
				return c.Update(ctx, identity)
			}, timeout, interval).Should(Succeed())
		}
		secretExists := func(name string) func() bool {
			return func() bool {
				err := apiReader.Get(ctx, client.ObjectKey{Namespace: tenantNS.Name, Name: name}, &corev1.Secret{})
				Expect(client.IgnoreNotFound(err)).To(Succeed())
				return !apierrors.IsNotFound(err)
			}
		}
		setTeamLabel := func(team string) {
			Eventually(func() error {
				if err := c.Get(ctx, client.ObjectKeyFromObject(tenantNS), tenantNS); err != nil {
					return err
				}
				tenantNS.Labels = map[string]string{"team": team}
				return c.Update(ctx, tenantNS)
			}, timeout, interval).Should(Succeed())
		}

		identity := newIdentity("current")
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: tenantNS.Name},
			Spec: clusterv1.ClusterSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrav1.GroupVersion.Group, Kind: infrav1.AzureClusterKind, Name: "workload",
			}},
		}
		Expect(c.Create(ctx, cluster)).To(Succeed())
		azureCluster := &infrav1.AzureCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "workload",
				Namespace: tenantNS.Name,
				Labels:    map[string]string{clusterv1.WatchLabel: asoSecretEnvtestWatchFilter},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: cluster.Name, UID: cluster.UID,
				}},
			},
			Spec: infrav1.AzureClusterSpec{
				AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
					SubscriptionID: "123",
					Location:       "westus2",
					IdentityRef:    &corev1.ObjectReference{Name: identity.Name, Namespace: identityNS.Name},
				},
			},
		}
		Expect(c.Create(ctx, azureCluster)).To(Succeed())

		By("issuing a stamped credential for an allowed namespace")
		issued := &corev1.Secret{}
		Eventually(func() error {
			return apiReader.Get(ctx, client.ObjectKey{Namespace: tenantNS.Name, Name: "workload-aso-secret"}, issued)
		}, timeout, interval).Should(Succeed())
		Expect(issued.Annotations).To(HaveKeyWithValue(asoSecretIdentityAnnotation, identityNS.Name+"/current"))
		Expect(issued.Annotations).To(HaveKeyWithValue(asoSecretIdentityUIDAnnotation, string(identity.UID)))

		setOwnerAnnotations := func(annotations map[string]string) {
			Eventually(func() error {
				if err := apiReader.Get(ctx, client.ObjectKeyFromObject(azureCluster), azureCluster); err != nil {
					return err
				}
				azureCluster.Annotations = annotations
				return c.Update(ctx, azureCluster)
			}, timeout, interval).Should(Succeed())
		}

		By("withdrawing the credential when the paused owner is prepared for a move")
		setOwnerAnnotations(map[string]string{clusterv1.PausedAnnotation: "", aso.PrepareForMoveAnnotation: "true"})
		Eventually(secretExists(issued.Name), timeout, interval).Should(BeFalse())

		By("reissuing the credential when move preparation is cancelled")
		setOwnerAnnotations(nil)
		Eventually(secretExists(issued.Name), timeout, interval).Should(BeTrue())

		// A normal pause filters out owner events but revocation still runs on
		// Namespace, AzureClusterIdentity and Secret events.
		paused := map[string]string{clusterv1.PausedAnnotation: ""}
		setOwnerAnnotations(paused)
		By("revoking it when the namespace loses the label the identity's selector matches")
		setTeamLabel("b")
		Eventually(secretExists("workload-aso-secret"), timeout, interval).Should(BeFalse())

		By("reissuing it once the label is restored and the cluster is unpaused")
		setTeamLabel("a")
		setOwnerAnnotations(nil)
		Eventually(secretExists("workload-aso-secret"), timeout, interval).Should(BeTrue())
		setOwnerAnnotations(paused)

		By("revoking it when the identity's allowedNamespaces changes")
		setAllowed(identity, &infrav1.AllowedNamespaces{NamespaceList: []string{"other"}})
		Eventually(secretExists("workload-aso-secret"), timeout, interval).Should(BeFalse())
		setAllowed(identity, &infrav1.AllowedNamespaces{})

		By("revoking a credential another identity issued under a Cluster name the owner no longer uses")
		previous := newIdentity("previous")
		setAllowed(previous, &infrav1.AllowedNamespaces{})
		Expect(c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "old-cluster-aso-secret",
				Namespace: tenantNS.Name,
				Labels:    map[string]string{"old-cluster": string(infrav1.ResourceLifecycleOwned)},
				Annotations: map[string]string{
					asoSecretIdentityAnnotation:    identityNS.Name + "/previous",
					asoSecretIdentityUIDAnnotation: string(previous.UID),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: infrav1.GroupVersion.String(), Kind: infrav1.AzureClusterKind,
					Name: azureCluster.Name, UID: azureCluster.UID, Controller: ptr.To(true),
				}},
			},
			Data: map[string][]byte{"AZURE_CLIENT_SECRET": []byte("old-secret")},
		})).To(Succeed())
		Consistently(secretExists("old-cluster-aso-secret"), 2*time.Second, interval).Should(BeTrue(), "an authorized credential stays")
		setAllowed(previous, &infrav1.AllowedNamespaces{NamespaceList: []string{"other"}})
		Eventually(secretExists("old-cluster-aso-secret"), timeout, interval).Should(BeFalse())
	})

	It("revokes a pre-upgrade credential of another shard's cluster as soon as its identity denies the namespace", func(ctx SpecContext) {
		c := testEnv.Client
		apiReader := testEnv.GetAPIReader()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: test.RandomName("rollout", 10)}}
		Expect(c.Create(ctx, ns)).To(Succeed())

		Expect(c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "identity-secret", Namespace: ns.Name},
			Data:       map[string][]byte{"clientSecret": []byte("fooSecret")},
		})).To(Succeed())
		identity := &infrav1.AzureClusterIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: ns.Name},
			Spec: infrav1.AzureClusterIdentitySpec{
				Type:              infrav1.ServicePrincipal,
				TenantID:          "fooTenant",
				ClientID:          "fooClient",
				ClientSecret:      corev1.SecretReference{Name: "identity-secret", Namespace: ns.Name},
				AllowedNamespaces: &infrav1.AllowedNamespaces{},
			},
		}
		Expect(c.Create(ctx, identity)).To(Succeed())
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: ns.Name},
			Spec: clusterv1.ClusterSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrav1.GroupVersion.Group, Kind: infrav1.AzureClusterKind, Name: "workload",
			}},
		}
		Expect(c.Create(ctx, cluster)).To(Succeed())
		// Another watch-filter shard reconciles this AzureCluster, so no owner reconcile runs here.
		owner := &infrav1.AzureCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "workload",
				Namespace: ns.Name,
				Labels:    map[string]string{clusterv1.WatchLabel: "not-yet-upgraded-shard"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: cluster.Name, UID: cluster.UID,
				}},
			},
			Spec: infrav1.AzureClusterSpec{AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
				SubscriptionID: "123",
				Location:       "westus2",
				IdentityRef:    &corev1.ObjectReference{Name: identity.Name, Namespace: ns.Name},
			}},
		}
		Expect(c.Create(ctx, owner)).To(Succeed())
		// What that shard's older CAPZ wrote: the current identity's credential, without a recorded issuer.
		legacy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "workload-aso-secret",
				Namespace: ns.Name,
				Labels:    map[string]string{"workload": string(infrav1.ResourceLifecycleOwned)},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: infrav1.GroupVersion.String(), Kind: infrav1.AzureClusterKind,
					Name: owner.Name, UID: owner.UID, Controller: ptr.To(true),
				}},
			},
			Data: map[string][]byte{
				"AZURE_SUBSCRIPTION_ID": []byte("123"),
				"AZURE_TENANT_ID":       []byte("fooTenant"),
				"AZURE_CLIENT_ID":       []byte("fooClient"),
				"AZURE_CLIENT_SECRET":   []byte("fooSecret"),
			},
		}
		Expect(c.Create(ctx, legacy)).To(Succeed())
		legacyExists := func() bool {
			err := apiReader.Get(ctx, client.ObjectKeyFromObject(legacy), &corev1.Secret{})
			Expect(client.IgnoreNotFound(err)).To(Succeed())
			return !apierrors.IsNotFound(err)
		}

		By("keeping it while it holds the credential of an identity that allows the namespace")
		Consistently(legacyExists, 2*time.Second, interval).Should(BeTrue())

		By("revoking it as soon as the identity's allowedNamespaces stops allowing the namespace")
		// Only the AzureClusterIdentity watch can trigger this: the Secret doesn't change, the owner isn't
		// reconciled here, and the manager's resync period is far longer than the timeout.
		Eventually(func() error {
			if err := c.Get(ctx, client.ObjectKeyFromObject(identity), identity); err != nil {
				return err
			}
			identity.Spec.AllowedNamespaces = &infrav1.AllowedNamespaces{NamespaceList: []string{"other"}}
			return c.Update(ctx, identity)
		}, timeout, interval).Should(Succeed())
		Eventually(legacyExists, timeout, interval).Should(BeFalse())
	})

	It("withdraws a pre-upgrade credential whose owner has no Cluster", func(ctx SpecContext) {
		c := testEnv.Client
		apiReader := testEnv.GetAPIReader()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: test.RandomName("orphans", 10)}}
		Expect(c.Create(ctx, ns)).To(Succeed())

		for _, tc := range []struct {
			name    string
			allowed *infrav1.AllowedNamespaces
		}{
			{name: "denied", allowed: &infrav1.AllowedNamespaces{NamespaceList: []string{"other"}}},
			{name: "allowed", allowed: &infrav1.AllowedNamespaces{}},
		} {
			By("withdrawing it when the owner's identity is " + tc.name)
			identity := &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: ns.Name},
				Spec: infrav1.AzureClusterIdentitySpec{
					Type: infrav1.WorkloadIdentity, TenantID: "fooTenant", ClientID: "fooClient", AllowedNamespaces: tc.allowed,
				},
			}
			Expect(c.Create(ctx, identity)).To(Succeed())
			// No Cluster owns this AzureCluster, so no owner reconcile can reissue its credential.
			owner := &infrav1.AzureCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tc.name,
					Namespace: ns.Name,
					Labels:    map[string]string{clusterv1.WatchLabel: asoSecretEnvtestWatchFilter},
				},
				Spec: infrav1.AzureClusterSpec{AzureClusterClassSpec: infrav1.AzureClusterClassSpec{
					SubscriptionID: "123",
					Location:       "westus2",
					IdentityRef:    &corev1.ObjectReference{Name: identity.Name, Namespace: ns.Name},
				}},
			}
			Expect(c.Create(ctx, owner)).To(Succeed())
			// Written by an older CAPZ, so it records no issuer.
			legacy := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tc.name + "-cluster-aso-secret",
					Namespace: ns.Name,
					Labels:    map[string]string{tc.name + "-cluster": string(infrav1.ResourceLifecycleOwned)},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: infrav1.GroupVersion.String(), Kind: infrav1.AzureClusterKind,
						Name: owner.Name, UID: owner.UID, Controller: ptr.To(true),
					}},
				},
				Data: map[string][]byte{"AZURE_CLIENT_ID": []byte("fooClient"), "AZURE_CLIENT_SECRET": []byte("old-password")},
			}
			Expect(c.Create(ctx, legacy)).To(Succeed())
			Eventually(func() bool {
				err := apiReader.Get(ctx, client.ObjectKeyFromObject(legacy), &corev1.Secret{})
				Expect(client.IgnoreNotFound(err)).To(Succeed())
				return apierrors.IsNotFound(err)
			}, timeout, interval).Should(BeTrue())
		}
	})
})
