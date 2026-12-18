# Multi-tenancy

To enable single controller multi-tenancy, a different Identity can be added to the Azure Cluster that will be used as the Azure Identity when creating Azure resources related to that cluster.

This is achieved using [workload identity](workload-identity.md).

## Supported Identity Types

Please read the [identities](identities.md) page for more information on the supported identity types.

### allowedNamespaces

AllowedNamespaces is used to identify the namespaces the clusters are allowed to use the identity from. Namespaces can be selected either using an array of namespaces or with label selector.
An empty allowedNamespaces object indicates that AzureClusters can use this identity from any namespace.
If this object is nil, no namespaces will be allowed (default behavior, if this field is not provided)
A namespace should be either in the NamespaceList or match with Selector to use the identity.
Please note NamespaceList will take precedence over Selector if both are set.

`allowedNamespaces` controls which cluster namespaces can use an identity. It does not control where the identity's credentials come from: a `spec.clientSecret` Secret must always be in the same namespace as the `AzureClusterIdentity`. CAPZ rejects cross-namespace `spec.clientSecret` references in its admission webhook and checks them again before every read. See [Client Secret namespace](identities.md#client-secret-namespace).

CAPZ enforces `allowedNamespaces` for every identity type, including references from the identity's own namespace, each time any controller resolves the identity into credentials. That covers the AzureCluster, AzureManagedControlPlane, machine, machine pool, azure.json and ASO credential Secret controllers. The check runs before CAPZ reads the identity's Secret or certificate, or requests a token.

Removing a cluster's namespace from `allowedNamespaces` (or removing the namespace label that `selector` matched), or deleting the identity, revokes that cluster's access to it:

- CAPZ stops obtaining credentials for the cluster. The AzureCluster or AzureManagedControlPlane reports the `NamespaceNotAllowedByIdentity` reason on its `NetworkInfrastructureReady` condition, and controllers log errors and emit `Warning` events.
- CAPZ deletes the per-cluster ASO credential Secret, `<cluster-name>-aso-secret`, that it created. CAPZ records which identity issued that Secret, including the identity's UID, so it also deletes the Secret when that identity is revoked after the cluster has switched to another identity, when the identity is deleted and recreated under the same name, and when the cluster has moved to another Cluster object. This also happens while the cluster is paused or its AzureCluster is externally managed.
- A Secret created by a CAPZ version that didn't record the issuer is rewritten from the cluster's current identity on the first reconcile after upgrading. If CAPZ can't do that, for example because the cluster is paused or its AzureCluster is externally managed, it deletes the Secret instead; it's recreated once CAPZ can issue credentials for the cluster again. If CAPZ can't tell yet whether the identity allows the namespace, for example because reading the Namespace failed, it leaves the Secret in place and retries.
- If you run several CAPZ instances with different `--watch-filter` values, you can upgrade them one at a time. An upgraded instance leaves a Secret without a recorded issuer that belongs to another instance's cluster in place as long as it holds exactly the credential of the cluster's current identity and that identity allows the namespace, and deletes it as soon as that identity stops allowing the namespace. The instance that reconciles the cluster rewrites it once that instance is upgraded.
- If you allow the namespace again, CAPZ recreates the Secret on its next reconcile.

CAPZ only creates, updates or deletes an ASO credential Secret that has CAPZ's `<cluster-name>: owned` label and the AzureCluster or AzureManagedControlPlane as its controller owner, and it checks that owner against the API server before deleting. It never adopts, changes or deletes a Secret with that name that you created. The `Warning` event says whether CAPZ deleted a Secret, requested its deletion but finalizers keep it readable, or left a Secret in place because CAPZ doesn't own it or couldn't confirm that it created it. Delete such a Secret yourself if it's no longer needed. There's no event when there's no Secret to delete, for example because the identity didn't exist yet when the cluster was created.

Deleting the CAPZ-created Secret removes that credential source, but it doesn't by itself stop ASO from authenticating in that namespace:

- An `AzureCLI` identity never has a per-cluster Secret. ASO uses its own global credential, or an `aso-credential` Secret in the cluster's namespace, and CAPZ doesn't manage either of those.
- A Secret you created yourself stays in place, and ASO resources that use it keep working.

CAPZ watches AzureClusterIdentities and Namespaces, so it deletes the ASO credential Secret as soon as an identity or a namespace's labels change. Other controllers stop at their next reconcile.

### Upgrading

CAPZ versions before this change don't enforce `allowedNamespaces` when they create the ASO credential Secret. Until every CAPZ instance runs a version that does, revocation isn't guaranteed: an instance that hasn't been upgraded keeps writing the credential into the Secrets of the clusters it reconciles, even after an upgraded instance deletes them. If you run several instances with different `--watch-filter` values:

1. Upgrade every instance.
2. Check that no ASO credential Secret is left without a recorded issuer. Each instance rewrites or deletes those of its own clusters on its first reconcile, so this lists only Secrets of clusters that no running instance reconciles:

   ```bash
   kubectl get secrets -A -o json | jq -r '.items[] | select(.metadata.name | endswith("-aso-secret")) | select(.metadata.annotations["sigs.k8s.io/cluster-api-provider-azure-aso-secret-identity"] == null) | "\(.metadata.namespace)/\(.metadata.name)"'
   ```

   Delete any Secret it lists that you didn't create yourself.
3. Rotate any credential that a namespace could read before the upgrade but isn't allowed to use, as described below.

### Credentials already handed out

Revocation can't recall credentials that were already handed out, for example the client secret in the `azure.json` bootstrap Secrets of machines that don't use a VM identity, or the copies already written to workload cluster nodes. If you revoke access because a namespace should no longer have the credential at all, rotate the credential too.

## Deprecated Identity Types

<aside class="note warning">
<h1> Warning </h1>
The ability to set credentials using environment variables has been removed. Instead, use <code class="hjls">AzureClusterIdentity</code> as described in the identities documentation.
</aside>

<aside class="note warning">
<h1> Warning </h1>
The identity type <code class="hjls">ManualServicePrincipal</code> has been deprecated because it is now identical to <code class="hjls">ServicePrincipal</code> and therefore redundant. None of the identity types use AAD Pod Identity any longer.
</aside>

## Manual Service Principal (deprecated)

Manual Service Principal Identity uses the service principal's `clientSecret` directly fetched from the secret containing it.  To use this type of identity, set the identity type as `ManualServicePrincipal` in `AzureClusterIdentity`. For example,

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: AzureClusterIdentity
metadata:
  name: example-identity
  namespace: default
spec:
  type: ManualServicePrincipal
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
