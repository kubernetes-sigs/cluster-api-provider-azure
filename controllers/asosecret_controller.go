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
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	asoconfig "github.com/Azure/azure-service-operator/v2/pkg/common/config"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	capilabels "sigs.k8s.io/cluster-api/util/labels"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/util/aso"
	"sigs.k8s.io/cluster-api-provider-azure/util/reconciler"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

const (
	// asoSecretIdentityAnnotation records on the ASO credential Secret CAPZ creates which
	// AzureClusterIdentity ("<namespace>/<name>") issued the credential. CAPZ uses it to revoke the
	// Secret when that identity is deleted or stops allowing the cluster's namespace, including after
	// the owner's identityRef has changed.
	asoSecretIdentityAnnotation = "sigs.k8s.io/cluster-api-provider-azure-aso-secret-identity" //nolint:gosec // an annotation key, not a credential
	// asoSecretIdentityUIDAnnotation records the UID of that AzureClusterIdentity, so a deleted identity
	// that was recreated with the same name isn't mistaken for the one that issued the credential.
	asoSecretIdentityUIDAnnotation = "sigs.k8s.io/cluster-api-provider-azure-aso-secret-identity-uid" //nolint:gosec // an annotation key, not a credential
	// asoSecretIdentityIndex indexes Secrets in the manager's cache by asoSecretIdentityAnnotation. CAPZ's
	// ASO credential Secrets without that annotation are indexed under asoSecretNoIssuer.
	asoSecretIdentityIndex = "capz.asoSecretIdentity"
	// asoSecretNoIssuer is the asoSecretIdentityIndex value of an ASO credential Secret written by a CAPZ
	// version that didn't record its issuer. It can't collide with an issuer, which is "<namespace>/<name>".
	asoSecretNoIssuer = "<no-issuer>"
	// asoSecretOwnerIndex indexes CAPZ's ASO credential Secrets by the UID of their controller owner.
	asoSecretOwnerIndex = "capz.asoSecretOwner" //nolint:gosec // an index name, not a credential
	// asoSecretSuffix ends the name of every ASO credential Secret CAPZ creates; see aso.GetASOSecretName.
	asoSecretSuffix = "-aso-secret"
)

// ASOSecretReconciler reconciles ASO secrets associated with AzureCluster objects.
type ASOSecretReconciler struct {
	client.Client
	Recorder         record.EventRecorder
	Timeouts         reconciler.Timeouts
	WatchFilterValue string
	CredentialCache  azure.CredentialCache

	// secretCache lists Secrets by asoSecretIdentityIndex. SetupWithManager sets it to the manager's cache.
	secretCache client.Reader
	// apiReader reads straight from the API server. Decisions to delete a Secret use it, so a stale
	// cache can't cause a valid credential to be revoked. SetupWithManager sets it.
	apiReader client.Reader
}

// reader returns the reader for decisions that can delete a Secret.
func (asos *ASOSecretReconciler) reader() client.Reader {
	if asos.apiReader != nil {
		return asos.apiReader
	}
	return asos.Client
}

// SetupWithManager initializes this controller with a manager.
func (asos *ASOSecretReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	_, log, done := tele.StartSpanWithLogger(ctx,
		"controllers.ASOSecretReconciler.SetupWithManager",
		tele.KVP("controller", "ASOSecret"),
	)
	defer done()

	if err := mgr.GetFieldIndexer().IndexField(ctx, &corev1.Secret{}, asoSecretIdentityIndex, asoSecretIdentityIndexFunc); err != nil {
		return errors.Wrap(err, "failed to index Secrets by issuing AzureClusterIdentity")
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &corev1.Secret{}, asoSecretOwnerIndex, asoSecretOwnerIndexFunc); err != nil {
		return errors.Wrap(err, "failed to index ASO secrets by owner")
	}
	asos.secretCache = mgr.GetCache()
	asos.apiReader = mgr.GetAPIReader()

	// A second controller revokes individual ASO credential Secrets. It works on the Secret itself, so a
	// revoked credential is found even if its owner now belongs to another Cluster or watch-filter shard.
	if err := ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		Named("ASOSecretRevocation").
		For(&corev1.Secret{}, builder.WithPredicates(predicate.NewPredicateFuncs(isCAPZASOSecretObject))).
		Watches(
			&infrav1.AzureClusterIdentity{},
			handler.EnqueueRequestsFromMapFunc(asos.azureClusterIdentityToIssuedASOSecrets),
		).
		Watches(
			&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(asos.namespaceToIssuedASOSecrets),
			builder.WithPredicates(predicate.LabelChangedPredicate{}),
		).
		Complete(&asoSecretRevocationReconciler{ASOSecretReconciler: asos}); err != nil {
		return errors.Wrap(err, "failed to set up the ASO secret revocation controller")
	}

	// The owner must still enqueue when it clears block-move while paused for an explicit move.
	ownerEvents := builder.WithPredicates(
		predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, asos.WatchFilterValue),
		predicate.Or(predicates.ResourceNotPaused(mgr.GetScheme(), log), predicate.NewPredicateFuncs(readyForASOSecretRemoval)),
	)

	// The watch-filter label, external management and pause only decide whether CAPZ may issue
	// credentials, so Reconcile applies them itself instead of global event filters. That way events for
	// the ASO Secrets, AzureClusterIdentities and Namespaces always reach the revocation logic.
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&infrav1.AzureCluster{}, ownerEvents).
		Named("ASOSecret").
		Owns(&corev1.Secret{}).
		// Add a watch on ASO secrets owned by an AzureManagedControlPlane
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestForOwner(asos.Scheme(), asos.RESTMapper(), &infrav1.AzureManagedControlPlane{}, handler.OnlyControllerOwner()),
		).
		// Add a watch on infrav1.AzureManagedControlPlane.
		Watches(
			&infrav1.AzureManagedControlPlane{},
			&handler.EnqueueRequestForObject{},
			ownerEvents,
		).
		// Add a watch on clusterv1.Cluster object for unpause notifications.
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(util.ClusterToInfrastructureMapFunc(ctx, infrav1.GroupVersion.WithKind(infrav1.AzureClusterKind), mgr.GetClient(), &infrav1.AzureCluster{})),
			builder.WithPredicates(
				predicates.ClusterUnpaused(mgr.GetScheme(), log),
				predicates.ResourceNotPausedAndHasFilterLabel(mgr.GetScheme(), log, asos.WatchFilterValue),
			),
		).
		// Revoke (or restore) ASO credential Secrets as soon as an AzureClusterIdentity changes.
		Watches(
			&infrav1.AzureClusterIdentity{},
			handler.EnqueueRequestsFromMapFunc(asos.azureClusterIdentityToASOSecretOwners),
		).
		// Re-evaluate allowedNamespaces selectors when a namespace's labels change.
		Watches(
			&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(asos.namespaceToASOSecretOwners),
			builder.WithPredicates(predicate.LabelChangedPredicate{}),
		).
		Complete(asos)
}

// Reconcile reconciles the ASO secrets associated with AzureCluster and AzureManagedControlPlane objects.
func (asos *ASOSecretReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	ctx, cancel := context.WithTimeout(ctx, asos.Timeouts.DefaultedLoopTimeout())
	defer cancel()

	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ASOSecret.Reconcile",
		tele.KVP("namespace", req.Namespace),
		tele.KVP("name", req.Name),
	)
	defer done()

	// An AzureCluster and an AzureManagedControlPlane can share a namespace and name while belonging to
	// different Clusters, and a request doesn't say which kind it's for, so reconcile every owner that
	// has this key. Owners are read from the API server: their identityRef decides which Secrets are
	// revoked, so it must not come from a stale cache.
	var owners []client.Object
	azureCluster := &infrav1.AzureCluster{}
	if err := asos.reader().Get(ctx, req.NamespacedName, azureCluster); err == nil {
		owners = append(owners, azureCluster)
	} else if !apierrors.IsNotFound(err) {
		return reconcile.Result{}, err
	}
	azureManagedControlPlane := &infrav1.AzureManagedControlPlane{}
	if err := asos.reader().Get(ctx, req.NamespacedName, azureManagedControlPlane); err == nil {
		owners = append(owners, azureManagedControlPlane)
	} else if !apierrors.IsNotFound(err) {
		return reconcile.Result{}, err
	}

	if len(owners) == 0 {
		asos.Recorder.Event(azureCluster, corev1.EventTypeNormal, "AzureClusterObjectNotFound",
			fmt.Sprintf("AzureCluster object %s/%s not found", req.Namespace, req.Name))
		asos.Recorder.Event(azureManagedControlPlane, corev1.EventTypeNormal, "AzureManagedControlPlaneObjectNotFound",
			fmt.Sprintf("AzureManagedControlPlane object %s/%s not found", req.Namespace, req.Name))
		log.Info("object was not found")
		return reconcile.Result{}, nil
	}

	var errs []error
	for _, owner := range owners {
		if err := asos.reconcileOwner(ctx, owner); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 1 {
		return reconcile.Result{}, errs[0]
	}
	return reconcile.Result{}, kerrors.NewAggregate(errs)
}

// reconcileOwner reconciles the ASO credential Secret of one AzureCluster or AzureManagedControlPlane.
func (asos *ASOSecretReconciler) reconcileOwner(ctx context.Context, owner client.Object) error {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ASOSecretReconciler.reconcileOwner",
		tele.KVP("kind", fmt.Sprintf("%T", owner)),
	)
	defer done()

	// Another CAPZ instance, selected by the watch-filter label, handles this owner.
	if asos.WatchFilterValue != "" && !capilabels.HasWatchLabel(owner, asos.WatchFilterValue) {
		return nil
	}

	var identityRef *corev1.ObjectReference
	var ownerMeta metav1.ObjectMeta
	switch o := owner.(type) {
	case *infrav1.AzureCluster:
		identityRef, ownerMeta = o.Spec.IdentityRef, o.ObjectMeta
	case *infrav1.AzureManagedControlPlane:
		identityRef, ownerMeta = o.Spec.IdentityRef, o.ObjectMeta
	default:
		return errors.Errorf("unsupported ASO secret owner %T", owner)
	}

	ownerRef, err := asoSecretOwnerRef(owner, asos.Scheme())
	if err != nil {
		return err
	}

	// Fetch the Cluster. Without one CAPZ can't issue credentials, but it still revokes them. A missing
	// Cluster is still reported as an error, after revocation.
	cluster, clusterErr := asos.getOwnerCluster(ctx, ownerMeta)
	if clusterErr != nil && !apierrors.IsNotFound(clusterErr) {
		return clusterErr
	}
	if cluster == nil {
		log.Info("Cluster Controller has not yet set OwnerRef")
	} else {
		log = log.WithValues("cluster", cluster.Name)
		ctx = ctrl.LoggerInto(ctx, log)
	}

	// Revocation comes first and doesn't depend on the pause or external-management checks in
	// issueASOSecret: those stop CAPZ from issuing credentials, not from withdrawing one it issued.
	legacy, revokeErr := asos.revokeUnauthorizedASOSecrets(ctx, owner, cluster, ownerRef, identityRef)
	written := ""
	var issueErr error
	if revokeErr == nil && cluster != nil {
		written, issueErr = asos.issueASOSecret(ctx, owner, cluster, ownerRef, identityRef)
	}
	// A Secret written before CAPZ recorded its issuer can't be trusted: it may hold the credential of an
	// identity the owner used before, even one that shares the current identity's client ID. It's kept
	// only if it was just rewritten and stamped from the owner's current, authorized identity. If
	// revocation or reissuing couldn't be decided, for example because reading the cluster's Namespace
	// failed, the decision waits for the retry, as it does in the revocation controller.
	var withdrawErr error
	if revokeErr == nil && !errors.Is(issueErr, errASOCredentialUndecided) {
		withdrawErr = asos.withdrawLegacyASOSecrets(ctx, owner, legacy, written)
	}
	return joinErrors(revokeErr, issueErr, withdrawErr, clusterErr)
}

// clusterctl discovers Secrets before pausing the Cluster. Only an explicit pause of the
// credential owner, after its ASO resources are paused, can prepare it for discovery.
func readyForASOSecretRemoval(owner client.Object) bool {
	_, blocked := owner.GetAnnotations()[clusterctlv1.BlockMoveAnnotation]
	return !blocked && annotations.HasPaused(owner) && owner.GetAnnotations()[aso.PrepareForMoveAnnotation] == "true"
}

// issueASOSecret creates or updates owner's ASO credential Secret from its current identity, unless CAPZ
// doesn't manage the owner or it's paused. It returns the name of the Secret it wrote, if it wrote one.
func (asos *ASOSecretReconciler) issueASOSecret(ctx context.Context, owner client.Object, cluster *clusterv1.Cluster, ownerRef metav1.OwnerReference, identityRef *corev1.ObjectReference) (string, error) {
	log := ctrl.LoggerFrom(ctx)

	// CAPZ doesn't reconcile an externally managed AzureCluster, so it doesn't issue credentials for it.
	// (The AzureManagedControlPlane controller doesn't honor the annotation, so CAPZ still manages
	// those control planes and their ASO resources still need the Secret.)
	if ac, ok := owner.(*infrav1.AzureCluster); ok && annotations.IsExternallyManaged(ac) {
		log.V(4).Info("AzureCluster is externally managed, not issuing an ASO credential secret")
		return "", nil
	}

	// Return early if the ASO Secret Owner(AzureCluster or AzureManagedControlPlane) or Cluster is paused.
	if annotations.IsPaused(cluster, owner) {
		if readyForASOSecretRemoval(owner) {
			return "", asos.deleteOwnedASOSecret(ctx, cluster, ownerRef)
		}
		log.Info(fmt.Sprintf("%T or linked Cluster is marked as paused. Won't reconcile", owner))
		asos.Recorder.Event(owner, corev1.EventTypeNormal, "ClusterPaused",
			fmt.Sprintf("%T or linked Cluster is marked as paused. Won't reconcile", owner))
		return "", nil
	}

	subscriptionID, err := asoSecretSubscriptionID(owner)
	if err != nil {
		return "", err
	}

	// Construct the ASO secret for this Cluster
	newASOSecret, err := asos.createSecretFromClusterIdentity(ctx, identityRef, cluster, subscriptionID)
	if err != nil {
		return "", asos.handleCertPathNotAllowed(ctx, owner, cluster, ownerRef, err)
	}
	if newASOSecret == nil {
		if err := asos.deleteOwnedASOSecret(ctx, cluster, ownerRef); err != nil {
			return "", errors.Wrap(err, "failed to delete unused ASO secret")
		}
		return "", nil
	}

	newASOSecret.OwnerReferences = []metav1.OwnerReference{ownerRef}
	written, err := asos.writeASOSecret(ctx, cluster, ownerRef, newASOSecret)
	if err != nil {
		asos.Recorder.Event(cluster, corev1.EventTypeWarning, "Error reconciling ASO secret", err.Error())
		return "", undecided(errors.Wrap(err, "failed to reconcile ASO secret"))
	}
	if !written {
		return "", nil
	}
	return newASOSecret.Name, nil
}

// getOwnerCluster returns the Cluster that owns the object with ownerMeta, read from the API server, or
// nil if it has no Cluster owner reference. A Cluster that's referenced but missing is a NotFound error.
// It mirrors util.GetOwnerCluster, which only accepts a cached client.
func (asos *ASOSecretReconciler) getOwnerCluster(ctx context.Context, ownerMeta metav1.ObjectMeta) (*clusterv1.Cluster, error) {
	for _, ref := range ownerMeta.GetOwnerReferences() {
		if ref.Kind != "Cluster" {
			continue
		}
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if gv.Group != clusterv1.GroupVersion.Group {
			continue
		}
		cluster := &clusterv1.Cluster{}
		if err := asos.reader().Get(ctx, client.ObjectKey{Namespace: ownerMeta.Namespace, Name: ref.Name}, cluster); err != nil {
			return nil, errors.Wrapf(err, "failed to get Cluster %s", klog.KRef(ownerMeta.Namespace, ref.Name))
		}
		return cluster, nil
	}
	return nil, nil
}

// asoSecretSubscriptionID returns the subscription the ASO credential Secret targets, resolved the way
// the cluster scope resolves it: the owner's subscriptionID, or else the AZURE_SUBSCRIPTION_ID
// environment variable. Resolving it here avoids building an authenticated scope, which would load the
// credential of whatever identity instance is in the cache.
func asoSecretSubscriptionID(owner client.Object) (string, error) {
	var subscriptionID string
	switch o := owner.(type) {
	case *infrav1.AzureCluster:
		subscriptionID = o.Spec.SubscriptionID
	case *infrav1.AzureManagedControlPlane:
		subscriptionID = o.Spec.SubscriptionID
	}
	if subscriptionID == "" {
		subscriptionID = os.Getenv("AZURE_SUBSCRIPTION_ID")
	}
	subscriptionID = strings.TrimSuffix(subscriptionID, "\n")
	if subscriptionID == "" {
		return "", errors.New("subscriptionID is not set in cluster or AZURE_SUBSCRIPTION_ID env var")
	}
	return subscriptionID, nil
}

// joinErrors returns nil, the only non-nil error, or an aggregate of the non-nil errors.
func joinErrors(errs ...error) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	default:
		return kerrors.NewAggregate(nonNil)
	}
}

// errASOCredentialUndecided is matched, with errors.Is, by a failure to build or write an ASO credential
// that says nothing about whether the cluster may have it, such as a failed read from the API server.
// CAPZ doesn't withdraw a Secret on it, but retries.
var errASOCredentialUndecided = errors.New("ASO credential could not be determined")

// undecidedError marks err as matching errASOCredentialUndecided, without changing its message.
type undecidedError struct{ error }

func (e undecidedError) Is(target error) bool { return target == errASOCredentialUndecided }

func (e undecidedError) Unwrap() error { return e.error }

// undecided marks err as matching errASOCredentialUndecided.
func undecided(err error) error {
	if err == nil {
		return nil
	}
	return undecidedError{err}
}

// errASOSecretIssuerUnknown marks an ASO credential Secret written before CAPZ recorded its issuer.
var errASOSecretIssuerUnknown = errors.New("ASO credential secret has no recorded issuing AzureClusterIdentity")

// revokeUnauthorizedASOSecrets deletes the owner's CAPZ-owned ASO credential Secrets whose issuing
// identity has been deleted, replaced or no longer allows the namespace. That covers every such Secret
// the owner controls, including one named for a Cluster the owner no longer belongs to. A lookup that
// fails for one Secret doesn't stop the others, or the check of the owner's current identity: when that
// identity can't be used, all of the owner's Secrets are deleted and the reason is returned, so it's
// surfaced and retried. Secrets without a recorded issuer are returned for withdrawLegacyASOSecrets.
// cluster is the owner's Cluster, or nil if it has none.
func (asos *ASOSecretReconciler) revokeUnauthorizedASOSecrets(ctx context.Context, owner client.Object, cluster *clusterv1.Cluster, ownerRef metav1.OwnerReference, identityRef *corev1.ObjectReference) (legacy []*corev1.Secret, err error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ASOSecretReconciler.revokeUnauthorizedASOSecrets")
	defer done()

	secrets, err := asos.listOwnedASOSecrets(ctx, owner, ownerRef)
	if err != nil {
		return nil, err
	}
	var errs []error
	var kept []*corev1.Secret
	for _, secret := range secrets {
		if secret.Annotations[asoSecretIdentityAnnotation] == "" {
			legacy = append(legacy, secret)
			continue
		}
		cause, err := asos.issuerRevocation(ctx, secret)
		if err != nil {
			// Inconclusive for this Secret only.
			errs = append(errs, err)
			kept = append(kept, secret)
			continue
		}
		if cause == nil {
			kept = append(kept, secret)
			continue
		}
		log.Info("revoking ASO credential secret", "secret", secret.Name, "reason", cause.Error())
		if err := asos.revoke(ctx, owner, secret, cause); err != nil {
			errs = append(errs, err)
		}
	}

	if identityRef == nil {
		// No current identity to evaluate; Secrets were judged by their issuers above.
		return legacy, joinErrors(errs...)
	}
	cause, err := asos.identityRevocation(ctx, identityRef, owner.GetNamespace())
	if err != nil {
		return legacy, joinErrors(append(errs, err)...)
	}
	if cause == nil {
		return legacy, joinErrors(errs...)
	}

	// The owner's current identity can't be used, so none of its credentials may stay.
	log.Info("AzureClusterIdentity can't be used by this cluster, revoking ASO credential secrets", "reason", cause.Error())
	all := append(kept, legacy...)
	for _, secret := range all {
		if err := asos.revoke(ctx, owner, secret, cause); err != nil {
			errs = append(errs, err)
		}
	}
	if len(all) == 0 && cluster != nil {
		// A Secret with the cluster's ASO secret name that CAPZ doesn't own is left in place, so report it:
		// the user has to delete it. No Secret at all isn't reported: either CAPZ never issued one, as when
		// the identity doesn't exist yet on a new cluster, or its revocation was already reported. The
		// owner's NetworkInfrastructureReady condition and the returned error report the cause.
		_, conflict, err := asos.getOwnedASOSecret(ctx, cluster, ownerRef)
		switch {
		case err != nil:
			errs = append(errs, err)
		case conflict:
			asos.recordRevocation(owner, aso.GetASOSecretName(cluster.GetName()), cause, revocationNotOwned)
		}
	}
	return nil, joinErrors(append(errs, errors.Wrap(cause, "cannot issue ASO credential secret"))...)
}

// withdrawLegacyASOSecrets deletes the Secrets in legacy, which have no recorded issuer, except the one
// named written, which CAPZ just rewrote and stamped from the owner's current, authorized identity.
func (asos *ASOSecretReconciler) withdrawLegacyASOSecrets(ctx context.Context, owner client.Object, legacy []*corev1.Secret, written string) error {
	var errs []error
	for _, secret := range legacy {
		if secret.Name == written {
			continue
		}
		cause := errors.Wrapf(errASOSecretIssuerUnknown, "%s couldn't be reissued from the current AzureClusterIdentity", secret.Name)
		ctrl.LoggerFrom(ctx).Info("withdrawing ASO credential secret", "secret", secret.Name, "reason", cause.Error())
		if err := asos.revoke(ctx, owner, secret, cause); err != nil {
			errs = append(errs, err)
		}
	}
	return joinErrors(errs...)
}

// issuerRevocation reports why the credential in secret, which records its issuer, may no longer be used
// in its namespace: the identity that issued it was deleted, was replaced by another identity with the
// same name, or no longer allows the namespace. It returns a nil cause when the credential is still
// authorized, and an error when that can't be determined.
func (asos *ASOSecretReconciler) issuerRevocation(ctx context.Context, secret *corev1.Secret) (cause error, err error) {
	issuer := secret.Annotations[asoSecretIdentityAnnotation]
	issuerNamespace, issuerName, ok := strings.Cut(issuer, "/")
	if !ok || issuerNamespace == "" || issuerName == "" {
		return errors.Errorf("unrecognized issuing AzureClusterIdentity %q", issuer), nil
	}
	identity, cause, err := asos.allowedIdentity(ctx, &corev1.ObjectReference{Namespace: issuerNamespace, Name: issuerName}, secret.Namespace)
	if err != nil || cause != nil {
		return cause, err
	}
	if uid := secret.Annotations[asoSecretIdentityUIDAnnotation]; uid != "" && uid != string(identity.UID) {
		return errors.Errorf("AzureClusterIdentity %s was deleted and recreated since it issued ASO credential secret %s", issuer, secret.Name), nil
	}
	return nil, nil
}

// allowedIdentity returns the identity ref refers to if it allows clusterNamespace. Otherwise it returns
// why it doesn't (it doesn't exist, or its allowedNamespaces excludes clusterNamespace) as cause, or an
// error when that can't be determined, for example because a lookup was forbidden. It reads from the
// API server, because its answer can lead to a Secret being deleted.
func (asos *ASOSecretReconciler) allowedIdentity(ctx context.Context, ref *corev1.ObjectReference, clusterNamespace string) (identity *infrav1.AzureClusterIdentity, cause error, err error) {
	identity, err = scope.GetAllowedClusterIdentity(ctx, asos.reader(), ref, clusterNamespace)
	switch {
	case err == nil:
		return identity, nil, nil
	case errors.Is(err, scope.ErrNamespaceNotAllowedByIdentity), errors.Is(err, scope.ErrAzureClusterIdentityNotFound):
		return nil, err, nil
	default:
		return nil, nil, err
	}
}

// identityRevocation reports why the identity referenced by ref can no longer back credentials for
// clusterNamespace, as allowedIdentity does.
func (asos *ASOSecretReconciler) identityRevocation(ctx context.Context, ref *corev1.ObjectReference, clusterNamespace string) (cause error, err error) {
	_, cause, err = asos.allowedIdentity(ctx, ref, clusterNamespace)
	return cause, err
}

// revoke deletes secret because of cause and records what happened on obj.
func (asos *ASOSecretReconciler) revoke(ctx context.Context, obj client.Object, secret *corev1.Secret, cause error) error {
	result, err := asos.deleteASOSecret(ctx, secret)
	if err != nil {
		return errors.Wrapf(err, "failed to revoke ASO credential secret %s", secret.Name)
	}
	switch result {
	case secretDeleted:
		asos.recordRevocation(obj, secret.Name, cause, revocationDeleted)
	case secretDeletionPending:
		asos.recordRevocation(obj, secret.Name, cause, revocationPending)
	case secretGone:
	}
	return nil
}

// revocationOutcome says what CAPZ did about a credential it decided to revoke.
type revocationOutcome int

const (
	// revocationDeleted means the Secret was deleted.
	revocationDeleted revocationOutcome = iota
	// revocationPending means the Secret was marked for deletion but finalizers keep it readable.
	revocationPending
	// revocationNotOwned means a Secret with that name exists but CAPZ doesn't own it.
	revocationNotOwned
	// revocationUnverified means CAPZ couldn't confirm it created the Secret, so it left it in place.
	revocationUnverified
)

// recordRevocation emits a Warning event that says what happened to a credential CAPZ revoked.
func (asos *ASOSecretReconciler) recordRevocation(obj client.Object, secretName string, cause error, outcome revocationOutcome) {
	reason := "ASOSecretIssuerChanged"
	switch {
	case errors.Is(cause, scope.ErrNamespaceNotAllowedByIdentity):
		reason = infrav1.NamespaceNotAllowedByIdentity
	case errors.Is(cause, scope.ErrAzureClusterIdentityNotFound):
		reason = azureClusterIdentityNotFoundReason
	case errors.Is(cause, errASOSecretIssuerUnknown):
		reason = "ASOSecretIssuerUnknown"
	}
	switch outcome {
	case revocationDeleted:
		asos.Recorder.Eventf(obj, corev1.EventTypeWarning, reason, "Deleted ASO credential secret %s: %v", secretName, cause)
	case revocationPending:
		asos.Recorder.Eventf(obj, corev1.EventTypeWarning, reason, "Requested deletion of ASO credential secret %s, but it stays readable until its finalizers are removed: %v", secretName, cause)
	case revocationNotOwned:
		asos.Recorder.Eventf(obj, corev1.EventTypeWarning, reason, "Secret %s is not owned by CAPZ and was left in place: %v", secretName, cause)
	case revocationUnverified:
		asos.Recorder.Eventf(obj, corev1.EventTypeWarning, reason, "Secret %s looks like a CAPZ ASO credential secret but CAPZ couldn't confirm it created it, so it was left in place; delete it if it's no longer needed: %v", secretName, cause)
	}
}

// asoSecretOwnerRef returns the controller owner reference CAPZ sets on the ASO secrets it creates for
// obj. The kind comes from the scheme, because a typed object's TypeMeta isn't always populated.
func asoSecretOwnerRef(obj client.Object, scheme *runtime.Scheme) (metav1.OwnerReference, error) {
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return metav1.OwnerReference{}, errors.Wrap(err, "failed to determine the ASO secret owner's kind")
	}
	return metav1.OwnerReference{
		APIVersion: gvk.GroupVersion().String(),
		Kind:       gvk.Kind,
		Name:       obj.GetName(),
		UID:        obj.GetUID(),
		Controller: ptr.To(true),
	}, nil
}

// asoSecretIdentityKey returns the "<namespace>/<name>" of the AzureClusterIdentity that ref refers to.
func asoSecretIdentityKey(ref *corev1.ObjectReference, defaultNamespace string) string {
	if ref == nil {
		return ""
	}
	namespace := ref.Namespace
	if namespace == "" {
		namespace = defaultNamespace
	}
	return namespace + "/" + ref.Name
}

func asoSecretIdentityIndexFunc(o client.Object) []string {
	if issuer := o.GetAnnotations()[asoSecretIdentityAnnotation]; issuer != "" {
		return []string{issuer}
	}
	if isCAPZASOSecretObject(o) {
		return []string{asoSecretNoIssuer}
	}
	return nil
}

func asoSecretOwnerIndexFunc(o client.Object) []string {
	if !isCAPZASOSecretObject(o) {
		return nil
	}
	return []string{string(metav1.GetControllerOf(o).UID)}
}

// isCAPZASOSecretObject reports whether o looks like an ASO credential Secret CAPZ created: it's named
// "<cluster>-aso-secret", carries CAPZ's ownership label for that cluster, and is controlled by an
// AzureCluster or AzureManagedControlPlane. It doesn't check which owner instance controls it.
func isCAPZASOSecretObject(o client.Object) bool {
	clusterName, ok := strings.CutSuffix(o.GetName(), asoSecretSuffix)
	if !ok || clusterName == "" || o.GetLabels()[clusterName] != string(infrav1.ResourceLifecycleOwned) {
		return false
	}
	ref := metav1.GetControllerOf(o)
	if ref == nil || (ref.Kind != infrav1.AzureClusterKind && ref.Kind != infrav1.AzureManagedControlPlaneKind) {
		return false
	}
	return referSameObject(*ref, metav1.OwnerReference{APIVersion: infrav1.GroupVersion.String(), Kind: ref.Kind, Name: ref.Name})
}

// listOwnedASOSecrets returns every ASO credential Secret CAPZ created for owner, whichever Cluster it
// was named for, except Secrets already being deleted.
func (asos *ASOSecretReconciler) listOwnedASOSecrets(ctx context.Context, owner client.Object, ownerRef metav1.OwnerReference) ([]*corev1.Secret, error) {
	secrets := &corev1.SecretList{}
	var err error
	if asos.secretCache != nil {
		err = asos.secretCache.List(ctx, secrets, client.InNamespace(owner.GetNamespace()), client.MatchingFields{asoSecretOwnerIndex: string(owner.GetUID())})
	} else {
		err = asos.List(ctx, secrets, client.InNamespace(owner.GetNamespace()))
	}
	if err != nil {
		return nil, errors.Wrap(err, "failed to list ASO secrets")
	}
	var owned []*corev1.Secret
	for i := range secrets.Items {
		// A Secret already being deleted has been revoked as far as CAPZ can.
		if isCAPZASOSecretObject(&secrets.Items[i]) && hasASOSecretOwner(&secrets.Items[i], ownerRef) && secrets.Items[i].DeletionTimestamp == nil {
			owned = append(owned, &secrets.Items[i])
		}
	}
	return owned, nil
}

// isCAPZOwnedASOSecret reports whether secret is the ASO credential Secret CAPZ created for owner: it
// must carry CAPZ's ownership label for the cluster and owner's controller reference, including its UID.
// CAPZ uses this one test before it updates or deletes the Secret.
func isCAPZOwnedASOSecret(secret *corev1.Secret, clusterName string, owner metav1.OwnerReference) bool {
	return secret.Labels[clusterName] == string(infrav1.ResourceLifecycleOwned) && hasASOSecretOwner(secret, owner)
}

// handleCertPathNotAllowed returns err unchanged. When err says the identity's
// spec.certPath is outside the allowed directories, it first deletes the
// CAPZ-owned ASO secret, which may hold file contents copied from that path
// before the restriction existed, so ASO stops using them.
func (asos *ASOSecretReconciler) handleCertPathNotAllowed(ctx context.Context, owner client.Object, cluster *clusterv1.Cluster, ownerRef metav1.OwnerReference, err error) error {
	if !errors.Is(err, azure.ErrCertPathNotAllowed) {
		return err
	}
	asos.Recorder.Event(owner, corev1.EventTypeWarning, "CertPathNotAllowed", err.Error())
	if annotations.IsPaused(cluster, owner) {
		return err
	}
	if delErr := asos.deleteOwnedASOSecret(ctx, cluster, ownerRef); delErr != nil {
		return kerrors.NewAggregate([]error{err, delErr})
	}
	return err
}

func hasASOSecretOwner(secret *corev1.Secret, expected metav1.OwnerReference) bool {
	for _, owner := range secret.OwnerReferences {
		if referSameObject(owner, expected) &&
			owner.UID == expected.UID &&
			owner.Controller != nil && *owner.Controller {
			return true
		}
	}
	return false
}

// getOwnedASOSecret returns the cluster's ASO secret if CAPZ owns it for owner. conflict reports that a
// Secret with that name exists but isn't CAPZ-owned; CAPZ never writes to or deletes such a Secret.
func (asos *ASOSecretReconciler) getOwnedASOSecret(ctx context.Context, cluster *clusterv1.Cluster, owner metav1.OwnerReference) (secret *corev1.Secret, conflict bool, err error) {
	existing := &corev1.Secret{}
	key := client.ObjectKey{
		Name:      aso.GetASOSecretName(cluster.GetName()),
		Namespace: cluster.GetNamespace(),
	}
	if err := asos.Get(ctx, key, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrap(err, "failed to get ASO secret")
	}
	if !isCAPZOwnedASOSecret(existing, cluster.GetName(), owner) {
		return nil, true, nil
	}
	return existing, false, nil
}

// deleteResult says what deleting a Secret achieved.
type deleteResult int

const (
	// secretGone means the Secret no longer existed.
	secretGone deleteResult = iota
	// secretDeleted means the Secret was deleted.
	secretDeleted
	// secretDeletionPending means the Secret was marked for deletion but its finalizers keep it readable.
	secretDeletionPending
)

// deleteASOSecret deletes exactly the Secret whose ownership was checked: the UID and resourceVersion
// preconditions make the delete fail if the Secret was replaced or changed since it was read.
func (asos *ASOSecretReconciler) deleteASOSecret(ctx context.Context, secret *corev1.Secret) (deleteResult, error) {
	err := asos.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
	switch {
	case apierrors.IsNotFound(err):
		return secretGone, nil
	case apierrors.IsConflict(err):
		return secretGone, errors.Wrap(err, "ASO secret changed after its ownership was checked, will retry")
	case err != nil:
		return secretGone, err
	case len(secret.Finalizers) > 0:
		return secretDeletionPending, nil
	default:
		return secretDeleted, nil
	}
}

// deleteOwnedASOSecret deletes the cluster's ASO secret if, and only if, CAPZ created it for owner. A
// missing Secret, or one that isn't CAPZ-owned, is left alone.
func (asos *ASOSecretReconciler) deleteOwnedASOSecret(ctx context.Context, cluster *clusterv1.Cluster, owner metav1.OwnerReference) error {
	secret, conflict, err := asos.getOwnedASOSecret(ctx, cluster, owner)
	if err != nil || secret == nil {
		if conflict {
			ctrl.LoggerFrom(ctx).Info("skipping delete of ASO secret that is not owned by CAPZ", "secret", aso.GetASOSecretName(cluster.GetName()))
		}
		return err
	}
	_, err = asos.deleteASOSecret(ctx, secret)
	return err
}

// writeASOSecret creates the cluster's ASO secret, or updates it if CAPZ owns it for owner, and reports
// whether the Secret now holds desired. A Secret with that name that CAPZ doesn't own is left untouched:
// CAPZ neither adopts nor overwrites it.
func (asos *ASOSecretReconciler) writeASOSecret(ctx context.Context, cluster *clusterv1.Cluster, owner metav1.OwnerReference, desired *corev1.Secret) (bool, error) {
	log := ctrl.LoggerFrom(ctx)

	existing := &corev1.Secret{}
	err := asos.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		// AlreadyExists means another writer created it first; retry and apply the ownership check.
		if err := asos.Create(ctx, desired); err != nil {
			return false, errors.Wrap(err, "failed to create secret")
		}
		return true, nil
	}
	if err != nil {
		return false, errors.Wrap(err, "failed to fetch existing secret")
	}
	if !isCAPZOwnedASOSecret(existing, cluster.GetName(), owner) {
		log.V(2).Info("not writing ASO secret: a Secret with that name exists that CAPZ doesn't own", "secret", client.ObjectKeyFromObject(existing))
		return false, nil
	}

	annotationsCurrent := true
	for k, v := range desired.Annotations {
		annotationsCurrent = annotationsCurrent && existing.Annotations[k] == v
	}
	if equality.Semantic.DeepEqual(existing.Data, desired.Data) && annotationsCurrent {
		log.V(2).Info("returning early from secret reconcile, no update needed")
		return true, nil
	}
	existing.Data = desired.Data
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	for k, v := range desired.Annotations {
		existing.Annotations[k] = v
	}
	// The update carries the resourceVersion read above, so it fails if the Secret changed meanwhile.
	if err := asos.Update(ctx, existing); err != nil {
		return false, errors.Wrap(err, "failed to update secret when diff was required")
	}
	return true, nil
}

// azureClusterIdentityToASOSecretOwners maps an AzureClusterIdentity to the AzureClusters and
// AzureManagedControlPlanes that reference it. Secrets the identity issued are handled by the
// revocation controller, through azureClusterIdentityToIssuedASOSecrets.
func (asos *ASOSecretReconciler) azureClusterIdentityToASOSecretOwners(ctx context.Context, o client.Object) []reconcile.Request {
	log := ctrl.LoggerFrom(ctx)
	identityKey := o.GetNamespace() + "/" + o.GetName()

	seen := map[types.NamespacedName]bool{}
	var requests []reconcile.Request
	add := func(key types.NamespacedName) {
		if !seen[key] {
			seen[key] = true
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}

	var listOpts []client.ListOption
	if asos.WatchFilterValue != "" {
		listOpts = append(listOpts, client.MatchingLabels{clusterv1.WatchLabel: asos.WatchFilterValue})
	}
	azureClusters := &infrav1.AzureClusterList{}
	if err := asos.List(ctx, azureClusters, listOpts...); err != nil {
		log.Error(err, "failed to list AzureClusters for AzureClusterIdentity", "identity", identityKey)
	} else {
		for i := range azureClusters.Items {
			ac := &azureClusters.Items[i]
			if ac.Spec.IdentityRef != nil && asoSecretIdentityKey(ac.Spec.IdentityRef, ac.Namespace) == identityKey {
				add(client.ObjectKeyFromObject(ac))
			}
		}
	}
	controlPlanes := &infrav1.AzureManagedControlPlaneList{}
	if err := asos.List(ctx, controlPlanes, listOpts...); err != nil {
		log.Error(err, "failed to list AzureManagedControlPlanes for AzureClusterIdentity", "identity", identityKey)
	} else {
		for i := range controlPlanes.Items {
			cp := &controlPlanes.Items[i]
			if cp.Spec.IdentityRef != nil && asoSecretIdentityKey(cp.Spec.IdentityRef, cp.Namespace) == identityKey {
				add(client.ObjectKeyFromObject(cp))
			}
		}
	}

	return requests
}

// namespaceToASOSecretOwners maps a Namespace to the AzureClusters and AzureManagedControlPlanes in it,
// so that a label change re-evaluates allowedNamespaces selectors.
func (asos *ASOSecretReconciler) namespaceToASOSecretOwners(ctx context.Context, o client.Object) []reconcile.Request {
	log := ctrl.LoggerFrom(ctx)

	listOpts := []client.ListOption{client.InNamespace(o.GetName())}
	if asos.WatchFilterValue != "" {
		listOpts = append(listOpts, client.MatchingLabels{clusterv1.WatchLabel: asos.WatchFilterValue})
	}
	var requests []reconcile.Request
	azureClusters := &infrav1.AzureClusterList{}
	if err := asos.List(ctx, azureClusters, listOpts...); err != nil {
		log.Error(err, "failed to list AzureClusters for Namespace", "namespace", o.GetName())
	} else {
		for i := range azureClusters.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&azureClusters.Items[i])})
		}
	}
	controlPlanes := &infrav1.AzureManagedControlPlaneList{}
	if err := asos.List(ctx, controlPlanes, listOpts...); err != nil {
		log.Error(err, "failed to list AzureManagedControlPlanes for Namespace", "namespace", o.GetName())
	} else {
		for i := range controlPlanes.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&controlPlanes.Items[i])})
		}
	}
	return requests
}

func (asos *ASOSecretReconciler) createSecretFromClusterIdentity(ctx context.Context, clusterIdentity *corev1.ObjectReference, cluster *clusterv1.Cluster, subscriptionID string) (*corev1.Secret, error) {
	newASOSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      aso.GetASOSecretName(cluster.GetName()),
			Namespace: cluster.GetNamespace(),
			Labels: map[string]string{
				cluster.GetName(): string(infrav1.ResourceLifecycleOwned),
			},
		},
		Data: map[string][]byte{
			asoconfig.AzureSubscriptionID: []byte(subscriptionID),
		},
	}

	// Re-check allowedNamespaces right before credentials are copied, independently of the scope.
	// It's read from the API server, so the credential copied and the issuer recorded below come from
	// the identity instance that passed authorization, not an older one still in the cache.
	identity, err := scope.GetAllowedClusterIdentity(ctx, asos.reader(), clusterIdentity, cluster.GetNamespace())
	if err != nil {
		err = errors.Wrap(err, "failed to retrieve AzureClusterIdentity")
		if !errors.Is(err, scope.ErrNamespaceNotAllowedByIdentity) && !errors.Is(err, scope.ErrAzureClusterIdentityNotFound) {
			// No decision was made, for example because reading the cluster's Namespace failed.
			err = undecided(err)
		}
		return nil, err
	}
	// Record the issuing identity, so CAPZ can revoke the Secret if it's later deleted, replaced or restricted.
	newASOSecret.Annotations = map[string]string{
		asoSecretIdentityAnnotation:    identity.Namespace + "/" + identity.Name,
		asoSecretIdentityUIDAnnotation: string(identity.UID),
	}

	if identity.Spec.Type == infrav1.AzureCLI {
		// AzureCLI credentials belong to CAPZ, not ASO. ASO then uses its global
		// credential, or a namespace aso-credential when that Secret exists and
		// targets the cluster subscription. Return before deleting a leftover
		// secret when that namespace credential is incomplete or differs.
		if err := aso.ValidateAzureCLISubscription(ctx, asos.Client, cluster.GetNamespace(), subscriptionID); err != nil {
			return nil, err
		}
		return nil, nil
	}

	newASOSecret.Data[asoconfig.AzureTenantID] = []byte(identity.Spec.TenantID)
	newASOSecret.Data[asoconfig.AzureClientID] = []byte(identity.Spec.ClientID)

	// If the identity type is WorkloadIdentity or UserAssignedMSI, then we don't need to fetch the secret so return early
	if identity.Spec.Type == infrav1.WorkloadIdentity {
		newASOSecret.Data[asoconfig.AuthMode] = []byte(asoconfig.WorkloadIdentityAuthMode)
		return newASOSecret, nil
	}
	if identity.Spec.Type == infrav1.UserAssignedMSI {
		newASOSecret.Data[asoconfig.AuthMode] = []byte(asoconfig.PodIdentityAuthMode)
		return newASOSecret, nil
	}

	// Only a certificate identity uses certPath; for the others, as for the CAPZ credential, it's ignored.
	if identity.Spec.Type == infrav1.ServicePrincipalCertificate && identity.Spec.CertPath != "" {
		// spec.certPath comes from the AzureClusterIdentity. Read it only inside
		// operator-allowed directories so the file cannot be copied into this
		// tenant-readable Secret otherwise.
		certsContent, err := azure.ReadIdentityCertFile(identity.Spec.CertPath)
		if err != nil {
			return nil, errors.Wrap(err, "failed to read certificate file")
		}

		newASOSecret.Data[asoconfig.AzureClientCertificate] = certsContent
		newASOSecret.Data[asoconfig.AzureClientCertificatePassword] = []byte{}
	} else if identityUsesClientSecret(identity.Spec.Type) {
		// Authorize the reference before reading the identity Secret.
		secretNamespace, err := identity.ClientSecretNamespace()
		if err != nil {
			return nil, err
		}
		key := types.NamespacedName{
			Namespace: secretNamespace,
			Name:      identity.Spec.ClientSecret.Name,
		}
		identitySecret := &corev1.Secret{}
		err = asos.Get(ctx, key, identitySecret)
		if err != nil {
			err = errors.Wrap(err, "failed to fetch AzureClusterIdentity secret")
			if !apierrors.IsNotFound(err) {
				err = undecided(err)
			}
			return nil, err
		}

		switch identity.Spec.Type {
		case infrav1.ServicePrincipal, infrav1.ManualServicePrincipal:
			newASOSecret.Data[asoconfig.AzureClientSecret] = identitySecret.Data[scope.AzureSecretKey]
		case infrav1.ServicePrincipalCertificate:
			// Read the same keys as the CAPZ credential, so either Secret layout
			// works for both.
			cert, password := scope.ClientCertificateFromSecret(identitySecret)
			if password == nil {
				password = []byte{}
			}
			newASOSecret.Data[asoconfig.AzureClientCertificate] = cert
			newASOSecret.Data[asoconfig.AzureClientCertificatePassword] = password
		}
	}
	if err := validateASOSecretCredential(identity.Spec.Type, newASOSecret.Data); err != nil {
		return nil, err
	}
	return newASOSecret, nil
}

// identityUsesClientSecret reports whether a secret for an identity of the
// given type is built from the Secret referenced by spec.clientSecret.
func identityUsesClientSecret(identityType infrav1.IdentityType) bool {
	switch identityType {
	case infrav1.ServicePrincipal, infrav1.ManualServicePrincipal, infrav1.ServicePrincipalCertificate:
		return true
	default:
		return false
	}
}

// validateASOSecretCredential checks the credential CAPZ is about to copy into an ASO Secret, from the
// same bytes that will be written, so a misconfigured identity fails instead of publishing something
// else: a service principal needs a non-empty client secret, and a certificate identity needs a
// certificate with the matching private key. That key must be RSA, because the Azure SDK's certificate
// credential (MSAL), which ASO uses, accepts nothing else.
func validateASOSecretCredential(identityType infrav1.IdentityType, data map[string][]byte) error {
	switch identityType {
	case infrav1.ServicePrincipal, infrav1.ManualServicePrincipal:
		if len(data[asoconfig.AzureClientSecret]) == 0 {
			return errors.New("AzureClusterIdentity secret has no clientSecret")
		}
	case infrav1.ServicePrincipalCertificate:
		certs, key, err := azidentity.ParseCertificates(data[asoconfig.AzureClientCertificate], data[asoconfig.AzureClientCertificatePassword])
		if err != nil {
			return errors.Wrap(err, "AzureClusterIdentity certificate isn't a valid certificate and private key")
		}
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return errors.New("AzureClusterIdentity certificate's private key must be an RSA key")
		}
		matches := slices.ContainsFunc(certs, func(cert *x509.Certificate) bool {
			pub, ok := cert.PublicKey.(*rsa.PublicKey)
			return ok && pub.Equal(&rsaKey.PublicKey)
		})
		if !matches {
			return errors.New("AzureClusterIdentity certificate doesn't match its private key")
		}
	}
	return nil
}

// asoSecretRevocationReconciler revokes a single CAPZ-owned ASO credential Secret whose issuing identity
// was deleted, replaced, or no longer allows the Secret's namespace, or whose owner's current identity
// can't be used. It doesn't apply the watch filter or look at the owner's current Cluster, so a credential
// is revoked wherever it ended up. Before it deletes anything it confirms, as the writer does, that the
// Secret's controlling owner exists and is the one CAPZ issued it for; deleting with preconditions makes
// it safe for several CAPZ instances to do this at once.
type asoSecretRevocationReconciler struct {
	*ASOSecretReconciler
}

// ownerState says whether an ASO credential Secret's controlling owner was confirmed.
type ownerState int

const (
	// ownerVerified means the owner exists and the Secret passes the writer's ownership test for it.
	ownerVerified ownerState = iota
	// ownerMissing means the owner doesn't exist; garbage collection removes the Secret.
	ownerMissing
	// ownerMismatch means an object with the owner's name exists, but the Secret isn't CAPZ's for it.
	ownerMismatch
)

// Reconcile revokes the requested ASO credential Secret if it may no longer be used.
func (r *asoSecretRevocationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, r.Timeouts.DefaultedLoopTimeout())
	defer cancel()

	ctx, log, done := tele.StartSpanWithLogger(ctx, "controllers.ASOSecretRevocation.Reconcile",
		tele.KVP("namespace", req.Namespace),
		tele.KVP("name", req.Name),
	)
	defer done()

	secret := &corev1.Secret{}
	if err := r.reader().Get(ctx, req.NamespacedName, secret); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !isCAPZASOSecretObject(secret) || secret.DeletionTimestamp != nil {
		return reconcile.Result{}, nil
	}

	owner, state, err := r.verifiedOwner(ctx, secret)
	if err != nil {
		return reconcile.Result{}, err
	}
	legacy := secret.Annotations[asoSecretIdentityAnnotation] == ""

	var errs []error
	var cause error
	switch {
	case legacy && state == ownerVerified:
		// A definitive denial by the owner's current identity withdraws it. Otherwise it depends on which
		// owner reconcile can rewrite it: the one here does that itself (and is also triggered by this
		// Secret's events), and with no Cluster none can. Another watch-filter shard may still run an
		// earlier CAPZ version that keeps writing legacy Secrets, so one it owns is kept only while it holds
		// exactly the credential the owner's current identity issues, and withdrawn otherwise. A failure
		// to evaluate one reason doesn't mask the other.
		identityCause, identityErr := r.identityRevocation(ctx, asoSecretOwnerIdentityRef(owner), secret.Namespace)
		reconciler, cluster, reconcileErr := r.ownerReconciler(ctx, owner)
		errs = append(errs, identityErr, reconcileErr)
		switch {
		case identityCause != nil:
			cause = identityCause
		case reconcileErr != nil || reconciler == ownerReconciledHere:
			// Retried, or left to the owner reconcile here, which rewrites or withdraws it.
		case reconciler == ownerNotReconciled:
			cause = errors.Wrapf(errASOSecretIssuerUnknown, "%s can't be reissued: its owner has no Cluster", secret.Name)
		case identityErr == nil:
			var mismatchErr error
			cause, mismatchErr = r.legacyCredentialMismatch(ctx, owner, cluster, secret)
			errs = append(errs, mismatchErr)
		}
	case legacy:
		cause = errors.Wrapf(errASOSecretIssuerUnknown, "%s has no verified owner", secret.Name)
	default:
		if cause, err = r.issuerRevocation(ctx, secret); err != nil {
			errs = append(errs, err)
		}
		// A definitive denial by the owner's current identity is reason enough on its own.
		if cause == nil && state == ownerVerified {
			if cause, err = r.identityRevocation(ctx, asoSecretOwnerIdentityRef(owner), secret.Namespace); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if cause == nil {
		return reconcile.Result{}, joinErrors(errs...)
	}

	switch state {
	case ownerVerified:
		log.Info("revoking ASO credential secret", "reason", cause.Error())
		errs = append(errs, r.revoke(ctx, owner, secret, cause))
	case ownerMismatch:
		r.recordRevocation(secret, secret.Name, cause, revocationUnverified)
	case ownerMissing:
		log.V(2).Info("ASO credential secret has no owner; garbage collection removes it", "reason", cause.Error())
	}
	return reconcile.Result{}, joinErrors(errs...)
}

// verifiedOwner fetches secret's controlling owner from the API server and checks the Secret against it
// with the same ownership test the writer uses.
func (r *asoSecretRevocationReconciler) verifiedOwner(ctx context.Context, secret *corev1.Secret) (client.Object, ownerState, error) {
	ref := metav1.GetControllerOf(secret)
	var owner client.Object = &infrav1.AzureCluster{}
	if ref.Kind == infrav1.AzureManagedControlPlaneKind {
		owner = &infrav1.AzureManagedControlPlane{}
	}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: secret.Namespace, Name: ref.Name}, owner); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ownerMissing, nil
		}
		return nil, ownerMissing, errors.Wrap(err, "failed to get ASO secret owner")
	}
	ownerRef, err := asoSecretOwnerRef(owner, r.Scheme())
	if err != nil {
		return nil, ownerMissing, err
	}
	clusterName := strings.TrimSuffix(secret.Name, asoSecretSuffix)
	if !isCAPZOwnedASOSecret(secret, clusterName, ownerRef) {
		return owner, ownerMismatch, nil
	}
	return owner, ownerVerified, nil
}

// ownerReconcile says which CAPZ instance's owner reconcile can reissue an owner's ASO credential Secret.
type ownerReconcile int

const (
	// ownerNotReconciled means the owner has no Cluster, so no owner reconcile reissues the Secret.
	ownerNotReconciled ownerReconcile = iota
	// ownerReconciledHere means the owner is in this instance's watch-filter shard.
	ownerReconciledHere
	// ownerReconciledElsewhere means another watch-filter shard reconciles the owner. During a rolling
	// upgrade, that shard may still run a CAPZ version that writes Secrets without a recorded issuer.
	ownerReconciledElsewhere
)

// ownerReconciler reports which owner reconcile can reissue owner's ASO credential Secret, and returns
// the owner's Cluster if it has one. The Cluster is looked up on the API server, so a cache miss isn't
// mistaken for its absence.
func (r *asoSecretRevocationReconciler) ownerReconciler(ctx context.Context, owner client.Object) (ownerReconcile, *clusterv1.Cluster, error) {
	var ownerMeta metav1.ObjectMeta
	switch o := owner.(type) {
	case *infrav1.AzureCluster:
		ownerMeta = o.ObjectMeta
	case *infrav1.AzureManagedControlPlane:
		ownerMeta = o.ObjectMeta
	}
	cluster, err := r.getOwnerCluster(ctx, ownerMeta)
	if apierrors.IsNotFound(err) {
		return ownerNotReconciled, nil, nil
	}
	if err != nil {
		return ownerNotReconciled, nil, err
	}
	if cluster == nil {
		return ownerNotReconciled, nil, nil
	}
	if r.WatchFilterValue != "" && !capilabels.HasWatchLabel(owner, r.WatchFilterValue) {
		return ownerReconciledElsewhere, cluster, nil
	}
	return ownerReconciledHere, cluster, nil
}

// legacyCredentialMismatch returns why secret, which has no recorded issuer, can't be kept, or nil when it
// holds exactly the credential that owner's current identity, which allows the namespace, issues for
// cluster. Then the Secret is as trustworthy as one CAPZ would issue and stamp now. The subscription ID
// isn't a credential, and shards may resolve it from different AZURE_SUBSCRIPTION_ID values, so it isn't
// compared. It returns an error, and no cause, when that credential can't be determined for now, for
// example because reading the cluster's Namespace failed.
func (r *asoSecretRevocationReconciler) legacyCredentialMismatch(ctx context.Context, owner client.Object, cluster *clusterv1.Cluster, secret *corev1.Secret) (cause error, err error) {
	subscriptionID, _ := asoSecretSubscriptionID(owner)
	expected, err := r.createSecretFromClusterIdentity(ctx, asoSecretOwnerIdentityRef(owner), cluster, subscriptionID)
	if errors.Is(err, errASOCredentialUndecided) {
		return nil, err
	}
	if err != nil {
		return errors.Wrapf(errASOSecretIssuerUnknown, "%s couldn't be compared with the credential of the current AzureClusterIdentity: %v", secret.Name, err), nil
	}
	if expected == nil || !sameASOCredential(expected.Data, secret.Data) {
		return errors.Wrapf(errASOSecretIssuerUnknown, "%s doesn't hold the credential of the current AzureClusterIdentity", secret.Name), nil
	}
	return nil, nil
}

// sameASOCredential reports whether two ASO credential Secrets hold the same credential: the same data,
// apart from the subscription ID.
func sameASOCredential(a, b map[string][]byte) bool {
	credentialKeys := func(m map[string][]byte) int {
		n := len(m)
		if _, ok := m[asoconfig.AzureSubscriptionID]; ok {
			n--
		}
		return n
	}
	if credentialKeys(a) != credentialKeys(b) {
		return false
	}
	for k, v := range a {
		if k == asoconfig.AzureSubscriptionID {
			continue
		}
		w, ok := b[k]
		if !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

// asoSecretOwnerIdentityRef returns the identityRef of an AzureCluster or AzureManagedControlPlane.
func asoSecretOwnerIdentityRef(owner client.Object) *corev1.ObjectReference {
	switch o := owner.(type) {
	case *infrav1.AzureCluster:
		return o.Spec.IdentityRef
	case *infrav1.AzureManagedControlPlane:
		return o.Spec.IdentityRef
	default:
		return nil
	}
}

// azureClusterIdentityToIssuedASOSecrets maps an AzureClusterIdentity to the ASO credential Secrets it
// issued, and to every ASO credential Secret that doesn't record its issuer, since any of those may hold
// its credential. Each is checked against its owner's current identity. Without this, a Secret written
// before upgrading whose owner another watch-filter shard reconciles would only be checked at the next
// resync. There are no such Secrets left once every shard has rewritten its own.
func (asos *ASOSecretReconciler) azureClusterIdentityToIssuedASOSecrets(ctx context.Context, o client.Object) []reconcile.Request {
	if asos.secretCache == nil {
		return nil
	}
	identityKey := o.GetNamespace() + "/" + o.GetName()
	var requests []reconcile.Request
	for _, key := range []string{identityKey, asoSecretNoIssuer} {
		secrets := &corev1.SecretList{}
		if err := asos.secretCache.List(ctx, secrets, client.MatchingFields{asoSecretIdentityIndex: key}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "failed to list ASO secrets for AzureClusterIdentity", "identity", identityKey, "index", key)
			continue
		}
		requests = append(requests, asoSecretRequests(secrets)...)
	}
	return requests
}

// namespaceToIssuedASOSecrets maps a Namespace to the ASO credential Secrets in it, so that a label change
// re-evaluates allowedNamespaces selectors for each issued credential.
func (asos *ASOSecretReconciler) namespaceToIssuedASOSecrets(ctx context.Context, o client.Object) []reconcile.Request {
	if asos.secretCache == nil {
		return nil
	}
	secrets := &corev1.SecretList{}
	if err := asos.secretCache.List(ctx, secrets, client.InNamespace(o.GetName())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ASO secrets for Namespace", "namespace", o.GetName())
		return nil
	}
	return asoSecretRequests(secrets)
}

func asoSecretRequests(secrets *corev1.SecretList) []reconcile.Request {
	var requests []reconcile.Request
	for i := range secrets.Items {
		if isCAPZASOSecretObject(&secrets.Items[i]) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&secrets.Items[i])})
		}
	}
	return requests
}
