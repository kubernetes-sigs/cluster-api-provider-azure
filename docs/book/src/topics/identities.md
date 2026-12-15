# Supported Identity methods

Identities are used on the management cluster and the VMs/clusters/workloads which get provisioned by the management cluster.
Also see relevant [identities use cases](identities-use-cases.md), [Azure Active Directory integration](aad-integration.md), and [Multi-tenancy](multitenancy.md) pages.

## Deprecated Identity Types

<aside class="note warning">
<h1> Warning </h1>
The ability to set credentials using environment variables has been removed. Instead, use <code class="hjls">AzureClusterIdentity</code> as described below.
</aside>

<aside class="note warning">
<h1> Warning </h1>
The identity type <code class="hjls">ManualServicePrincipal</code> has been deprecated because it is now identical to <code class="hjls">ServicePrincipal</code> and therefore redundant. None of the identity types use AAD Pod Identity any longer.
</aside>

For details on the deprecated identity types, [see this page](multitenancy.md#deprecated-identity-types).

## Workload Identity (Recommended)

Follow this [link](./workload-identity.md) for a quick start guide on setting up workload identity.

Once you've set up the management cluster with the workload identity (see link above), the corresponding values should be used to create an `AzureClusterIdentity` resource. Create an `azure-cluster-identity.yaml` file with the following content:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: cluster-identity
spec:
  type: WorkloadIdentity
  tenantID: <your-tenant-id>
  clientID: <your-client-id>
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

## Service Principal

Service Principal identity uses the service principal's `clientSecret` in a Kubernetes Secret. To use this type of identity, set the identity type as `ServicePrincipal` in `AzureClusterIdentity`. For example,

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: ServicePrincipal
  tenantID: <azure-tenant-id>
  clientID: <client-id-of-SP-identity>
  clientSecret: {"name":"<secret-name-for-client-password>","namespace":"default"}
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

Deploy this resource to your cluster:
```bash
kubectl apply -f azure-cluster-identity.yaml
```

### Client Secret namespace

The Secret named by `spec.clientSecret` must be in the same namespace as the `AzureClusterIdentity`. Set `spec.clientSecret.namespace` to the identity's namespace, or leave it empty: CAPZ versions with this rule read an empty namespace as the identity's namespace. Earlier versions do not, so set the namespace explicitly in any manifest that an earlier version might still reconcile.

CAPZ enforces the rule in two places:

- **Admission, for every identity type.** The validating webhook rejects creating an `AzureClusterIdentity` whose `spec.clientSecret.namespace` names another namespace, and rejects updates that change `spec.clientSecret` to such a value. This applies even to types that never read the Secret, such as `WorkloadIdentity` or `UserAssignedMSI`. An update that leaves an existing invalid `spec.clientSecret` unchanged, such as adding a finalizer, is allowed with a warning.
- **Reconciliation, only when CAPZ reads the Secret.** The `ServicePrincipal` and `ManualServicePrincipal` types, and `ServicePrincipalCertificate` without `certPath`, read the Secret for their Azure credentials, and the controllers check the reference before every read. An identity stored before this rule existed fails with `spec.clientSecret.namespace must be empty or match the AzureClusterIdentity namespace`: CAPZ does not write or update the cluster's ASO Secret, and clusters that use the identity cannot reconcile, and cannot finish deletion, until the reference is fixed: CAPZ needs the identity's credentials to delete the cluster's Azure resources, so a deleted cluster keeps its finalizers until then.

Without this rule, anyone allowed to create an `AzureClusterIdentity` could point it at a Secret in a namespace they cannot read, such as the CAPZ controller's namespace, and have CAPZ use those credentials for their cluster.

#### Before upgrading

Find identities whose `spec.clientSecret.namespace` names another namespace:

```bash
kubectl get azureclusteridentities -A -o json | jq -r '.items[] | select((.spec.clientSecret.namespace // "") as $ns | $ns != "" and $ns != .metadata.namespace) | "\(.metadata.namespace)/\(.metadata.name) type=\(.spec.type) certPath=\(.spec.certPath // "") -> \(.spec.clientSecret.namespace)/\(.spec.clientSecret.name)"'
```

Fix each one before upgrading:

- **If CAPZ reads the Secret** (`ServicePrincipal`, `ManualServicePrincipal`, or `ServicePrincipalCertificate` with an empty `certPath`): create the Secret in the identity's namespace, then update `spec.clientSecret` to name it, with `spec.clientSecret.namespace` set explicitly to the identity's namespace. Do not leave the namespace empty yet: the version you are upgrading from cannot read a Secret with an empty namespace, so its clusters would stop reconciling until the upgrade. You can drop the namespace after upgrading.
- **If CAPZ does not read the Secret** (`WorkloadIdentity`, `UserAssignedMSI`, `AzureCLI`, and `ServicePrincipalCertificate` with `certPath` set): remove `spec.clientSecret` from the identity instead of creating a Secret. The reference is unused, but admission still rejects it whenever the identity is created again, for example by `clusterctl move` or a GitOps tool.
- **`UserAssignedIdentityCredential`**: CAPZ versions with this rule don't read the Secret for this type either, so remove `spec.clientSecret`, but only after upgrading. Earlier versions need `spec.clientSecret` to name an existing Secret to write the cluster's ASO Secret, even though they use none of its contents.

If you upgrade first, fix the identities the same way as soon as possible, so the clusters that use them can reconcile and be deleted.

To share one identity across namespaces, keep the identity and its Secret together and use `allowedNamespaces` to choose which cluster namespaces can use it.

Templates that create an `AzureClusterIdentity` together with the cluster, such as the `private-link` flavor, leave `spec.clientSecret.namespace` unset so the reference follows the identity into the namespace `clusterctl generate cluster --target-namespace` puts it in. Create the Secret in that same namespace. These templates rely on the empty-namespace behavior, so use them with a CAPZ version that includes this rule.

A Kubernetes Secret should also be created, in the identity's namespace, to store the client password:

```bash
kubectl create secret generic "${AZURE_CLUSTER_IDENTITY_SECRET_NAME}" --namespace default --from-literal=clientSecret="${AZURE_CLIENT_SECRET}"
```

The resulting Secret should look similar to the following example:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: <secret-name-for-client-password>
type: Opaque
data:
  clientSecret: <client-secret-of-SP-identity>
```

## Service Principal With Certificate

Once a new SP Identity is created in Azure, the corresponding values should be used to create an `AzureClusterIdentity` resource:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: ServicePrincipalCertificate
  tenantID: <azure-tenant-id>
  clientID: <client-id-of-SP-identity>
  clientSecret: {"name":"<secret-name-for-client-password>","namespace":"default"}
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

The Secret holds the certificate and its private key under the `certificate` key, and, for a password-protected PKCS#12 file, the password under the `password` key. CAPZ and Azure Service Operator (ASO) both read these keys.

To use a PKCS#12 (`.pfx`) file with a password, convert the PEM file as follows:

```bash
openssl pkcs12 -export -in fileWithCertAndPrivateKey.pem -out ad-sp-cert.pfx -passout pass:<password> \
  -certpbe PBE-SHA1-3DES -keypbe PBE-SHA1-3DES -macalg sha1
```

The `-certpbe`, `-keypbe` and `-macalg` options are required with OpenSSL 3 and later, whose default PKCS#12 encryption the Azure SDK cannot read.

Create a k8s secret with the certificate and password in the identity's namespace (see [Client Secret namespace](#client-secret-namespace)):

```bash
kubectl create secret generic "${AZURE_CLUSTER_IDENTITY_SECRET_NAME}" --namespace default --from-file=certificate=ad-sp-cert.pfx --from-literal=password=<password>
```

The resulting Secret should look similar to the following example:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: <secret-name-for-client-password>
type: Opaque
data:
  certificate: CERTIFICATE
  password: PASSWORD
```

To use the PEM file directly instead, store it without a password: `--from-file=certificate=fileWithCertAndPrivateKey.pem`. The private key in the PEM file must not be encrypted.

#### Reading the certificate from a file (`certPath`)

Referencing a Secret with `clientSecret`, as shown above, is the recommended way to provide the certificate.

Alternatively, `certPath` can point to a certificate file on the CAPZ controller manager's filesystem. Because anyone who can create or edit an `AzureClusterIdentity` controls `certPath`, CAPZ only reads it from directories that the operator explicitly allows with the `--identity-cert-path-allowed-dirs` controller manager flag. This flag is unset by default, which disables `certPath`:

- With the flag unset, the webhook rejects new identities that set `certPath`, and the controllers refuse to read `certPath` from existing identities.
- `--identity-cert-path-allowed-dirs` takes absolute directory paths without `..`. No listed directory may be inside another one; to allow a directory tree, list only its top directory.
- `certPath` must be an absolute path inside one of the allowed directories, and must not contain `..`.
- Symlinks under an allowed directory must be relative, and must stay inside that directory at every hop, as in a Kubernetes Secret volume. A `certPath` that goes through an absolute symlink, even one pointing to a file inside the directory, or through a symlink that leaves the directory, is rejected as not allowed, whether or not the link's target exists.
- The file must be a regular file of at most 1 MiB, holding the certificate and an unencrypted private key in PEM format, because `certPath` has no password setting.
- An existing identity whose stored `certPath` is not allowed can still be updated (the webhook returns a warning), so that it can be switched to `clientSecret` or moved into an allowed directory.
- When the ASO credential controller finds a `certPath` that is not allowed, it records a `CertPathNotAllowed` warning event and deletes the CAPZ-owned `<cluster-name>-aso-secret` Secret, because that Secret may hold a file copied from that path by an earlier CAPZ version. The Secret is created again once the identity is fixed. While the `Cluster` or its infrastructure object is paused, the event is still recorded but the deletion waits until it is unpaused.
- When an allowed `certPath` cannot be read, for example because the file does not exist yet, the controllers return an error and retry, and the existing ASO Secret is kept.

To use `certPath`, mount the certificate into the controller manager from a source you control, and allow only that directory. For example, patch the `capz-controller-manager` Deployment:

```yaml
spec:
  template:
    spec:
      containers:
      - name: manager
        args:
        # ...keep the existing args...
        - --identity-cert-path-allowed-dirs=/etc/capz/identity-certs
        volumeMounts:
        - name: identity-certs
          mountPath: /etc/capz/identity-certs
          readOnly: true
      volumes:
      - name: identity-certs
        secret:
          secretName: <secret-with-the-certificate>
```

Then refer to the file in the `AzureClusterIdentity`:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: ServicePrincipalCertificate
  tenantID: <azure-tenant-id>
  clientID: <client-id-of-SP-identity>
  certPath: /etc/capz/identity-certs/<file-name>
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

<aside class="note warning">

<h1> Warning </h1>

Only allow directories that contain certificates meant for `AzureClusterIdentity` objects. Never allow a directory that holds other credentials, such as `/var/run/secrets`, because every user who can write an `AzureClusterIdentity` can make CAPZ use any file in an allowed directory and copy it into a Secret in the cluster's namespace.

</aside>

#### Upgrading identities that use `certPath`

CAPZ versions with `--identity-cert-path-allowed-dirs` refuse `certPath` as soon as the controller starts, unless the flag allows it, and the controller will delete the CAPZ-owned ASO Secret of each cluster that uses such an identity. To avoid this, before upgrading, make one of the following changes:

**Move the certificate into a Secret (recommended).** Do this before upgrading:

1. Create a Secret in the identity's namespace (see [Client Secret namespace](#client-secret-namespace)) holding the certificate and its unencrypted private key, in PEM format, under both the `certificate` and `clientSecret` keys:

   ```bash
   kubectl create secret generic "${AZURE_CLUSTER_IDENTITY_SECRET_NAME}" --namespace <identity-namespace> \
     --from-file=certificate=fileWithCertAndPrivateKey.pem \
     --from-file=clientSecret=fileWithCertAndPrivateKey.pem
   ```

   Older CAPZ versions authenticate with the `clientSecret` key but copy the `certificate` key into the ASO Secret, so both are needed until the upgrade is done. Don't switch to a password-protected PKCS#12 file yet: older versions ignore the `password` key when CAPZ itself authenticates.
2. Reference the Secret and remove `certPath` in the same update. `certPath` takes precedence over `clientSecret` while it is set. Set the Secret namespace explicitly to the identity's namespace: older CAPZ versions cannot read a Secret reference with an empty namespace.

   ```bash
   kubectl patch azureclusteridentity <identity-name> -n <identity-namespace> --type=merge \
     -p '{"spec":{"certPath":null,"clientSecret":{"name":"<secret-name>","namespace":"<identity-namespace>"}}}'
   ```

3. Check that the clusters using the identity still reconcile, then upgrade CAPZ.
4. Optionally, remove the `clientSecret` key from the Secret after the upgrade. You must remove it before switching to a password-protected PKCS#12 file, because CAPZ uses a non-empty `clientSecret` key in preference to `certificate` and `password`.

**Keep using `certPath`.** Mount the certificate into a directory that holds only `AzureClusterIdentity` certificates, as shown above, and make `certPath` point into it. Add `--identity-cert-path-allowed-dirs` in the same rollout that updates the controller manager image: older versions don't recognize the flag and exit at startup. Tools that replace the Deployment from the release manifests on upgrade, such as `clusterctl upgrade`, drop a manual patch; until it is applied again, the controllers refuse `certPath` and delete the ASO Secret, which is created again once the patch is back. To avoid that gap, move the certificate into a Secret instead.

## User-Assigned Managed Identity

<aside class="note">

<h1> Note </h1>

This option is only available when the cluster is managed from a Kubernetes cluster running on Azure.

</aside>

#### Prerequisites

1. [Create](https://learn.microsoft.com/azure/active-directory/managed-identities-azure-resources/how-manage-user-assigned-managed-identities?pivots=identity-mi-methods-azp#create-a-user-assigned-managed-identity) a user-assigned managed identity in Azure.
2. [Create a role assignment](https://learn.microsoft.com/en-us/entra/identity/managed-identities-azure-resources/how-to-assign-access-azure-resource?pivots=identity-mi-access-portal#use-azure-rbac-to-assign-a-managed-identity-access-to-another-resource-using-the-azure-portal) to give the identity Contributor access to the Azure subscription where the workload cluster will be created.
3. Configure the identity on the management cluster nodes by adding it to each worker node VM. If using AKS as the management cluster see [these instructions](https://learn.microsoft.com/azure/aks/use-managed-identity).

#### Creating the AzureClusterIdentity

After a user-assigned managed identity is created in Azure and assigned to the management cluster, the corresponding values should be used to create an `AzureClusterIdentity` resource:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: UserAssignedMSI
  tenantID: <azure-tenant-id>
  clientID: <client-id-of-user-assigned-identity>
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

### Assigning VM identities for cloud provider authentication (self-managed)

When using a user-assigned managed identity to create the workload cluster, a VM identity should also be assigned to each control plane machine in the workload cluster for Azure Cloud Provider to use. See [here](../self-managed/vm-identity.md#managed-identities) for more information.

## User-Assigned Identity Credentials

<aside class="note">

<h1> Note </h1>

This option is only available for 1st party Microsoft applications who have access to the msi data-plane.

</aside>

#### General
This authentication type is similar to user assigned managed identity authentication combined with client certificate
authentication. As a 1st party Microsoft application, one has access to pull a user assigned managed identity's backing
certificate information from the MSI data plane. Using this data, a user can authenticate to Azure Cloud.

This identity type authenticates CAPZ only. The ASO credential Secret controller does not support it: for a cluster that uses it, the controller cannot create the `<cluster-name>-aso-secret` Secret, and it returns an error such as `failed to fetch AzureClusterIdentity secret` on every reconcile. Resources that CAPZ manages through Azure Service Operator (ASO) for that cluster get no credentials from CAPZ.

#### Prerequisites
A JSON file with information from the user assigned managed identity. It should be in this format:
```json
        {
            "client_id": "0998...",
            "client_secret": "MIIKUA...",
            "client_secret_url": "https://control...",
            "tenant_id": "93b...",
            "object_id": "ae...",
            "resource_id": "/subscriptions/...",
            "authentication_endpoint": "https://login.microsoftonline.com/",
            "mtls_authentication_endpoint": "https://login.microsoftonline.com/",
            "not_before": "2025-02-07T13:29:00Z",
            "not_after": "2025-05-08T13:29:00Z",
            "renew_after": "2025-03-25T13:29:00Z",
            "cannot_renew_after": "2025-08-06T13:29:00Z"
        }
```

Note, the client secret should be a base64 encoded certificate.

The steps to get this information from the MSI data plane are as follows:
1. Make an unauthenticated GET or POST (no Authorization request headers) on the x-ms-identity-url received from ARM to get the token authority and, on older api versions, resource.
2. Get an Access Token from Azure AD using your Resource Provider applicationId and Certificate. The applicationId should match the one you added to your manifest. The response should give you an access token.
3. Perform a GET or POST to MSI on the same URL from earlier to get the Credentials using this bearer token.

#### Creating the AzureClusterIdentity

The corresponding values should be used to create an `AzureClusterIdentity` resource:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: UserAssignedIdentityCredential
  tenantID: <azure-tenant-id>
  clientID: <client-id-of-user-assigned-identity>
  userAssignedIdentityCredentialsPath: /etc/capz/identity-credentials/<file-name>
  userAssignedIdentityCredentialsCloudType: "public"
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

#### Allowing the credentials file (`userAssignedIdentityCredentialsPath`)

`userAssignedIdentityCredentialsPath` points to a file on the CAPZ controller manager's filesystem. Because anyone who can create or edit an `AzureClusterIdentity` controls this path, CAPZ only reads it from directories that the operator explicitly allows with the `--identity-credentials-path-allowed-dirs` controller manager flag. This flag is unset by default, which disables the `UserAssignedIdentityCredential` type:

- With the flag unset, the webhook rejects new `UserAssignedIdentityCredential` identities, and the controllers refuse to authenticate with existing ones.
- The flag follows the same rules as `--identity-cert-path-allowed-dirs` (see [Reading the certificate from a file](#reading-the-certificate-from-a-file-certpath)): absolute directories without `..`, none inside another. In addition, no directory may be the same as, inside, or contain a directory allowed by `--identity-cert-path-allowed-dirs`; the controller manager exits at startup otherwise. Keep credentials files and `certPath` certificates in separate directories.
- `userAssignedIdentityCredentialsPath` must be an absolute path inside one of the allowed directories, and must not contain `..`. Symlinks under an allowed directory must be relative and stay inside it, as in a Kubernetes Secret volume. The file must be a regular file of at most 1 MiB.
- CAPZ reads the file through the same checks every time it loads it, including when it reloads a rotated file. It reads the file again at most every 5 minutes, when a token is requested. It switches to the new file once its `not_before` is newer than that of the file in use and has arrived, so a file rotated ahead of time does not replace a credential that is still valid. When such a file is waiting, CAPZ reads it again as soon as its `not_before` arrives, rather than up to 5 minutes later. The file must have a valid `not_before`. If a reload fails, CAPZ keeps using the credential it loaded before.
- An existing identity whose stored path is not allowed can still be updated (the webhook returns a warning), so that its path can be moved into an allowed directory. The identity type cannot be changed; to use another type, create a new `AzureClusterIdentity`.

To use this identity type, mount the credentials file into the controller manager from a source you control, and allow only that directory. For example, patch the `capz-controller-manager` Deployment:

```yaml
spec:
  template:
    spec:
      containers:
      - name: manager
        args:
        # ...keep the existing args...
        - --identity-credentials-path-allowed-dirs=/etc/capz/identity-credentials
        volumeMounts:
        - name: identity-credentials
          mountPath: /etc/capz/identity-credentials
          readOnly: true
      volumes:
      - name: identity-credentials
        secret:
          secretName: <secret-with-the-credentials-file>
```

<aside class="note warning">

<h1> Warning </h1>

Every user who can write an `AzureClusterIdentity` can make CAPZ authenticate with any credentials file in an allowed directory. Only allow directories whose files every such user may use. If the users of different namespaces must not use each other's managed identities, don't mount their credentials files into the same CAPZ controller manager.

</aside>

#### Upgrading identities that use `userAssignedIdentityCredentialsPath`

CAPZ versions with `--identity-credentials-path-allowed-dirs` refuse to authenticate with `UserAssignedIdentityCredential` identities as soon as the controller starts, unless the flag allows their path. Clusters that use such an identity stop reconciling until then. To avoid this:

1. Before upgrading, make sure each credentials file is in a directory that holds only `AzureClusterIdentity` managed identity credentials, and not in a directory allowed by `--identity-cert-path-allowed-dirs`. Update `userAssignedIdentityCredentialsPath` to the absolute path of the file in that directory, without `..`.
2. Add `--identity-credentials-path-allowed-dirs` in the same rollout that updates the controller manager image: older versions don't recognize the flag and exit at startup. Tools that replace the Deployment from the release manifests on upgrade, such as `clusterctl upgrade`, drop a manual patch; until it is applied again, clusters that use this identity type don't reconcile.

Upgrading does not add ASO support for this identity type. The ASO credential Secret controller still cannot create the ASO Secret for clusters that use it; see [General](#general).

## Azure CLI

<aside class="note warning">
<h1> Warning </h1>
CAPZ authenticates by running <code class="hjls">az</code> as the OS user of the controller process. There is no separate client ID or secret. Every cluster in an allowed namespace uses that same Azure login. An empty <code class="hjls">allowedNamespaces</code> object allows every namespace.
</aside>

AzureCLI is an opt-in mode for a local installer or controller process that already has an `az login` session. Do not use it for a persistent in-cluster production controller. For those controllers, use [Workload Identity](./workload-identity.md) (recommended) or a [Service Principal](#service-principal), consistent with [ASO's authentication guidance](https://azure.github.io/azure-service-operator/guide/authentication/). The published CAPZ image does not include Azure CLI. That limits where this mode works, but does not enforce this usage boundary.

The host must already have an `az login` session. The `clientID` property is unused for `AzureCLI` and may be omitted. Every other identity type must include the property, although the API accepts an empty string. `tenantID` is required by the `AzureClusterIdentity` schema. When a subscription is set, CAPZ does not also pass `tenantID` to `az account get-access-token`, because Azure CLI rejects `--tenant` and `--subscription` together. The subscription is `AzureCluster.spec.subscriptionID` or `AzureManagedControlPlane.spec.subscriptionID`. If that field is empty, CAPZ uses `AZURE_SUBSCRIPTION_ID`. If both are empty, CAPZ returns an error and does not create Azure clients.

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: AzureCLI
  tenantID: <azure-tenant-id>
  allowedNamespaces:
    list:
    - <cluster-namespace>
```

This authenticates only CAPZ. Configure ASO separately. CAPZ does not create a per-cluster ASO Secret for this type.

With no namespace `aso-credential` Secret, CAPZ removes `serviceoperator.azure.com/credential-from` and ASO uses its global credential. CAPZ cannot inspect the global credential's subscription, so it does not verify that it matches the cluster. This is intentional; ASO may target a different subscription than CAPZ.

If an `aso-credential` Secret exists, ASO prefers it over the global credential and does not fall back when that Secret cannot be loaded. It must contain non-empty `AZURE_SUBSCRIPTION_ID`, `AZURE_TENANT_ID`, and `AZURE_CLIENT_ID`. The subscription must match the cluster spec subscription, or `AZURE_SUBSCRIPTION_ID` when the spec field is empty. CAPZ then removes `credential-from`.

On either of those successful paths, CAPZ deletes a CAPZ-owned leftover Secret. A user-managed Secret with the same name is left in place.

An incomplete Secret stops CAPZ reconciliation and leaves the ASO resource's `credential-from` annotation unchanged. An invalid namespace Secret does not cause ASO to use the global credential. On a subscription mismatch, CAPZ returns an error before changing the ASO resource's `credential-from` or `reconcile-policy` annotations. Ensure the namespace credential and cluster use the same subscription before retrying. If the namespace Secret is removed, CAPZ resumes the documented global-credential path; CAPZ cannot verify that global credential's subscription.

## Azure Host Identity

The identity assigned to the Azure host which in the control plane provides the identity to Azure Cloud Provider, and can be used on all nodes to provide access to Azure services during cloud-init, etc.

- User-assigned Managed Identity
- System-assigned Managed Identity
- Service Principal
- See details about each type in the [VM identity](../self-managed/vm-identity.md) page

More details in [Azure built-in roles documentation](https://learn.microsoft.com/azure/role-based-access-control/built-in-roles).
