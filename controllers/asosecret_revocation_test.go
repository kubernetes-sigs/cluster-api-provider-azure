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
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/util/aso"
)

func TestASOSecretRevocation(t *testing.T) {
	const identityNS = "identity-ns"
	t.Setenv("AZURE_SUBSCRIPTION_ID", "fooSubscription")

	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)

	allowed := &infrav1.AllowedNamespaces{NamespaceList: []string{"default"}}
	denied := &infrav1.AllowedNamespaces{NamespaceList: []string{"other"}}
	identity := func(name string, allowedNamespaces *infrav1.AllowedNamespaces) *infrav1.AzureClusterIdentity {
		return getASOAzureClusterIdentity(func(i *infrav1.AzureClusterIdentity) {
			i.Name = name
			i.Namespace = identityNS
			i.Spec.Type = infrav1.ServicePrincipal
			i.Spec.ClientSecret = corev1.SecretReference{Name: "fooSecret", Namespace: identityNS}
			i.Spec.AllowedNamespaces = allowedNamespaces
		})
	}
	identitySecret := getASOAzureClusterIdentitySecret(func(s *corev1.Secret) { s.Namespace = identityNS })
	azureClusterWithRef := func(identityName string, changes ...func(*infrav1.AzureCluster)) *infrav1.AzureCluster {
		return getASOAzureCluster(append([]func(*infrav1.AzureCluster){func(c *infrav1.AzureCluster) {
			c.Spec.IdentityRef = &corev1.ObjectReference{Name: identityName, Namespace: identityNS}
		}}, changes...)...)
	}
	issuedBy := func(owner client.Object, identityName string) *corev1.Secret {
		return getASOSecret(owner, func(s *corev1.Secret) {
			s.Annotations = map[string]string{asoSecretIdentityAnnotation: identityNS + "/" + identityName}
			s.Data["AZURE_CLIENT_SECRET"] = []byte("fooSecret")
		})
	}

	type result struct {
		err    error
		client client.Client
		events []string
	}
	run := func(t *testing.T, req client.Object, funcs interceptor.Funcs, watchFilter string, objs ...client.Object) result {
		t.Helper()
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
		recorder := record.NewFakeRecorder(128)
		r := &ASOSecretReconciler{Client: c, Recorder: recorder, CredentialCache: azure.NewCredentialCache(), WatchFilterValue: watchFilter}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(req)})
		close(recorder.Events)
		var events []string
		for e := range recorder.Events {
			events = append(events, e)
		}
		return result{err: err, client: c, events: events}
	}
	getSecret := func(t *testing.T, c client.Client, name string) *corev1.Secret {
		t.Helper()
		s := &corev1.Secret{}
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, s); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			t.Fatal(err)
		}
		return s
	}

	t.Run("records the issuing identity on the Secret it creates", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identitySecret, getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		s := getSecret(t, res.client, "my-cluster-aso-secret")
		g.Expect(s).NotTo(BeNil())
		g.Expect(s.Annotations).To(HaveKeyWithValue(asoSecretIdentityAnnotation, identityNS+"/current"))
	})

	for kind, owner := range map[string]client.Object{
		infrav1.AzureClusterKind: azureClusterWithRef("current"),
		infrav1.AzureManagedControlPlaneKind: getASOAzureManagedControlPlane(func(cp *infrav1.AzureManagedControlPlane) {
			cp.Spec.SubscriptionID = "123"
			cp.Spec.IdentityRef = &corev1.ObjectReference{Name: "current", Namespace: identityNS}
		}),
	} {
		t.Run(kind+"/prepare for clusterctl move", func(t *testing.T) {
			g := NewWithT(t)
			owner.SetUID("source-owner")
			issuer := identity("current", allowed)
			issuer.UID = "source-identity"
			reconcile := func(secrets ...client.Object) *corev1.Secret {
				objs := append([]client.Object{owner, issuer, identitySecret, getASOCluster()}, secrets...)
				res := run(t, owner, interceptor.Funcs{}, "", objs...)
				g.Expect(res.err).NotTo(HaveOccurred())
				return getSecret(t, res.client, "my-cluster-aso-secret")
			}

			owner.SetAnnotations(map[string]string{aso.PrepareForMoveAnnotation: "true"})
			issued := reconcile()
			g.Expect(issued).NotTo(BeNil(), "the request alone must not interrupt issuance")
			owner.SetAnnotations(map[string]string{clusterv1.PausedAnnotation: ""})
			g.Expect(reconcile(issued)).NotTo(BeNil(), "ordinary pause retains authorized credentials")
			owner.GetAnnotations()[aso.PrepareForMoveAnnotation] = "true"
			owner.GetAnnotations()[clusterctlv1.BlockMoveAnnotation] = "true"
			g.Expect(reconcile(issued)).NotTo(BeNil(), "wait for the owner to finish pausing")
			delete(owner.GetAnnotations(), clusterctlv1.BlockMoveAnnotation)
			g.Expect(reconcile(issued)).To(BeNil())
			g.Expect(reconcile()).To(BeNil(), "do not reissue before discovery")

			userSecret := issued.DeepCopy()
			userSecret.OwnerReferences = nil
			g.Expect(reconcile(userSecret)).NotTo(BeNil(), "leave user-managed credentials alone")

			owner.SetAnnotations(nil)
			owner.SetUID("destination-owner")
			issuer.UID = "destination-identity"
			reissued := reconcile()
			g.Expect(reissued).NotTo(BeNil())
			g.Expect(metav1.IsControlledBy(reissued, owner)).To(BeTrue())
			g.Expect(reissued.Annotations).To(HaveKeyWithValue(asoSecretIdentityUIDAnnotation, string(issuer.UID)))
		})
	}

	t.Run("a deleted identity revokes the Secret it issued", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("gone")
		res := run(t, owner, interceptor.Funcs{}, "", owner, issuedBy(owner, "gone"), getASOCluster())
		g.Expect(apierrors.IsNotFound(res.err)).To(BeTrue(), "unexpected error: %v", res.err)
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
		g.Expect(res.events).To(ContainElement(And(ContainSubstring("AzureClusterIdentityNotFound"), ContainSubstring("Deleted ASO credential secret"))))
	})

	t.Run("an identity lookup failure other than NotFound does not revoke", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*infrav1.AzureClusterIdentity); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "azureclusteridentities"}, key.Name, errors.New("rbac"))
			}
			return c.Get(ctx, key, obj, opts...)
		}}
		res := run(t, owner, funcs, "", owner, identity("current", allowed), issuedBy(owner, "current"), getASOCluster())
		g.Expect(res.err).To(MatchError(ContainSubstring("forbidden")))
		g.Expect(errors.Is(res.err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeFalse())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
	})

	t.Run("revoking the previous identity deletes its Secret after the reference changed while paused", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		paused := getASOCluster(func(c *clusterv1.Cluster) { c.Spec.Paused = ptr.To(true) })
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identity("previous", denied), identitySecret,
			issuedBy(owner, "previous"), paused)
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil(), "the previous identity's credential must not stay usable")
		g.Expect(res.events).To(ContainElement(ContainSubstring("Deleted ASO credential secret")))
	})

	t.Run("a previous identity that was deleted also revokes its Secret", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		paused := getASOCluster(func(c *clusterv1.Cluster) { c.Spec.Paused = ptr.To(true) })
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identitySecret, issuedBy(owner, "previous"), paused)
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("a still-allowed previous identity keeps its Secret while paused", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		paused := getASOCluster(func(c *clusterv1.Cluster) { c.Spec.Paused = ptr.To(true) })
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identity("previous", allowed), identitySecret,
			issuedBy(owner, "previous"), paused)
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
	})

	externallyManaged := func(c *infrav1.AzureCluster) {
		c.Annotations = map[string]string{clusterv1.ManagedByAnnotation: ""}
	}

	t.Run("an externally managed AzureCluster still has its Secret revoked", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current", externallyManaged)
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", denied), identitySecret, issuedBy(owner, "current"), getASOCluster())
		g.Expect(errors.Is(res.err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", res.err)
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("an externally managed AzureCluster doesn't get a Secret issued", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current", externallyManaged)
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identitySecret, getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("same-named AzureCluster and AzureManagedControlPlane of different Clusters are both revoked", func(t *testing.T) {
		g := NewWithT(t)
		clusterA := getASOCluster(func(c *clusterv1.Cluster) { c.Name = "cluster-a" })
		clusterB := getASOCluster(func(c *clusterv1.Cluster) { c.Name = "cluster-b" })
		ownedBy := func(name string) []metav1.OwnerReference {
			return []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: name}}
		}
		ac := azureClusterWithRef("current", func(c *infrav1.AzureCluster) { c.Name = "shared"; c.OwnerReferences = ownedBy("cluster-a") })
		cp := getASOAzureManagedControlPlane(func(c *infrav1.AzureManagedControlPlane) {
			c.Name = "shared"
			c.OwnerReferences = ownedBy("cluster-b")
			c.Spec.SubscriptionID = "123"
			c.Spec.IdentityRef = &corev1.ObjectReference{Name: "current", Namespace: identityNS}
		})
		secretA := issuedBy(ac, "current")
		secretA.Name, secretA.Labels = "cluster-a-aso-secret", map[string]string{"cluster-a": "owned"}
		secretB := issuedBy(cp, "current")
		secretB.Name, secretB.Labels = "cluster-b-aso-secret", map[string]string{"cluster-b": "owned"}

		res := run(t, ac, interceptor.Funcs{}, "", ac, cp, clusterA, clusterB, identity("current", denied), identitySecret, secretA, secretB)
		g.Expect(errors.Is(res.err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", res.err)
		g.Expect(getSecret(t, res.client, "cluster-a-aso-secret")).To(BeNil())
		g.Expect(getSecret(t, res.client, "cluster-b-aso-secret")).To(BeNil(), "the control plane's Secret must be revoked too")
	})

	t.Run("CAPZ does not adopt or overwrite a labelled Secret it doesn't control", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		for name, mutate := range map[string]func(*corev1.Secret){
			"no owner reference":     func(s *corev1.Secret) { s.OwnerReferences = nil },
			"not the controller":     func(s *corev1.Secret) { s.OwnerReferences[0].Controller = nil },
			"another owner instance": func(s *corev1.Secret) { s.OwnerReferences[0].UID = "someone-else" },
		} {
			t.Run(name, func(t *testing.T) {
				userSecret := getASOSecret(owner, func(s *corev1.Secret) {
					s.Data = map[string][]byte{"AZURE_SUBSCRIPTION_ID": []byte("user")}
					mutate(s)
				})
				res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identitySecret, userSecret, getASOCluster())
				g.Expect(res.err).NotTo(HaveOccurred())
				s := getSecret(t, res.client, "my-cluster-aso-secret")
				g.Expect(s).NotTo(BeNil())
				g.Expect(s.Data).To(Equal(userSecret.Data), "credentials must not be written to a Secret CAPZ won't later revoke")
				g.Expect(s.OwnerReferences).To(Equal(userSecret.OwnerReferences))
			})
		}
	})

	t.Run("a denial reports that a Secret CAPZ doesn't own was left in place", func(t *testing.T) {
		for name, tc := range map[string]struct {
			objs  []client.Object
			cause error
		}{
			"identity denies the namespace": {objs: []client.Object{identity("current", denied), identitySecret}, cause: scope.ErrNamespaceNotAllowedByIdentity},
			"identity doesn't exist":        {cause: scope.ErrAzureClusterIdentityNotFound},
		} {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				owner := azureClusterWithRef("current")
				userSecret := getASOSecret(owner, func(s *corev1.Secret) { s.OwnerReferences = nil })
				res := run(t, owner, interceptor.Funcs{}, "", append(tc.objs, owner, userSecret, getASOCluster())...)
				g.Expect(errors.Is(res.err, tc.cause)).To(BeTrue(), "unexpected error: %v", res.err)
				g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
				g.Expect(res.events).To(ConsistOf(ContainSubstring("Secret my-cluster-aso-secret is not owned by CAPZ and was left in place")))
			})
		}
	})

	t.Run("no event when there's no Secret to revoke", func(t *testing.T) {
		// A new cluster's AzureCluster is often created just before its AzureClusterIdentity; nothing was
		// issued, so there's nothing to report beyond the owner's condition and the returned error.
		withoutCluster := func(c *infrav1.AzureCluster) { c.OwnerReferences = nil }
		for name, tc := range map[string]struct {
			owner *infrav1.AzureCluster
			objs  []client.Object
			cause error
		}{
			"identity doesn't exist":                    {owner: azureClusterWithRef("current"), objs: []client.Object{getASOCluster()}, cause: scope.ErrAzureClusterIdentityNotFound},
			"identity denies the namespace":             {owner: azureClusterWithRef("current"), objs: []client.Object{identity("current", denied), identitySecret, getASOCluster()}, cause: scope.ErrNamespaceNotAllowedByIdentity},
			"identity doesn't exist, no Cluster":        {owner: azureClusterWithRef("current", withoutCluster), cause: scope.ErrAzureClusterIdentityNotFound},
			"identity denies the namespace, no Cluster": {owner: azureClusterWithRef("current", withoutCluster), objs: []client.Object{identity("current", denied)}, cause: scope.ErrNamespaceNotAllowedByIdentity},
		} {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				res := run(t, tc.owner, interceptor.Funcs{}, "", append(tc.objs, tc.owner)...)
				g.Expect(errors.Is(res.err, tc.cause)).To(BeTrue(), "unexpected error: %v", res.err)
				g.Expect(res.events).To(BeEmpty())
			})
		}
	})

	t.Run("a Secret revoked by its issuer and the current identity is reported once", func(t *testing.T) {
		for name, tc := range map[string]struct {
			objs  []client.Object
			cause error
		}{
			"identity denies the namespace": {objs: []client.Object{identity("current", denied), identitySecret}, cause: scope.ErrNamespaceNotAllowedByIdentity},
			"identity was deleted":          {cause: scope.ErrAzureClusterIdentityNotFound},
		} {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				owner := azureClusterWithRef("current")
				res := run(t, owner, interceptor.Funcs{}, "", append(tc.objs, owner, issuedBy(owner, "current"), getASOCluster())...)
				g.Expect(errors.Is(res.err, tc.cause)).To(BeTrue(), "unexpected error: %v", res.err)
				g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
				g.Expect(res.events).To(ConsistOf(ContainSubstring("Deleted ASO credential secret my-cluster-aso-secret")))
			})
		}
	})

	t.Run("revocation deletes only the Secret whose ownership was checked", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		var sawPreconditions bool
		funcs := interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := &client.DeleteOptions{}
			o.ApplyOptions(opts)
			sawPreconditions = o.Preconditions != nil && o.Preconditions.UID != nil && o.Preconditions.ResourceVersion != nil
			// Simulate the Secret being changed by someone else between the ownership check and the delete.
			s := &corev1.Secret{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), s); err != nil {
				return err
			}
			s.OwnerReferences = nil
			if err := c.Update(ctx, s); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		}}
		res := run(t, owner, funcs, "", owner, identity("current", denied), identitySecret, issuedBy(owner, "current"), getASOCluster())
		g.Expect(sawPreconditions).To(BeTrue())
		g.Expect(res.err).To(MatchError(ContainSubstring("changed after its ownership was checked")))
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil(), "the changed Secret must not be deleted")
	})

	withIssuerUID := func(secret *corev1.Secret, uid string) *corev1.Secret {
		secret.Annotations[asoSecretIdentityUIDAnnotation] = uid
		return secret
	}
	withUID := func(identity *infrav1.AzureClusterIdentity, uid string) *infrav1.AzureClusterIdentity {
		identity.UID = types.UID(uid)
		return identity
	}
	// A Secret written before CAPZ recorded the issuer, carrying the given client ID.
	legacy := func(owner client.Object, clientID string) *corev1.Secret {
		return getASOSecret(owner, func(s *corev1.Secret) {
			s.Data["AZURE_TENANT_ID"] = []byte("fooTenant")
			s.Data["AZURE_CLIENT_ID"] = []byte(clientID)
			s.Data["AZURE_CLIENT_SECRET"] = []byte("old-secret")
		})
	}
	identityWithClientID := func(name, clientID string, allowedNamespaces *infrav1.AllowedNamespaces) *infrav1.AzureClusterIdentity {
		i := identity(name, allowedNamespaces)
		i.Spec.ClientID = clientID
		return i
	}
	paused := func() *clusterv1.Cluster {
		return getASOCluster(func(c *clusterv1.Cluster) { c.Spec.Paused = ptr.To(true) })
	}

	t.Run("a legacy Secret from an identity the cluster used before upgrading is revoked once that identity denies the namespace", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed),
			identityWithClientID("previous", "old-client", denied), identitySecret, legacy(owner, "old-client"), paused())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
		g.Expect(res.events).To(ContainElement(ContainSubstring("ASOSecretIssuerUnknown")))
	})

	t.Run("a legacy Secret whose identity no longer exists is revoked", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identitySecret, legacy(owner, "old-client"), paused())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("a legacy Secret is rewritten and stamped from the current identity", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, withUID(identity("current", allowed), "current-uid"), identitySecret,
			legacy(owner, "fooClient"), getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		s := getSecret(t, res.client, "my-cluster-aso-secret")
		g.Expect(s).NotTo(BeNil())
		g.Expect(s.Annotations).To(HaveKeyWithValue(asoSecretIdentityAnnotation, identityNS+"/current"))
		g.Expect(s.Annotations).To(HaveKeyWithValue(asoSecretIdentityUIDAnnotation, "current-uid"))
		g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_SECRET", []byte("fooSecret")), "the stored credential is the current identity's")
	})

	t.Run("matching client IDs don't keep another identity's credential", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		// An allowed workload identity and a denied service principal identity share the client and tenant IDs.
		workload := identity("current", allowed)
		workload.Spec.Type = infrav1.WorkloadIdentity
		workload.Spec.ClientSecret = corev1.SecretReference{}
		denialSP := identityWithClientID("previous", "fooClient", denied)

		// Paused: CAPZ can't reissue, so the password withdraws.
		res := run(t, owner, interceptor.Funcs{}, "", owner, workload, denialSP, identitySecret, legacy(owner, "fooClient"), paused())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())

		// Not paused: the Secret is rewritten from the workload identity, without the password.
		res = run(t, owner, interceptor.Funcs{}, "", owner, workload, denialSP, identitySecret, legacy(owner, "fooClient"), getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		s := getSecret(t, res.client, "my-cluster-aso-secret")
		g.Expect(s).NotTo(BeNil())
		g.Expect(s.Data).NotTo(HaveKey("AZURE_CLIENT_SECRET"))
		g.Expect(s.Data).To(HaveKeyWithValue("AUTH_MODE", []byte("workloadidentity")))
	})

	t.Run("a legacy Secret is withdrawn when reissuing fails", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		// The current identity's own Secret is missing, so CAPZ can't reissue.
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), legacy(owner, "fooClient"), getASOCluster())
		g.Expect(res.err).To(MatchError(ContainSubstring(`secrets "fooSecret" not found`)))
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("a legacy Secret for a Cluster the owner left is withdrawn", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		old := legacy(owner, "fooClient")
		old.Name, old.Labels = "old-cluster-aso-secret", map[string]string{"old-cluster": string(infrav1.ResourceLifecycleOwned)}
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identitySecret, old, getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "old-cluster-aso-secret")).To(BeNil())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
	})

	t.Run("an identity deleted and recreated with the same name doesn't keep the old credential", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, withUID(identity("current", allowed), "new-uid"), identitySecret,
			withIssuerUID(issuedBy(owner, "current"), "old-uid"), paused())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
		g.Expect(res.events).To(ContainElement(ContainSubstring("deleted and recreated")))

		res = run(t, owner, interceptor.Funcs{}, "", owner, withUID(identity("current", allowed), "same-uid"), identitySecret,
			withIssuerUID(issuedBy(owner, "current"), "same-uid"), paused())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
	})

	t.Run("records the issuing identity's UID", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, withUID(identity("current", allowed), "issuer-uid"), identitySecret, getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret").Annotations).To(HaveKeyWithValue(asoSecretIdentityUIDAnnotation, "issuer-uid"))
	})

	// A Secret CAPZ issued while owner belonged to another Cluster.
	forOldCluster := func(secret *corev1.Secret) *corev1.Secret {
		secret.Name = "old-cluster-aso-secret"
		secret.Labels = map[string]string{"old-cluster": string(infrav1.ResourceLifecycleOwned)}
		return secret
	}

	t.Run("an owner moved to another Cluster still has the Secret it was issued before revoked", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), identity("previous", denied), identitySecret,
			forOldCluster(issuedBy(owner, "previous")), getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "old-cluster-aso-secret")).To(BeNil())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil(), "the current Cluster's Secret is issued as usual")
	})

	runSecret := func(t *testing.T, secretName string, objs ...client.Object) result {
		t.Helper()
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
		recorder := record.NewFakeRecorder(128)
		r := &asoSecretRevocationReconciler{ASOSecretReconciler: &ASOSecretReconciler{
			Client: c, Recorder: recorder, CredentialCache: azure.NewCredentialCache(), WatchFilterValue: "some-other-shard",
		}}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: secretName}})
		close(recorder.Events)
		var events []string
		for e := range recorder.Events {
			events = append(events, e)
		}
		return result{err: err, client: c, events: events}
	}

	t.Run("the revocation controller revokes a Secret whatever its owner's Cluster or shard", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := runSecret(t, "old-cluster-aso-secret", owner, identity("previous", denied), forOldCluster(issuedBy(owner, "previous")))
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "old-cluster-aso-secret")).To(BeNil())
		g.Expect(res.events).To(ContainElement(ContainSubstring("Deleted ASO credential secret old-cluster-aso-secret")))
	})

	t.Run("the revocation controller leaves a Secret whose owner is gone to garbage collection", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("gone")
		res := runSecret(t, "my-cluster-aso-secret", issuedBy(owner, "gone"))
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
	})

	t.Run("the revocation controller doesn't delete a Secret it can't confirm CAPZ created", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current", func(c *infrav1.AzureCluster) { c.UID = "current-owner" })
		// Controlled by an earlier object with the owner's name: the writer wouldn't touch it either.
		colliding := issuedBy(owner, "current")
		colliding.OwnerReferences[0].UID = "earlier-owner"
		res := runSecret(t, "my-cluster-aso-secret", owner, identity("current", denied), colliding)
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
		g.Expect(res.events).To(ContainElement(ContainSubstring("couldn't confirm it created it")))
	})

	t.Run("the revocation controller also revokes when the owner's current identity denies the namespace", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := runSecret(t, "my-cluster-aso-secret", owner, identity("current", denied), identity("previous", allowed), issuedBy(owner, "previous"))
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("the revocation controller keeps authorized and foreign Secrets", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		inShard := azureClusterWithRef("current", func(c *infrav1.AzureCluster) {
			c.Labels = map[string]string{clusterv1.WatchLabel: "some-other-shard"}
		})
		cases := map[string][]client.Object{
			"issuer still allows the namespace": {identity("current", allowed), issuedBy(owner, "current")},
			// The owner's reconcile, run by this instance, rewrites or withdraws it.
			"legacy Secret whose owner this instance reconciles": {identity("current", allowed), legacy(inShard, "fooClient"), getASOCluster()},
			"not a CAPZ Secret": {identity("current", denied), func() *corev1.Secret {
				s := issuedBy(owner, "current")
				s.Labels = nil
				return s
			}()},
		}
		for name, objs := range cases {
			t.Run(name, func(t *testing.T) {
				o := client.Object(owner)
				if strings.HasPrefix(name, "legacy") {
					o = inShard
				}
				res := runSecret(t, "my-cluster-aso-secret", append(objs, o)...)
				g.Expect(res.err).NotTo(HaveOccurred())
				g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
			})
		}
	})

	t.Run("the revocation controller leaves a legacy Secret to the owner's reconcile when this instance runs it", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current", func(c *infrav1.AzureCluster) {
			c.Labels = map[string]string{clusterv1.WatchLabel: "some-other-shard"}
		})
		res := runSecret(t, "my-cluster-aso-secret", owner, identity("current", allowed), identityWithClientID("previous", "old-client", denied), legacy(owner, "old-client"), getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
		g.Expect(res.events).To(BeEmpty())
	})

	t.Run("the revocation controller withdraws a legacy Secret no owner reconcile can reissue", func(t *testing.T) {
		g := NewWithT(t)
		inShard := func(c *infrav1.AzureCluster) { c.Labels = map[string]string{clusterv1.WatchLabel: "some-other-shard"} }
		cases := map[string][]client.Object{
			// The owner's current identity denies the namespace: withdrawn whatever reconciles the owner.
			"current identity denies": {azureClusterWithRef("current", inShard), identity("current", denied), getASOCluster()},
			// The owner has no Cluster, so no owner reconcile reissues it.
			"owner has no Cluster": {azureClusterWithRef("current", inShard), identity("current", allowed)},
			// No owner reconcile in this instance's shard.
			"owner in another shard": {azureClusterWithRef("current"), identity("current", allowed), getASOCluster()},
		}
		for name, objs := range cases {
			t.Run(name, func(t *testing.T) {
				res := runSecret(t, "my-cluster-aso-secret", append(objs, legacy(objs[0], "fooClient"))...)
				g.Expect(res.err).NotTo(HaveOccurred())
				g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
				g.Expect(res.events).To(ContainElement(ContainSubstring("Deleted ASO credential secret")))
			})
		}
	})

	t.Run("a rolling upgrade keeps the legacy Secrets an earlier version writes for another shard", func(t *testing.T) {
		// This instance runs with watch filter "some-other-shard"; the owner belongs to an unfiltered
		// instance still running a CAPZ version that writes Secrets without a recorded issuer.
		owner := azureClusterWithRef("current")
		previousVersionWrite := func(changes ...func(*corev1.Secret)) *corev1.Secret {
			// What the earlier version writes from the current identity: no recorded issuer.
			s := issuedBy(owner, "current")
			s.Annotations = nil
			s.Data["AZURE_TENANT_ID"] = []byte("fooTenant")
			s.Data["AZURE_CLIENT_ID"] = []byte("fooClient")
			for _, change := range changes {
				change(s)
			}
			return s
		}

		t.Run("holding the current identity's credential", func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(owner, identity("current", allowed), identitySecret, previousVersionWrite(), getASOCluster()).Build()
			recorder := record.NewFakeRecorder(128)
			r := &asoSecretRevocationReconciler{ASOSecretReconciler: &ASOSecretReconciler{
				Client: c, Recorder: recorder, CredentialCache: azure.NewCredentialCache(), WatchFilterValue: "some-other-shard",
			}}
			req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "my-cluster-aso-secret"}}
			for write := range 2 {
				_, err := r.Reconcile(t.Context(), req)
				g.Expect(err).NotTo(HaveOccurred())
				s := getSecret(t, c, "my-cluster-aso-secret")
				g.Expect(s).NotTo(BeNil(), "write %d was withdrawn", write)
				// The earlier version writes it again, here with another subscription, which isn't a credential.
				s.Data["AZURE_SUBSCRIPTION_ID"] = []byte("another-subscription")
				g.Expect(c.Update(t.Context(), s)).To(Succeed())
			}
			g.Expect(recorder.Events).To(BeEmpty())
		})

		mismatches := map[string]*corev1.Secret{
			"holding another identity's credential": previousVersionWrite(func(s *corev1.Secret) { s.Data["AZURE_CLIENT_ID"] = []byte("old-client") }),
			"holding an older password":             previousVersionWrite(func(s *corev1.Secret) { s.Data["AZURE_CLIENT_SECRET"] = []byte("old-secret") }),
			"holding an extra credential":           previousVersionWrite(func(s *corev1.Secret) { s.Data["AZURE_CLIENT_CERTIFICATE"] = []byte("cert") }),
		}
		for name, legacySecret := range mismatches {
			t.Run(name, func(t *testing.T) {
				g := NewWithT(t)
				res := runSecret(t, "my-cluster-aso-secret", owner, identity("current", allowed), identitySecret, legacySecret, getASOCluster())
				g.Expect(res.err).NotTo(HaveOccurred())
				g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
				g.Expect(res.events).To(ContainElement(ContainSubstring("doesn't hold the credential of the current AzureClusterIdentity")))
			})
		}
	})

	t.Run("a failed Namespace read while building the credential doesn't withdraw a legacy Secret", func(t *testing.T) {
		// The identity selects namespaces by label, so each allowedNamespaces evaluation reads the
		// cluster's Namespace. The first read (revocation) succeeds; the second, while the current
		// credential is built, fails, so whether the legacy Secret may stay can't be decided yet.
		selected := &infrav1.AllowedNamespaces{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}}
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", Labels: map[string]string{"team": "a"}}}
		failSecondNamespaceRead := func(namespaceReads *int) interceptor.Funcs {
			return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					*namespaceReads++
					if *namespaceReads == 2 {
						return apierrors.NewServiceUnavailable("try again")
					}
				}
				return c.Get(ctx, key, obj, opts...)
			}}
		}
		// What CAPZ issues from the current identity, without a recorded issuer.
		legacyOf := func(owner client.Object) *corev1.Secret {
			return getASOSecret(owner, func(s *corev1.Secret) {
				s.Data["AZURE_TENANT_ID"] = []byte("fooTenant")
				s.Data["AZURE_CLIENT_ID"] = []byte("fooClient")
				s.Data["AZURE_CLIENT_SECRET"] = []byte("fooSecret")
			})
		}
		ref := &corev1.ObjectReference{Name: "current", Namespace: identityNS}
		owners := map[string]client.Object{
			infrav1.AzureClusterKind: azureClusterWithRef("current"),
			infrav1.AzureManagedControlPlaneKind: getASOAzureManagedControlPlane(func(cp *infrav1.AzureManagedControlPlane) {
				cp.Spec.IdentityRef = ref
				cp.Spec.SubscriptionID = "fooSubscription"
			}),
		}
		for kind, owner := range owners {
			t.Run(kind+"/owner reconcile", func(t *testing.T) {
				g := NewWithT(t)
				namespaceReads := 0
				res := run(t, owner, failSecondNamespaceRead(&namespaceReads), "",
					owner, namespace, identity("current", selected), identitySecret, legacyOf(owner), getASOCluster())
				g.Expect(res.err).To(MatchError(ContainSubstring("try again")))
				g.Expect(namespaceReads).To(Equal(2))
				g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())
				g.Expect(res.events).To(BeEmpty())
			})

			t.Run(kind+"/revocation controller, owner in another shard", func(t *testing.T) {
				g := NewWithT(t)
				namespaceReads := 0
				c := fake.NewClientBuilder().WithScheme(scheme).
					WithObjects(owner, namespace, identity("current", selected), identitySecret, legacyOf(owner), getASOCluster()).
					WithInterceptorFuncs(failSecondNamespaceRead(&namespaceReads)).Build()
				recorder := record.NewFakeRecorder(16)
				r := &asoSecretRevocationReconciler{ASOSecretReconciler: &ASOSecretReconciler{
					Client: c, Recorder: recorder, CredentialCache: azure.NewCredentialCache(), WatchFilterValue: "some-other-shard",
				}}
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "my-cluster-aso-secret"}})
				g.Expect(err).To(MatchError(ContainSubstring("try again")), "the failure is returned, so the Secret is reconciled again")
				g.Expect(namespaceReads).To(Equal(2))
				g.Expect(getSecret(t, c, "my-cluster-aso-secret")).NotTo(BeNil())
				g.Expect(recorder.Events).To(BeEmpty())
			})
		}
	})

	t.Run("an owner without a Cluster still has its credentials revoked", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "", owner, identity("current", denied), issuedBy(owner, "current"))
		g.Expect(errors.Is(res.err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", res.err)
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())

		res = run(t, owner, interceptor.Funcs{}, "", owner, identity("current", allowed), legacy(owner, "fooClient"))
		g.Expect(res.err).To(MatchError(ContainSubstring(`clusters.cluster.x-k8s.io "my-cluster" not found`)), "the missing Cluster is still reported")
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil(), "a legacy Secret that can't be reissued is withdrawn")
	})

	t.Run("credentials come from the identity instance on the API server, not an older cached one", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		// The cache still has the deleted identity, whose Secret holds the old password; the API server has
		// its replacement, with the same name, which references a new Secret.
		cached := withUID(identity("current", allowed), "old-uid")
		cached.Spec.ClientSecret.Name = "old-secret"
		replacement := withUID(identity("current", allowed), "new-uid")
		replacement.Spec.ClientSecret.Name = "new-secret"
		secretWith := func(name, password string) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: identityNS}, Data: map[string][]byte{"clientSecret": []byte(password)}}
		}
		cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), cached, secretWith("old-secret", "old-password"),
			secretWith("new-secret", "new-password"), getASOCluster()).Build()
		apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), replacement, getASOCluster()).Build()
		r := &ASOSecretReconciler{Client: cache, Recorder: record.NewFakeRecorder(16), CredentialCache: azure.NewCredentialCache(), apiReader: apiServer}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
		g.Expect(err).NotTo(HaveOccurred())
		s := getSecret(t, cache, "my-cluster-aso-secret")
		g.Expect(s).NotTo(BeNil())
		g.Expect(s.Data).To(HaveKeyWithValue("AZURE_CLIENT_SECRET", []byte("new-password")))
		g.Expect(s.Annotations).To(HaveKeyWithValue(asoSecretIdentityUIDAnnotation, "new-uid"))
	})

	t.Run("issuing doesn't need the retired identity's Secret", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		// As above, but the old identity's Secret is already gone.
		cached := withUID(identity("current", allowed), "old-uid")
		cached.Spec.ClientSecret.Name = "old-secret"
		replacement := withUID(identity("current", allowed), "new-uid")
		replacement.Spec.ClientSecret.Name = "new-secret"
		newSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "new-secret", Namespace: identityNS}, Data: map[string][]byte{"clientSecret": []byte("new-password")}}
		cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), cached, newSecret, getASOCluster()).Build()
		apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), replacement, getASOCluster()).Build()
		r := &ASOSecretReconciler{Client: cache, Recorder: record.NewFakeRecorder(16), CredentialCache: azure.NewCredentialCache(), apiReader: apiServer}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, cache, "my-cluster-aso-secret").Data).To(HaveKeyWithValue("AZURE_CLIENT_SECRET", []byte("new-password")))
	})

	t.Run("a Cluster the cache hasn't seen yet doesn't get a migratable legacy Secret withdrawn", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current", func(c *infrav1.AzureCluster) { c.Labels = map[string]string{clusterv1.WatchLabel: "some-other-shard"} })
		secret := legacy(owner, "fooClient")
		// The cache has no Cluster yet; the API server does.
		cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), secret.DeepCopy(), identity("current", allowed)).Build()
		apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), secret.DeepCopy(), identity("current", allowed), getASOCluster()).Build()
		r := &asoSecretRevocationReconciler{ASOSecretReconciler: &ASOSecretReconciler{
			Client: cache, Recorder: record.NewFakeRecorder(16), apiReader: apiServer, WatchFilterValue: "some-other-shard",
		}}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(secret)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(apiServer.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
		g.Expect(cache.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
	})

	t.Run("an inconclusive identity lookup doesn't stop a legacy Secret no owner reconcile can reissue from being withdrawn", func(t *testing.T) {
		owner := azureClusterWithRef("current") // not in this instance's shard
		funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*infrav1.AzureClusterIdentity); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "azureclusteridentities"}, key.Name, errors.New("rbac"))
			}
			return c.Get(ctx, key, obj, opts...)
		}}
		reconcile := func(t *testing.T, objs ...client.Object) (client.Client, error) {
			t.Helper()
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
			r := &asoSecretRevocationReconciler{ASOSecretReconciler: &ASOSecretReconciler{
				Client: c, Recorder: record.NewFakeRecorder(16), WatchFilterValue: "some-other-shard",
			}}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "my-cluster-aso-secret"}})
			return c, err
		}

		t.Run("owner has no Cluster", func(t *testing.T) {
			g := NewWithT(t)
			c, err := reconcile(t, owner, identity("current", allowed), legacy(owner, "fooClient"))
			g.Expect(err).To(MatchError(ContainSubstring("forbidden")), "the lookup failure is still reported")
			g.Expect(getSecret(t, c, "my-cluster-aso-secret")).To(BeNil())
		})

		// Another shard reconciles the owner, so whether the Secret holds the current identity's credential
		// decides, and that needs the identity: it's kept until the lookup succeeds.
		t.Run("another shard reconciles the owner", func(t *testing.T) {
			g := NewWithT(t)
			c, err := reconcile(t, owner, identity("current", allowed), legacy(owner, "fooClient"), getASOCluster())
			g.Expect(err).To(MatchError(ContainSubstring("forbidden")))
			g.Expect(getSecret(t, c, "my-cluster-aso-secret")).NotTo(BeNil())
		})
	})

	t.Run("no absence event for a Secret still being deleted when the owner has no Cluster", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		owner.OwnerReferences = nil
		secret := issuedBy(owner, "current")
		secret.Finalizers = []string{"example.com/hold"}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner, identity("current", denied), secret).Build()
		recorder := record.NewFakeRecorder(16)
		r := &ASOSecretReconciler{Client: c, Recorder: recorder, CredentialCache: azure.NewCredentialCache()}
		for range 2 {
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
			g.Expect(errors.Is(err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", err)
		}
		close(recorder.Events)
		var events []string
		for e := range recorder.Events {
			events = append(events, e)
		}
		g.Expect(events).To(ContainElement(ContainSubstring("stays readable until its finalizers are removed")))
		g.Expect(events).NotTo(ContainElement(ContainSubstring("No ASO credential secret to delete")))
	})

	t.Run("the owner's identityRef is read from the API server before its credentials are withdrawn", func(t *testing.T) {
		g := NewWithT(t)
		// The cache still has the owner's old reference, to an identity that's gone; the API server has the
		// new one, which issued the Secret and allows the namespace.
		cachedOwner := azureClusterWithRef("deleted")
		liveOwner := azureClusterWithRef("current")
		secret := issuedBy(liveOwner, "current")
		cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cachedOwner, secret, identity("current", allowed), identitySecret, getASOCluster()).Build()
		apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(liveOwner, identity("current", allowed), getASOCluster()).Build()
		r := &ASOSecretReconciler{Client: cache, Recorder: record.NewFakeRecorder(16), CredentialCache: azure.NewCredentialCache(), apiReader: apiServer}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(liveOwner)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, cache, "my-cluster-aso-secret")).NotTo(BeNil(), "the valid credential for the new reference must stay")
	})

	t.Run("revocation decisions read identities from the API server, not the cache", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		secret := issuedBy(owner, "current")
		// The cache hasn't seen the identity yet; the API server has it, and it allows the namespace.
		cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), secret.DeepCopy(), getASOCluster()).Build()
		apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner.DeepCopy(), secret.DeepCopy(), identity("current", allowed)).Build()
		recorder := record.NewFakeRecorder(16)
		r := &asoSecretRevocationReconciler{ASOSecretReconciler: &ASOSecretReconciler{
			Client: cache, Recorder: recorder, apiReader: apiServer,
		}}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(secret)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(apiServer.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
		g.Expect(cache.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
	})

	t.Run("one inconclusive issuer lookup doesn't stop other revocations", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		flaky := issuedBy(owner, "flaky")
		other := forOldCluster(issuedBy(owner, "previous"))
		funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*infrav1.AzureClusterIdentity); ok && key.Name == "flaky" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "azureclusteridentities"}, key.Name, errors.New("rbac"))
			}
			return c.Get(ctx, key, obj, opts...)
		}}

		// The current identity allows the namespace: the denied issuer's Secret goes, the inconclusive one stays.
		res := run(t, owner, funcs, "", owner, identity("current", allowed), identity("previous", denied), identitySecret, flaky, other, getASOCluster())
		g.Expect(res.err).To(MatchError(ContainSubstring("forbidden")))
		g.Expect(getSecret(t, res.client, "old-cluster-aso-secret")).To(BeNil())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())

		// The current identity denies the namespace: that alone withdraws both.
		res = run(t, owner, funcs, "", owner, identity("current", denied), identity("previous", denied), identitySecret, flaky, other, getASOCluster())
		g.Expect(errors.Is(res.err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", res.err)
		g.Expect(getSecret(t, res.client, "old-cluster-aso-secret")).To(BeNil())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})

	t.Run("a Secret kept by finalizers is reported as still readable, once", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		secret := issuedBy(owner, "current")
		secret.Finalizers = []string{"example.com/hold"}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner, identity("current", denied), identitySecret, secret, getASOCluster()).Build()
		recorder := record.NewFakeRecorder(16)
		r := &ASOSecretReconciler{Client: c, Recorder: recorder, CredentialCache: azure.NewCredentialCache()}
		for range 2 {
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
			g.Expect(errors.Is(err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", err)
		}
		close(recorder.Events)
		var readable []string
		for e := range recorder.Events {
			if strings.Contains(e, "stays readable until its finalizers are removed") {
				readable = append(readable, e)
			}
			g.Expect(e).NotTo(ContainSubstring("Deleted ASO credential secret"))
			g.Expect(e).NotTo(ContainSubstring("No ASO credential secret to delete"), "the Secret is still readable")
		}
		g.Expect(readable).To(HaveLen(1))
	})

	t.Run("owners of another watch-filter shard are left alone", func(t *testing.T) {
		g := NewWithT(t)
		owner := azureClusterWithRef("current")
		res := run(t, owner, interceptor.Funcs{}, "shard-a", owner, identity("current", denied), identitySecret, issuedBy(owner, "current"), getASOCluster())
		g.Expect(res.err).NotTo(HaveOccurred())
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).NotTo(BeNil())

		labelled := azureClusterWithRef("current", func(c *infrav1.AzureCluster) {
			c.Labels = map[string]string{clusterv1.WatchLabel: "shard-a"}
		})
		res = run(t, labelled, interceptor.Funcs{}, "shard-a", labelled, identity("current", denied), identitySecret, issuedBy(labelled, "current"), getASOCluster())
		g.Expect(errors.Is(res.err, scope.ErrNamespaceNotAllowedByIdentity)).To(BeTrue(), "unexpected error: %v", res.err)
		g.Expect(getSecret(t, res.client, "my-cluster-aso-secret")).To(BeNil())
	})
}
