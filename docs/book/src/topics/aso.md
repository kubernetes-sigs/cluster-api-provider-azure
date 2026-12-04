# Azure Service Operator

## Overview

CAPZ interfaces with Azure to create and manage some types of resources using [Azure Service Operator
(ASO)](https://azure.github.io/azure-service-operator/).

More context around the decision for CAPZ to pivot towards using ASO can be found in the
[proposal](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/main/docs/proposals/20230123-azure-service-operator.md).

[Visit this page](../managed/asomanagedcluster.md) to learn more about the AzureASOManaged cluster API which provisions an AKS cluster.

## Upgrading

Each CAPZ release bundles a specific version of ASO, and CAPZ advances that bundled ASO version by at most one
minor version per CAPZ minor release. Because ASO itself
[must be upgraded one minor version at a time](https://azure.github.io/azure-service-operator/guide/upgrading/),
**you must also upgrade CAPZ one minor version at a time** and not skip any minor versions.

For example, to upgrade from CAPZ v1.18.x to v1.20.x, first upgrade to v1.19.x and let the management cluster
stabilize before upgrading to v1.20.x. Skipping a CAPZ minor version can cause the bundled ASO to jump more
than one minor version, which is unsupported and can result in failed CRD migrations or an unstable management
cluster.

### ASO v2.21 and v2.22 upgrade changes

ASO v2.21 changed `ManagedCluster.spec.aadProfile.serverAppSecret` from a string to a Kubernetes Secret reference.
Before upgrading to a CAPZ release that bundles ASO v2.21 or later, store the value in a Secret in the same
namespace as the `ManagedCluster` and update the field to reference its name and key:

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
- **The ASO credential Secret is not moved unless you label it.** The Secret named by the
  `serviceoperator.azure.com/credential-from` annotation on inline ASO resources (for example the
  `${ASO_CREDENTIAL_SECRET_NAME}` Secret from the `aks-aso` flavor) is not owned by the Cluster and
  does not follow the `<cluster>-<purpose>` naming convention, so `clusterctl move` leaves it on
  the source. Without it the moved ASO resources report `Ready=False` (reason `Failed`,
  "credential secret not found") on the target. Either label the Secret
  `clusterctl.cluster.x-k8s.io/move: "true"` before moving, as the sample
  `templates/flavors/aks-aso/credentials.yaml` does, or create the Secret on the target before running `move`.
  `clusterctl move` deletes a labeled Secret from the source, so do not label a Secret that user-managed ASO
  resources on the source still use.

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
