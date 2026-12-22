# Azure Service Operator

## Overview

CAPZ interfaces with Azure to create and manage some types of resources using [Azure Service Operator
(ASO)](https://azure.github.io/azure-service-operator/).

More context around the decision for CAPZ to pivot towards using ASO can be found in the
[proposal](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/main/docs/proposals/20230123-azure-service-operator.md).

[Visit this page](../managed/asomanagedcluster.md) to learn more about the AzureASOManaged cluster API which provisions an AKS cluster.

## Upgrading

Each CAPZ release bundles a specific version of ASO. ASO releases more often than CAPZ, so a CAPZ minor release
may need to advance the bundled ASO by more than one minor version to keep the projects aligned. ASO itself
[recommends upgrading one minor version at a time](https://azure.github.io/azure-service-operator/guide/upgrading/);
when a CAPZ release skips ASO minor versions, review the breaking changes for each skipped release against the
ASO resource types in use, including any selected with `ADDITIONAL_ASO_CRDS`.
**You must still upgrade CAPZ one minor version at a time** and not skip any CAPZ minor versions.

For CAPZ v1.28 with ASO v2.20 to CAPZ v1.29 with ASO v2.22, the direct ASO upgrade is supported for
CAPZ-managed resource types, provided you first complete the `ManagedCluster` `serverAppSecret` steps in
[ASO v2.21 and v2.22 upgrade changes](#aso-v221-and-v222-upgrade-changes). The other breaking changes in the
skipped releases do not affect resource types CAPZ manages: ASO v2.21 removes the retired Redis Enterprise
resources and changes the type of `Workspace.spec.encryption.kekIdentity.useSystemAssignedIdentity` in
`synapse`, and ASO v2.22 removes the `dbformariadb` resources. If you use any of these through
`ADDITIONAL_ASO_CRDS` or as user-managed ASO resources, migrate or correct them before upgrading.

For example, to upgrade from CAPZ v1.18.x to v1.20.x, first upgrade to v1.19.x and let the management cluster
stabilize before upgrading to v1.20.x. Skipping a CAPZ minor version is unsupported because it can bypass CAPZ
changes. This is separate from ASO versioning: a CAPZ release may bundle an ASO version that skips one or more
ASO minor versions, provided you follow the compatibility checks above.

### ASO v2.21 and v2.22 upgrade changes

ASO v2.21 changed `ManagedCluster.spec.aadProfile.serverAppSecret` from a string to a Kubernetes Secret reference.
ASO does not migrate existing objects. If any `ManagedCluster` still stores the string when the ASO v2.21+ CRD is
installed, the ASO conversion webhook cannot decode it:

```text
conversion webhook for containerservice.azure.com/v1api20250801storage, Kind=ManagedCluster failed:
json: cannot unmarshal string into Go struct field ManagedClusterAADProfile.spec.aadProfile.serverAppSecret
of type genruntime.SecretReference
```

Every `get`, `patch` and `apply` of that object fails, and so does `list` of **all** `ManagedCluster` objects on the
management cluster, which stalls ASO and CAPZ for every AKS cluster. The reference cannot be applied afterwards, and
the CRD cannot be rolled back to the previous ASO release because the new storage version is already recorded.
Remove the string **before** upgrading and add the reference **after**.

This only affects clusters using the legacy Azure AD integration with `serverAppSecret` set. For each of them:

1. Create a Secret holding the current value in the same namespace as the `ManagedCluster`. For a CAPZ-managed
   cluster, also label it so `clusterctl move` carries it:

   ```bash
   kubectl create secret generic aks-aad -n <namespace> --from-file=server-app-secret=<file-with-the-value>
   kubectl label secret aks-aad -n <namespace> clusterctl.cluster.x-k8s.io/move=true
   ```

2. Stop ASO from reconciling the resource with Azure, then remove the string:
   - For an `AzureASOManagedControlPlane`, pause the `Cluster` (`spec.paused: true`). CAPZ then sets
     `serviceoperator.azure.com/reconcile-policy: skip` on its ASO resources but still applies `spec.resources`, so
     removing `serverAppSecret` from the `ManagedCluster` entry in `spec.resources` removes it from the
     `ManagedCluster`.
   - For a `ManagedCluster` you manage yourself, set the `serviceoperator.azure.com/reconcile-policy: skip`
     annotation, then remove the field:
     `kubectl patch managedcluster <name> -n <namespace> --type=merge -p '{"spec":{"aadProfile":{"serverAppSecret":null}}}'`.

3. Confirm that no `ManagedCluster` still stores the field. This must print nothing:

   ```bash
   kubectl get managedclusters.containerservice.azure.com -A \
     -o jsonpath='{range .items[?(@.spec.aadProfile.serverAppSecret)]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}'
   ```

   If an object is still listed, for example because another field manager also owns the field, remove it with
   the `kubectl patch` command above.

4. Upgrade CAPZ, which upgrades ASO and its CRDs.

5. Set the reference where you removed the string (in `spec.resources` or on the `ManagedCluster`), then unpause
   the `Cluster` or remove the `reconcile-policy` annotation:

   ```yaml
   aadProfile:
     serverAppSecret:
       name: aks-aad
       key: server-app-secret
   ```

ASO v2.22 requires TLS 1.3 by default for the webhook and secure metrics servers. If a client still requires TLS
1.2, set `TLS_MIN_VERSION=VersionTLS12` as described in
[Configuration with Environment Variables](#configuration-with-environment-variables). See the
[ASO v2.21 release notes](https://github.com/Azure/azure-service-operator/releases/tag/v2.21.0) and
[ASO v2.22 release notes](https://github.com/Azure/azure-service-operator/releases/tag/v2.22.0).

### Pre-upgrade workaround for ASO-managed CRDs

Beginning with CAPZ v1.29.0, CAPZ configures its embedded ASO with
`--crd-labels=cluster.x-k8s.io/provider=infrastructure-azure`, so ASO applies the CAPZ provider label to every
CRD it manages and no manual step is needed.

The label has to already be present when `clusterctl upgrade` runs, which means it must have been applied by
the CAPZ release that is *currently installed* on the management cluster. When upgrading from a CAPZ release
older than v1.29.0, label the ASO-managed CRDs yourself first. Run this command against the management cluster
before `clusterctl upgrade`:

```bash
kubectl label customresourcedefinitions \
  --selector=app.kubernetes.io/name=azure-service-operator \
  cluster.x-k8s.io/provider=infrastructure-azure \
  --overwrite
```

The command is idempotent. Without this label, `clusterctl upgrade` can scale down ASO and then try to list an
ASO resource that requires the unavailable ASO conversion webhook. This can cause the upgrade to fail with a
client rate limiter or context deadline error.

## Primary changes

For most users, the introduction of ASO is expected to be fully transparent and backwards compatible. Changes
that may affect specific use cases are described below.

### Installation

Beginning with CAPZ v1.11.0, ASO's control plane will be installed automatically by `clusterctl` in the
`capz-system` namespace alongside CAPZ's control plane components. When ASO is already installed on a cluster,
installing ASO again with CAPZ is expected to fail and `clusterctl` cannot install CAPZ without ASO. The
suggested workaround for users facing this issue is to uninstall the existing ASO control plane (but **keep**
the ASO CRDs) and then to install CAPZ.

### Bring-your-own (BYO) resource

CAPZ had already allowed users to pre-create some resources like resource groups and virtual networks and
reference those resources in CAPZ resources. CAPZ will then use those existing resources without creating new
ones and assume the user is responsible for managing them, so will not actively reconcile changes to or delete
those resources.

This use case is still supported with ASO installed. The main difference is that an ASO resource will be
created for CAPZ's own bookkeeping, but configured not to be actively reconciled by ASO. When the Cluster API
Cluster owning the resource is deleted, the ASO resource will also be deleted from the management cluster but
the resource will not be deleted in Azure.

Additionally, BYO resources may include ASO resources managed by the user. CAPZ will not modify or delete such
resources. Note that `clusterctl move` will not move user-managed ASO resources.

### Migrating a cluster with `clusterctl move`

When you `clusterctl move` a cluster between management clusters, the CAPZ objects move automatically along
with the Cluster that owns them: `clusterctl` moves every object reachable through the Cluster's
owner-reference hierarchy for the CRDs it recognizes. The CAPZ `AzureASOManaged*` resources (and the `Cluster`,
`MachinePool`, and so on) are in that set. The inline ASO resources that CAPZ creates inside them (for example
the ASO `ResourceGroup`, `ManagedCluster`, and `ManagedClustersAgentPool`) are not: their CRDs are installed
by ASO and do not carry the `clusterctl.cluster.x-k8s.io` label, so `clusterctl` does not discover them and the
owner-reference chain stops at the `AzureASOManaged*` resources. After the move, CAPZ on the target recreates the
inline ASO resources from the moved `AzureASOManaged*` resources, and ASO on the target manages the existing Azure
resources once `clusterctl` unpauses the Cluster. CAPZ sets `reconcile-policy: skip` on the inline ASO resources on
the source before the move (see below), so deleting them from the source does not change anything in Azure.

A few things to keep in mind:

- **The ASO CRDs must exist on the target cluster** so `clusterctl` can recreate the moved objects there. CAPZ
  configures ASO to install the CRDs it needs (via the operator's `--crd-pattern`, plus any
  `ADDITIONAL_ASO_CRDS`), so make sure the `azureserviceoperator-controller-manager` pod in `capz-system` is
  installed and healthy on the target *before* running `move`.
- **`clusterctl move` deletes the moved objects from the source cluster** after recreating them on the target,
  so only one ASO instance reconciles a given Azure resource at a time. CAPZ pauses an ASO resource (sets its
  `serviceoperator.azure.com/reconcile-policy` annotation to `skip`) before the object is moved and restores
  the previous policy on the target, so the two management clusters never fight over the same Azure resource
  during the migration.
- **User-managed (BYO) ASO resources are not moved** (see above); you are responsible for migrating those
  yourself.
- **User-provided ASO credential Secrets need a move label.** The Secret named by the
  `serviceoperator.azure.com/credential-from` annotation on inline ASO resources (for example the
  `${ASO_CREDENTIAL_SECRET_NAME}` Secret from the `aks-aso` flavor) is not owned by the Cluster and
  does not follow the `<cluster>-<purpose>` naming convention, so `clusterctl move` leaves it on
  the source. Without it the moved ASO resources report `Ready=False` (reason `Failed`,
  "credential secret not found") on the target. Either label the Secret
  `clusterctl.cluster.x-k8s.io/move: "true"` before moving, as the sample
  `templates/flavors/aks-aso/credentials.yaml` does, or create the Secret on the target before running `move`.
  `clusterctl move` deletes a labeled Secret from the source, so do not label a Secret that user-managed ASO
  resources on the source still use.

#### Prepare CAPZ-generated ASO credentials for a move

If CAPZ generated `<cluster-name>-aso-secret`, **prepare the source before running `clusterctl move`**.
The Secret records the UID of the `AzureClusterIdentity` that issued it. The identity gets a new UID on
the target, so CAPZ revokes a copied Secret while `clusterctl` is still restoring it. This can fail the
move with `error patching managed fields ... Secret ... not found`.

This is an opt-in step. Use a source CAPZ version that supports the `prepare-for-move` annotation below.
Set `SOURCE` and `TARGET` to the management cluster kubeconfig paths and `NS` to the namespace to move.
For each Cluster with a generated Secret, set `CLUSTER` to the CAPI Cluster name and `OWNER` to its Secret's controlling
`azurecluster/<name>` or `azuremanagedcontrolplane/<name>`. Do not use this procedure for a user-provided
Secret or the identity's `spec.clientSecret`. Make sure the identity and its required inputs will be
available on the target.

1. Pause **only the credential owner** on the source. `clusterctl` rejects an already paused CAPI
   `Cluster` and discovers Secrets before it pauses the Cluster itself.

   ```sh
   kubectl --kubeconfig "$SOURCE" -n "$NS" annotate "$OWNER" \
     cluster.x-k8s.io/paused=true sigs.k8s.io/cluster-api-provider-azure-prepare-for-move=true
   kubectl --kubeconfig "$SOURCE" -n "$NS" wait --for=delete "secret/${CLUSTER}-aso-secret" --timeout=3m
   ```

   CAPZ waits for the owner to clear `clusterctl.cluster.x-k8s.io/block-move` before deleting its
   generated Secret. If the wait times out, stop and check the owner and controller logs. Do not
   delete a Secret manually. To cancel before starting the move, remove both annotations on the source.

2. Once all the generated Secrets are gone, move the namespace:

   ```sh
   clusterctl move --kubeconfig "$SOURCE" --to-kubeconfig "$TARGET" --namespace "$NS"
   ```

3. After the move succeeds, remove both annotations on each target owner. CAPZ checks the identity's
   permissions and generates a fresh Secret on the target.

   ```sh
   kubectl --kubeconfig "$TARGET" -n "$NS" annotate "$OWNER" \
     cluster.x-k8s.io/paused- sigs.k8s.io/cluster-api-provider-azure-prepare-for-move-
   kubectl --kubeconfig "$TARGET" -n "$NS" wait --for=create "secret/${CLUSTER}-aso-secret" --timeout=3m
   ```

## Configuration with Environment Variables

These environment variables are passed through to the `aso-controller-settings` Secret to configure ASO when
CAPZ is installed and are consumed by `clusterctl init`. They may also be modified directly in the Secret
after installing ASO with CAPZ:

- `AZURE_AUTHORITY_HOST`
- `AZURE_RESOURCE_MANAGER_AUDIENCE`
- `AZURE_RESOURCE_MANAGER_ENDPOINT`
- `AZURE_SYNC_PERIOD`
- `TLS_MIN_VERSION` (set to `VersionTLS12` only when TLS 1.2 compatibility is required)

For a fresh installation, export `TLS_MIN_VERSION` before running `clusterctl init`. For an existing installation,
set the key in the `aso-controller-settings` Secret and restart the ASO controller so it reads the updated value:

```bash
kubectl patch secret aso-controller-settings -n capz-system --type=merge \
  -p '{"stringData":{"TLS_MIN_VERSION":"VersionTLS12"}}'
kubectl rollout restart deployment/azureserviceoperator-controller-manager -n capz-system
```

More details on each can be found in [ASO's documentation](https://azure.github.io/azure-service-operator/guide/aso-controller-settings-options/).

## Using ASO for non-CAPZ resources

CAPZ's installation of ASO can be used directly to manage Azure resources outside the domain of
Cluster API.

### Installing more CRDs

#### For a fresh installation
Before performing a `clusterctl init`, users can specify additional ASO CRDs to be installed in the management cluster by exporting `ADDITIONAL_ASO_CRDS` variable.
For example, to install all the CRDs of `cache.azure.com` and `MongodbDatabase.documentdb.azure.com`:
- `export ADDITIONAL_ASO_CRDS="cache.azure.com/*;documentdb.azure.com/MongodbDatabase"`
- continue with the installation of CAPZ as specified here [Cluster API Quick Start](https://cluster-api.sigs.k8s.io/user/quick-start.html).

#### For an existing CAPZ installation being upgraded to v1.14.0(or beyond)
CAPZ's installation of ASO configures only the ASO CRDs that are required by CAPZ. To make more resource types available, export `ADDITIONAL_ASO_CRDS` and then upgrade CAPZ.
For example, to install the all CRDs of `cache.azure.com` and `MongodbDatabase.documentdb.azure.com`, follow these steps:
- `export ADDITIONAL_ASO_CRDS="cache.azure.com/*;documentdb.azure.com/MongodbDatabase"`
- continue with the upgrade of CAPZ as specified [here](https://cluster-api.sigs.k8s.io/tasks/upgrading-cluster-api-versions.html?highlight=upgrade#when-to-upgrade)

You will see that the `--crd-pattern` in Azure Service Operator's Deployment (in the `capz-system` namespace) looks like below:
   ```
   .
   - --crd-pattern=cache.azure.com/*;documentdb.azure.com/MongodbDatabase
   .
   ```

More details about how ASO manages CRDs can be found [here](https://azure.github.io/azure-service-operator/guide/crd-management/).

**Note:** To install the resource for the newly installed CRDs, make sure that the ASO operator has the authentication to install the resources. Refer [authentication in ASO](https://azure.github.io/azure-service-operator/guide/authentication/) for more details.
An example configuration file and demo for `Azure Cache for Redis` can be found [here](https://github.com/Azure-Samples/azure-service-operator-samples/tree/master/azure-votes-redis).
