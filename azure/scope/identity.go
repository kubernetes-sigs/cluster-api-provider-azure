/*
Copyright 2020 The Kubernetes Authors.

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
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/tracing/azotel"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

// AzureSecretKey is the value for they client secret key.
const AzureSecretKey = "clientSecret"

const (
	// AzureCertificateKey is the identity Secret key holding a ServicePrincipalCertificate
	// certificate (PEM or PKCS#12). ASO reads the same key.
	AzureCertificateKey = "certificate"
	// AzureCertificatePasswordKey is the identity Secret key holding the password of the
	// certificate in AzureCertificateKey, if any.
	AzureCertificatePasswordKey = "password"
)

// CredentialsProvider defines the behavior for azure identity based credential providers.
type CredentialsProvider interface {
	GetClientID() string
	GetClientSecret(ctx context.Context) (string, error)
	GetTenantID() string
	GetTokenCredential(ctx context.Context, resourceManagerEndpoint, activeDirectoryEndpoint, tokenAudience, subscriptionID string) (azcore.TokenCredential, error)
	Type() infrav1.IdentityType
}

// AzureCredentialsProvider represents a credential provider with azure cluster identity.
type AzureCredentialsProvider struct {
	Client   client.Client
	Identity *infrav1.AzureClusterIdentity

	cache azure.CredentialCache
}

// ErrNamespaceNotAllowedByIdentity is matched, with errors.Is, by the error returned when an
// AzureClusterIdentity's allowedNamespaces doesn't allow the namespace of the object requesting
// credentials, whether through its list or its selector. That error is created by
// NewNamespaceNotAllowedError and names the identity and the namespace.
var ErrNamespaceNotAllowedByIdentity = errors.New("AzureClusterIdentity allowedNamespaces doesn't allow the cluster's namespace")

// namespaceNotAllowedError reports that an AzureClusterIdentity doesn't allow a namespace.
type namespaceNotAllowedError struct {
	identity  client.ObjectKey
	namespace string
}

// NewNamespaceNotAllowedError returns an error, matched by ErrNamespaceNotAllowedByIdentity, saying that
// identity's allowedNamespaces doesn't allow namespace.
func NewNamespaceNotAllowedError(identity *infrav1.AzureClusterIdentity, namespace string) error {
	return errors.WithStack(namespaceNotAllowedError{identity: client.ObjectKeyFromObject(identity), namespace: namespace})
}

func (e namespaceNotAllowedError) Error() string {
	return fmt.Sprintf("AzureClusterIdentity %q/%q allowedNamespaces doesn't allow namespace %q", e.identity.Namespace, e.identity.Name, e.namespace)
}

// Is reports whether target is ErrNamespaceNotAllowedByIdentity.
func (e namespaceNotAllowedError) Is(target error) bool {
	return target == ErrNamespaceNotAllowedByIdentity
}

// ErrAzureClusterIdentityNotFound is matched, with errors.Is, by the error GetAllowedClusterIdentity
// returns when the referenced AzureClusterIdentity doesn't exist. That error also satisfies
// apierrors.IsNotFound.
var ErrAzureClusterIdentityNotFound = errors.New("AzureClusterIdentity not found")

// identityNotFoundError wraps the NotFound error for a missing AzureClusterIdentity.
type identityNotFoundError struct{ error }

// Is reports whether target is ErrAzureClusterIdentityNotFound.
func (e identityNotFoundError) Is(target error) bool {
	return target == ErrAzureClusterIdentityNotFound //nolint:errorlint // comparing against the sentinel itself
}

// Unwrap returns the NotFound error.
func (e identityNotFoundError) Unwrap() error {
	return e.error
}

// GetAllowedClusterIdentity fetches the AzureClusterIdentity referenced by identityRef and verifies that
// its allowedNamespaces permits clusterNamespace. If identityRef has no namespace, the identity is looked
// up in clusterNamespace. The check applies to every identity type and must run before any credential
// material (a referenced Secret, certificate, token or controller login) is read or used on behalf of the
// cluster. A denial wraps ErrNamespaceNotAllowedByIdentity; any other error (for example a failure to
// fetch the identity or to list namespaces) means that no decision could be made.
// Callers that delete something based on the result should pass an uncached reader.
func GetAllowedClusterIdentity(ctx context.Context, kubeClient client.Reader, identityRef *corev1.ObjectReference, clusterNamespace string) (*infrav1.AzureClusterIdentity, error) {
	if identityRef == nil {
		return nil, errors.New("failed to generate new AzureClusterCredentialsProvider from empty identityName")
	}

	// if the namespace isn't specified then assume it's in the same namespace as the AzureCluster
	namespace := identityRef.Namespace
	if namespace == "" {
		namespace = clusterNamespace
	}
	identity := &infrav1.AzureClusterIdentity{}
	key := client.ObjectKey{Name: identityRef.Name, Namespace: namespace}
	if err := kubeClient.Get(ctx, key, identity); err != nil {
		// Wrap rather than format the error, so callers can tell a NotFound from other failures.
		err = errors.Wrapf(err, "failed to retrieve AzureClusterIdentity external object %q/%q", key.Namespace, key.Name)
		if apierrors.IsNotFound(err) {
			return nil, identityNotFoundError{err}
		}
		return nil, err
	}

	allowed, err := isClusterNamespaceAllowed(ctx, kubeClient, identity.Spec.AllowedNamespaces, clusterNamespace)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to evaluate allowedNamespaces of AzureClusterIdentity %q/%q", key.Namespace, key.Name)
	}
	if !allowed {
		return nil, NewNamespaceNotAllowedError(identity, clusterNamespace)
	}
	return identity, nil
}

// NewAzureCredentialsProvider creates a new AzureClusterCredentialsProvider from the supplied inputs.
// defaultNamespace is the namespace of the cluster object requesting credentials. The identity's
// allowedNamespaces policy is enforced against it for every identity type, so no reconciler (cluster,
// machine, machine pool, managed control plane or ASO secret) can obtain credentials for an identity
// that does not allow the cluster's namespace.
func NewAzureCredentialsProvider(ctx context.Context, cache azure.CredentialCache, kubeClient client.Client, identityRef *corev1.ObjectReference, defaultNamespace string) (*AzureCredentialsProvider, error) {
	identity, err := GetAllowedClusterIdentity(ctx, kubeClient, identityRef, defaultNamespace)
	if err != nil {
		return nil, err
	}

	return &AzureCredentialsProvider{
		Client:   kubeClient,
		Identity: identity,
		cache:    cache,
	}, nil
}

// GetTokenCredential returns an Azure TokenCredential based on the provided azure identity.
func (p *AzureCredentialsProvider) GetTokenCredential(ctx context.Context, resourceManagerEndpoint, activeDirectoryEndpoint, tokenAudience, subscriptionID string) (azcore.TokenCredential, error) {
	ctx, log, done := tele.StartSpanWithLogger(ctx, "azure.scope.AzureCredentialsProvider.GetTokenCredential")
	defer done()

	var authErr error
	var cred azcore.TokenCredential

	tracingProvider := azotel.NewTracingProvider(otel.GetTracerProvider(), nil)

	// Every credential type must target the resolved Azure environment (ARM
	// endpoint, token audience, and AAD authority). Instance discovery is disabled
	// for authority hosts outside the known public endpoints, including those
	// discovered for USSec (IL6) and Azure Stack Hub, because the public
	// login.microsoftonline.com metadata endpoint may be unreachable.
	clientOpts := azcore.ClientOptions{
		TracingProvider: tracingProvider,
		Cloud: cloud.Configuration{
			ActiveDirectoryAuthorityHost: activeDirectoryEndpoint,
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {
					Audience: tokenAudience,
					Endpoint: resourceManagerEndpoint,
				},
			},
		},
	}
	disableInstanceDiscovery := azure.ShouldDisableInstanceDiscovery(activeDirectoryEndpoint)

	switch p.Identity.Spec.Type {
	case infrav1.WorkloadIdentity:
		cred, authErr = p.cache.GetOrStoreWorkloadIdentity(&azidentity.WorkloadIdentityCredentialOptions{
			ClientOptions:            clientOpts,
			DisableInstanceDiscovery: disableInstanceDiscovery,
			TenantID:                 p.Identity.Spec.TenantID,
			ClientID:                 p.Identity.Spec.ClientID,
			TokenFilePath:            GetProjectedTokenPath(),
		})

	case infrav1.ManualServicePrincipal:
		log.Info("Identity type ManualServicePrincipal is deprecated and will be removed in a future release. See https://capz.sigs.k8s.io/topics/identities to find a supported identity type.")
		fallthrough
	case infrav1.ServicePrincipal:
		clientSecret, err := p.GetClientSecret(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get client secret")
		}
		options := azidentity.ClientSecretCredentialOptions{
			ClientOptions:            clientOpts,
			DisableInstanceDiscovery: disableInstanceDiscovery,
		}
		cred, authErr = p.cache.GetOrStoreClientSecret(p.GetTenantID(), p.Identity.Spec.ClientID, clientSecret, &options)

	case infrav1.ServicePrincipalCertificate:
		var certsContent, certPassword []byte
		if p.Identity.Spec.CertPath != "" {
			// spec.certPath comes from the AzureClusterIdentity, so it is only
			// honored inside operator-allowed directories.
			var err error
			certsContent, err = azure.ReadIdentityCertFile(p.Identity.Spec.CertPath)
			if err != nil {
				return nil, errors.Wrap(err, "failed to read certificate file")
			}
		} else {
			secret, err := p.getIdentitySecret(ctx)
			if err != nil {
				return nil, errors.Wrap(err, "failed to get client secret")
			}
			if legacy := secret.Data[AzureSecretKey]; len(legacy) > 0 {
				// Keep reading a certificate stored under clientSecret first, as
				// before, so existing Secrets that also carry other keys behave
				// the same.
				certsContent = legacy
			} else {
				certsContent, certPassword = ClientCertificateFromSecret(secret)
			}
		}
		cred, authErr = p.cache.GetOrStoreClientCert(p.GetTenantID(), p.Identity.Spec.ClientID, certsContent, certPassword, &azidentity.ClientCertificateCredentialOptions{
			ClientOptions:            clientOpts,
			DisableInstanceDiscovery: disableInstanceDiscovery,
		})

	case infrav1.UserAssignedMSI:
		options := azidentity.ManagedIdentityCredentialOptions{
			ClientOptions: azcore.ClientOptions{
				TracingProvider: tracingProvider,
			},
			ID: azidentity.ClientID(p.Identity.Spec.ClientID),
		}
		cred, authErr = p.cache.GetOrStoreManagedIdentity(&options)

	case infrav1.AzureCLI:
		cred, authErr = p.cache.GetOrStoreAzureCLI(azureCLICredentialOptions(subscriptionID, p.Identity.Spec.TenantID))

	case infrav1.UserAssignedIdentityCredential:
		// spec.userAssignedIdentityCredentialsPath comes from the
		// AzureClusterIdentity, so it is only honored inside operator-allowed
		// directories. Check before the cache so a credential cached for an
		// allowed path is never returned for a path that is not allowed; the
		// cache reads the file itself through the same allowlist.
		if err := azure.ValidateIdentityCredentialsPath(p.Identity.Spec.UserAssignedIdentityCredentialsPath); err != nil {
			return nil, errors.Wrap(err, "failed to read managed identity credentials file")
		}
		cloudType, err := parseCloudType(p.Identity.Spec.UserAssignedIdentityCredentialsCloudType)
		if err != nil {
			return nil, errors.Wrap(err, "failed to parse cloud type")
		}
		clientOptions := azcore.ClientOptions{
			TracingProvider: tracingProvider,
			Cloud:           cloudType,
		}
		// The cached credential outlives this reconcile, so it does not get ctx.
		// It reloads the file itself when it is rotated and starts no goroutine.
		cred, authErr = p.cache.GetOrStoreUserAssignedManagedIdentityCredentials(context.Background(), p.Identity.Spec.UserAssignedIdentityCredentialsPath, clientOptions, &log)

	default:
		return nil, errors.Errorf("identity type %s not supported", p.Identity.Spec.Type)
	}

	if authErr != nil {
		// Wrap, so callers can match errors such as
		// azure.ErrCredentialsPathNotAllowed from the credential cache.
		return nil, errors.Wrap(authErr, "failed to create credential")
	}

	return cred, nil
}

// credentialsSource returns the cleaned managed identity credentials file path
// for a UserAssignedIdentityCredential identity, which decides the identity it
// authenticates as, and "" for every other type. Clients cached by
// AzureClients.HashKey must not be shared between two such files.
func (p *AzureCredentialsProvider) credentialsSource() string {
	if p.Identity.Spec.Type != infrav1.UserAssignedIdentityCredential || p.Identity.Spec.UserAssignedIdentityCredentialsPath == "" {
		return ""
	}
	return filepath.Clean(p.Identity.Spec.UserAssignedIdentityCredentialsPath)
}

// GetClientID returns the Client ID associated with the AzureCredentialsProvider's Identity.
func (p *AzureCredentialsProvider) GetClientID() string {
	return p.Identity.Spec.ClientID
}

// GetClientSecret returns the Client Secret associated with the AzureCredentialsProvider's Identity.
// NOTE: this only works if the Identity references a Service Principal Client Secret.
// If using another type of credentials, such a Certificate, we return an empty string.
func (p *AzureCredentialsProvider) GetClientSecret(ctx context.Context) (string, error) {
	if p.hasClientSecret() {
		secret, err := p.getIdentitySecret(ctx)
		if err != nil {
			return "", err
		}
		return string(secret.Data[AzureSecretKey]), nil
	}
	return "", nil
}

// getIdentitySecret fetches the Secret referenced by spec.clientSecret.
// Every read of that Secret goes through here, so the namespace check below
// covers all identity types that use it.
func (p *AzureCredentialsProvider) getIdentitySecret(ctx context.Context) (*corev1.Secret, error) {
	// Authorize the reference before reading the Secret: it must be in the
	// identity's own namespace.
	namespace, err := p.Identity.ClientSecretNamespace()
	if err != nil {
		return nil, err
	}
	key := types.NamespacedName{
		Namespace: namespace,
		Name:      p.Identity.Spec.ClientSecret.Name,
	}
	secret := &corev1.Secret{}

	if err := p.Client.Get(ctx, key, secret); err != nil {
		return nil, errors.Wrap(err, "Unable to fetch ClientSecret")
	}
	return secret, nil
}

// ClientCertificateFromSecret returns the certificate and its password from a
// ServicePrincipalCertificate identity Secret, as ASO reads it: the certificate
// and password keys, or, when there is no certificate key, a certificate
// stored under clientSecret with no password.
func ClientCertificateFromSecret(secret *corev1.Secret) (cert, password []byte) {
	if cert := secret.Data[AzureCertificateKey]; len(cert) > 0 {
		if password := secret.Data[AzureCertificatePasswordKey]; len(password) > 0 {
			return cert, password
		}
		return cert, nil
	}
	return secret.Data[AzureSecretKey], nil
}

// GetTenantID returns the Tenant ID associated with the AzureCredentialsProvider's Identity.
func (p *AzureCredentialsProvider) GetTenantID() string {
	return p.Identity.Spec.TenantID
}

// Type returns the auth mechanism used.
func (p *AzureCredentialsProvider) Type() infrav1.IdentityType {
	return p.Identity.Spec.Type
}

// hasClientSecret returns true if the identity has a Service Principal Client Secret.
// This does not include managed identities.
func (p *AzureCredentialsProvider) hasClientSecret() bool {
	switch p.Identity.Spec.Type {
	case infrav1.ServicePrincipal, infrav1.ManualServicePrincipal:
		return true
	case infrav1.ServicePrincipalCertificate:
		return p.Identity.Spec.CertPath == ""
	default:
		return false
	}
}

// IsClusterNamespaceAllowed indicates if the cluster namespace is allowed.
// It fails closed: if the decision cannot be made (for example the namespace list fails), it returns false.
func IsClusterNamespaceAllowed(ctx context.Context, k8sClient client.Client, allowedNamespaces *infrav1.AllowedNamespaces, namespace string) bool {
	allowed, err := isClusterNamespaceAllowed(ctx, k8sClient, allowedNamespaces, namespace)
	return err == nil && allowed
}

// isClusterNamespaceAllowed indicates if the cluster namespace is allowed. It returns an error only when
// the decision could not be made, so callers can tell a denial apart from a transient failure.
func isClusterNamespaceAllowed(ctx context.Context, k8sClient client.Reader, allowedNamespaces *infrav1.AllowedNamespaces, namespace string) (bool, error) {
	if allowedNamespaces == nil {
		return false, nil
	}

	// empty value matches with all namespaces
	if reflect.DeepEqual(*allowedNamespaces, infrav1.AllowedNamespaces{}) {
		return true, nil
	}

	if slices.Contains(allowedNamespaces.NamespaceList, namespace) {
		return true, nil
	}

	// If a Selector has a nil or empty selector, it should match nothing.
	if allowedNamespaces.Selector == nil {
		return false, nil
	}

	// Check if clusterNamespace's labels match the identity's allowedNamespaces selector.
	selector, err := metav1.LabelSelectorAsSelector(allowedNamespaces.Selector)
	if err != nil {
		// An invalid selector is a configuration error that cannot match anything: deny, don't retry.
		return false, nil //nolint:nilerr // a deterministic denial, not a failure to decide
	}

	if selector.Empty() {
		return false, nil
	}

	// Read only the cluster's Namespace and match its labels here, rather than listing every Namespace the
	// selector matches: callers that need a fresh answer read it from the API server on every reconcile.
	ns := &corev1.Namespace{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "failed to get namespace")
	}
	return selector.Matches(labels.Set(ns.Labels)), nil
}

// azureCLICredentialOptions sets Subscription or TenantID, never both.
// az account get-access-token rejects --tenant and --subscription together.
func azureCLICredentialOptions(subscriptionID, tenantID string) *azidentity.AzureCLICredentialOptions {
	switch {
	case subscriptionID != "":
		return &azidentity.AzureCLICredentialOptions{Subscription: subscriptionID}
	case tenantID != "":
		return &azidentity.AzureCLICredentialOptions{TenantID: tenantID}
	default:
		return &azidentity.AzureCLICredentialOptions{}
	}
}

func parseCloudType(cloudType string) (cloud.Configuration, error) {
	cloudType = strings.ToUpper(cloudType)
	switch cloudType {
	case "PUBLIC":
		return cloud.AzurePublic, nil
	case "CHINA":
		return cloud.AzureChina, nil
	case "USGOVERNMENT":
		return cloud.AzureGovernment, nil
	case "USSEC": //nolint:goconst
		env, err := loadCloudEnvironmentFromFile(azure.USSecCloudName)
		if err != nil {
			return cloud.Configuration{}, errors.Wrap(err, "failed to load cloud environment for USSec")
		}
		return cloud.Configuration{
			ActiveDirectoryAuthorityHost: env.ActiveDirectoryEndpoint,
		}, nil
	case "AZURESTACK", "AZURESTACKCLOUD":
		env, err := loadCloudEnvironmentFromFile(azure.AzureStackCloudName)
		if err != nil {
			return cloud.Configuration{}, errors.Wrap(err, "failed to load cloud environment for Azure Stack Hub")
		}
		return cloud.Configuration{
			ActiveDirectoryAuthorityHost: env.ActiveDirectoryEndpoint,
		}, nil
	default:
		return cloud.AzurePublic, nil
	}
}
