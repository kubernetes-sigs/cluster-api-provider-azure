#!/usr/bin/env bash
# Copyright 2024 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit # exit immediately if a command exits with a non-zero status.
set -o nounset # exit when script tries to use undeclared variables.
set -o pipefail # make the pipeline fail if any command in it fails.

REPO_ROOT=$(dirname "${BASH_SOURCE[0]}")/..
# shellcheck source=hack/ensure-azcli.sh
source "${REPO_ROOT}/hack/ensure-azcli.sh" # install az cli and login using WI
# shellcheck source=hack/ensure-tags.sh
source "${REPO_ROOT}/hack/ensure-tags.sh" # set the right timestamp and job name

# Helper function to check if workload identity is enabled
is_workload_identity_enabled() {
  [[ -n "${AZURE_FEDERATED_TOKEN_FILE:-}" ]]
}

export MGMT_CLUSTER_NAME="${MGMT_CLUSTER_NAME:-aks-mgmt-$(date +%s)}" # management cluster name
export AKS_RESOURCE_GROUP="${AKS_RESOURCE_GROUP:-"${MGMT_CLUSTER_NAME}"}" # resource group name
export AKS_NODE_RESOURCE_GROUP="${AKS_RESOURCE_GROUP}-nodes"
export AKS_MGMT_KUBERNETES_VERSION="${AKS_MGMT_KUBERNETES_VERSION:-v1.33.2}"
export AZURE_LOCATION="${AZURE_LOCATION:-westus2}"
export AKS_NODE_VM_SIZE="${AKS_NODE_VM_SIZE:-"Standard_B2s"}"
export AKS_NODE_COUNT="${AKS_NODE_COUNT:-2}"
export MGMT_CLUSTER_KUBECONFIG="${MGMT_CLUSTER_KUBECONFIG:-$REPO_ROOT/aks-mgmt.config}"
export AZURE_IDENTITY_ID_FILEPATH="${AZURE_IDENTITY_ID_FILEPATH:-$REPO_ROOT/azure_identity_id}"
export REGISTRY="${REGISTRY:-}"
export AKS_MGMT_VNET_NAME="${AKS_MGMT_VNET_NAME:-"${MGMT_CLUSTER_NAME}-vnet"}"
export AKS_MGMT_VNET_CIDR="${AKS_MGMT_VNET_CIDR:-"20.255.0.0/16"}"
export AKS_MGMT_SERVICE_CIDR="${AKS_MGMT_SERVICE_CIDR:-"20.255.254.0/24"}"
export AKS_MGMT_DNS_SERVICE_IP="${AKS_MGMT_DNS_SERVICE_IP:-"20.255.254.100"}"
export AKS_MGMT_SUBNET_NAME="${AKS_MGMT_SUBNET_NAME:-"${MGMT_CLUSTER_NAME}-subnet"}"
export AKS_MGMT_SUBNET_CIDR="${AKS_MGMT_SUBNET_CIDR:-"20.255.0.0/24"}"


export AZURE_SUBSCRIPTION_ID="${AZURE_SUBSCRIPTION_ID:-}"
export AZURE_CLIENT_ID="${AZURE_CLIENT_ID:-}"
export AZURE_TENANT_ID="${AZURE_TENANT_ID:-}"

# to suppress unbound variable error message
export APISERVER_LB_DNS_SUFFIX="${APISERVER_LB_DNS_SUFFIX:-}"
export AKS_MI_CLIENT_ID="${AKS_MI_CLIENT_ID:-}"
export AKS_MI_OBJECT_ID="${AKS_MI_OBJECT_ID:-}"
export AKS_MI_RESOURCE_ID="${AKS_MI_RESOURCE_ID:-}"
export MANAGED_IDENTITY_NAME="${MANAGED_IDENTITY_NAME:-}"
export MANAGED_IDENTITY_RG="${MANAGED_IDENTITY_RG:-}"
export ASO_CREDENTIAL_SECRET_MODE="${ASO_CREDENTIAL_SECRET_MODE:-}"
export SKIP_AKS_CREATE="${SKIP_AKS_CREATE:-false}"

main() {

  # if using SKIP_AKS_CREATE=true, skip creating the AKS cluster
  if [[ "${SKIP_AKS_CREATE}" == "true" ]]; then
    echo "Skipping AKS cluster creation"
    return
  fi

  echo "--------------------------------"
  echo "MGMT_CLUSTER_NAME:                        $MGMT_CLUSTER_NAME"
  echo "AKS_RESOURCE_GROUP:                       $AKS_RESOURCE_GROUP"
  echo "AKS_NODE_RESOURCE_GROUP:                  $AKS_NODE_RESOURCE_GROUP"
  echo "AKS_MGMT_KUBERNETES_VERSION:              $AKS_MGMT_KUBERNETES_VERSION"
  echo "AZURE_LOCATION:                           $AZURE_LOCATION"
  echo "AKS_NODE_VM_SIZE:                         $AKS_NODE_VM_SIZE"
  echo "AKS_NODE_COUNT:                           $AKS_NODE_COUNT"
  echo "MGMT_CLUSTER_KUBECONFIG:                  $MGMT_CLUSTER_KUBECONFIG"
  echo "AZURE_IDENTITY_ID_FILEPATH:               $AZURE_IDENTITY_ID_FILEPATH"
  echo "REGISTRY:                                 $REGISTRY"
  echo "AKS_MGMT_VNET_NAME:                       $AKS_MGMT_VNET_NAME"
  echo "AKS_MGMT_VNET_CIDR:                       $AKS_MGMT_VNET_CIDR"
  echo "AKS_MGMT_SERVICE_CIDR:                    $AKS_MGMT_SERVICE_CIDR"
  echo "AKS_MGMT_DNS_SERVICE_IP:                  $AKS_MGMT_DNS_SERVICE_IP"
  echo "AKS_MGMT_SUBNET_NAME:                     $AKS_MGMT_SUBNET_NAME"
  echo "AKS_MGMT_SUBNET_CIDR:                     $AKS_MGMT_SUBNET_CIDR"
  echo "AZURE_SUBSCRIPTION_ID:                    $AZURE_SUBSCRIPTION_ID"
  echo "AZURE_CLIENT_ID:                          $AZURE_CLIENT_ID"
  echo "AZURE_TENANT_ID:                          $AZURE_TENANT_ID"
  echo "APISERVER_LB_DNS_SUFFIX:                  $APISERVER_LB_DNS_SUFFIX"
  echo "AKS_MI_CLIENT_ID:                         $AKS_MI_CLIENT_ID"
  echo "AKS_MI_OBJECT_ID:                         $AKS_MI_OBJECT_ID"
  echo "AKS_MI_RESOURCE_ID:                       $AKS_MI_RESOURCE_ID"
  echo "MANAGED_IDENTITY_NAME:                    $MANAGED_IDENTITY_NAME"
  echo "MANAGED_IDENTITY_RG:                      $MANAGED_IDENTITY_RG"
  echo "ASO_CREDENTIAL_SECRET_MODE:               $ASO_CREDENTIAL_SECRET_MODE"
  echo "SKIP_AKS_CREATE:                          $SKIP_AKS_CREATE"
  echo "AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY:   ${AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY:-}"
  echo "AZURE_OBJECT_ID_USER_ASSIGNED_IDENTITY:   ${AZURE_OBJECT_ID_USER_ASSIGNED_IDENTITY:-}"
  echo "AZURE_USER_ASSIGNED_IDENTITY_RESOURCE_ID: ${AZURE_USER_ASSIGNED_IDENTITY_RESOURCE_ID:-}"
  echo "--------------------------------"

  create_aks_cluster
  set_env_variables
}

create_aks_cluster() {
  resource_group_exists=$(az group exists --name "${AKS_RESOURCE_GROUP}" --output tsv)
  if [ "${resource_group_exists}" == 'true' ]; then
    echo "resource group \"${AKS_RESOURCE_GROUP}\" already exists, moving on"
  else
    echo "creating resource group ${AKS_RESOURCE_GROUP}"
    az group create --name "${AKS_RESOURCE_GROUP}" \
    --location "${AZURE_LOCATION}" \
    --output none --only-show-errors \
    --tags creationTimestamp="${TIMESTAMP}" jobName="${JOB_NAME}" buildProvenance="${BUILD_PROVENANCE}"

    echo "creating vnet for the resource group ${AKS_RESOURCE_GROUP}"
    az network vnet create \
      --resource-group "${AKS_RESOURCE_GROUP}"\
      --name "${AKS_MGMT_VNET_NAME}" \
      --address-prefix "${AKS_MGMT_VNET_CIDR}" \
      --subnet-name "${AKS_MGMT_SUBNET_NAME}" \
      --subnet-prefix "${AKS_MGMT_SUBNET_CIDR}" \
      --output none --only-show-errors \
      --tags creationTimestamp="${TIMESTAMP}" jobName="${JOB_NAME}" buildProvenance="${BUILD_PROVENANCE}"
  fi

  aks_exists=$(az aks show --name "${MGMT_CLUSTER_NAME}" --resource-group "${AKS_RESOURCE_GROUP}" 2>&1 || true) # true because we want to continue if the command fails
  if echo "$aks_exists" | grep -E -q "Resource(NotFound|GroupNotFound)"; then
    echo "creating aks cluster ${MGMT_CLUSTER_NAME} in the resource group ${AKS_RESOURCE_GROUP}"

    # Build AKS create command - add OIDC issuer if workload identity is enabled
    AKS_CREATE_FLAGS=(
      --name "${MGMT_CLUSTER_NAME}"
      --resource-group "${AKS_RESOURCE_GROUP}"
      --location "${AZURE_LOCATION}"
      --kubernetes-version "${AKS_MGMT_KUBERNETES_VERSION}"
      --node-count "${AKS_NODE_COUNT}"
      --node-vm-size "${AKS_NODE_VM_SIZE}"
      --node-resource-group "${AKS_NODE_RESOURCE_GROUP}"
      --vm-set-type VirtualMachineScaleSets
      --enable-managed-identity
    )

    # Enable OIDC issuer for workload identity support
    if is_workload_identity_enabled; then
      echo "Workload identity detected, enabling OIDC issuer on AKS cluster"
      AKS_CREATE_FLAGS+=(--enable-oidc-issuer --enable-workload-identity)
    fi

    AKS_CREATE_FLAGS+=(
      --generate-ssh-keys
      --network-plugin azure
      --vnet-subnet-id "/subscriptions/${AZURE_SUBSCRIPTION_ID}/resourceGroups/${AKS_RESOURCE_GROUP}/providers/Microsoft.Network/virtualNetworks/${AKS_MGMT_VNET_NAME}/subnets/${AKS_MGMT_SUBNET_NAME}"
      --service-cidr "${AKS_MGMT_SERVICE_CIDR}"
      --dns-service-ip "${AKS_MGMT_DNS_SERVICE_IP}"
      --max-pods 60
      --tags "creationTimestamp=${TIMESTAMP}" "jobName=${JOB_NAME}" "buildProvenance=${BUILD_PROVENANCE}"
      --output none
      --only-show-errors
    )

    az aks create "${AKS_CREATE_FLAGS[@]}"
  elif echo "$aks_exists" | grep -q "${MGMT_CLUSTER_NAME}"; then
    echo "cluster ${MGMT_CLUSTER_NAME} already exists in RG ${AKS_RESOURCE_GROUP}, moving on"
  else
    echo "error : ${aks_exists}"
    exit 1
  fi

  # check and save kubeconfig
  echo -e "\n"
  echo "saving credentials of cluster ${MGMT_CLUSTER_NAME} in ${REPO_ROOT}/${MGMT_CLUSTER_KUBECONFIG}"
  az aks get-credentials --name "${MGMT_CLUSTER_NAME}" --resource-group "${AKS_RESOURCE_GROUP}" \
  --file "${REPO_ROOT}/${MGMT_CLUSTER_KUBECONFIG}" --only-show-errors

  az aks get-credentials --name "${MGMT_CLUSTER_NAME}" --resource-group "${AKS_RESOURCE_GROUP}" \
  --overwrite-existing --only-show-errors

  if [[ -n "${AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY:-}" ]] && \
     [[ -n "${AZURE_OBJECT_ID_USER_ASSIGNED_IDENTITY:-}" ]] && \
     [[ -n "${AZURE_USER_ASSIGNED_IDENTITY_RESOURCE_ID:-}" ]]; then
    echo "using user-provided Managed Identity"
    # echo "fetching Client ID for ${MGMT_CLUSTER_NAME}"
    AKS_MI_CLIENT_ID=${AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY}
    export AKS_MI_CLIENT_ID
    echo "mgmt client identity: ${AKS_MI_CLIENT_ID}"
    echo "${AKS_MI_CLIENT_ID}" > "${AZURE_IDENTITY_ID_FILEPATH}"

    # echo "fetching Object ID for ${MGMT_CLUSTER_NAME}"
    AKS_MI_OBJECT_ID=${AZURE_OBJECT_ID_USER_ASSIGNED_IDENTITY}
    export AKS_MI_OBJECT_ID
    echo "mgmt object identity: ${AKS_MI_OBJECT_ID}"

    # echo "fetching Resource ID for ${MGMT_CLUSTER_NAME}"
    AKS_MI_RESOURCE_ID=${AZURE_USER_ASSIGNED_IDENTITY_RESOURCE_ID}
    export AKS_MI_RESOURCE_ID
    echo "mgmt resource identity: ${AKS_MI_RESOURCE_ID}"

    # save resource identity name and resource group
    MANAGED_IDENTITY_NAME=$(az identity show --ids "${AKS_MI_RESOURCE_ID}" --output json | jq -r '.name')
    # export MANAGED_IDENTITY_NAME
    echo "mgmt resource identity name: ${MANAGED_IDENTITY_NAME}"
    USER_IDENTITY=$MANAGED_IDENTITY_NAME
    export USER_IDENTITY

    echo "assigning user-assigned managed identity to the AKS cluster"
    
    # Wait for any ongoing cluster operations to complete before proceeding
    echo "waiting for cluster to be in a ready state"
    az aks wait --resource-group "${AKS_RESOURCE_GROUP}" --name "${MGMT_CLUSTER_NAME}" --created --timeout 600 --only-show-errors
    
    # Temporarily mitigate PDB issues by scaling up metrics-server before the update
    echo "temporarily scaling up metrics-server to avoid PDB drain issues"
    kubectl scale deployment metrics-server --replicas=3 -n kube-system || true
    
    # Wait a moment for the pods to be scheduled
    sleep 15
    
    # Retry the managed identity assignment with exponential backoff
    retry_count=0
    max_retries=5
    base_sleep=30
    until az aks update --resource-group "${AKS_RESOURCE_GROUP}" \
    --name "${MGMT_CLUSTER_NAME}" \
    --enable-managed-identity \
    --assign-identity "${AKS_MI_RESOURCE_ID}" \
    --assign-kubelet-identity "${AKS_MI_RESOURCE_ID}" \
    --output none --only-show-errors --yes; do
      retry_count=$((retry_count + 1))
      if [ $retry_count -ge $max_retries ]; then
        echo "Failed to assign managed identity after $max_retries attempts"
        # Restore original metrics-server replicas before failing
        kubectl scale deployment metrics-server --replicas=2 -n kube-system || true
        exit 1
      fi
      
      # Exponential backoff with jitter: base_sleep * (2^retry_count) + random(0-10)
      sleep_time=$((base_sleep * (1 << retry_count) + RANDOM % 11))
      echo "Attempt $retry_count failed, retrying in $sleep_time seconds..."
      sleep $sleep_time
    done
    
    # Restore original metrics-server replica count
    echo "restoring metrics-server to original replica count"
    kubectl scale deployment metrics-server --replicas=2 -n kube-system || true

  else
    # echo "fetching Client ID for ${MGMT_CLUSTER_NAME}"
    AKS_MI_CLIENT_ID=$(az aks show -n "${MGMT_CLUSTER_NAME}" -g "${AKS_RESOURCE_GROUP}" --output json \
    --only-show-errors | jq -r '.identityProfile.kubeletidentity.clientId')
    export AKS_MI_CLIENT_ID
    echo "mgmt client identity: ${AKS_MI_CLIENT_ID}"
    echo "${AKS_MI_CLIENT_ID}" > "${AZURE_IDENTITY_ID_FILEPATH}"

    # echo "fetching Object ID for ${MGMT_CLUSTER_NAME}"
    AKS_MI_OBJECT_ID=$(az aks show -n "${MGMT_CLUSTER_NAME}" -g "${AKS_RESOURCE_GROUP}" --output json \
    --only-show-errors | jq -r '.identityProfile.kubeletidentity.objectId')
    export AKS_MI_OBJECT_ID
    echo "mgmt object identity: ${AKS_MI_OBJECT_ID}"

    # echo "fetching Resource ID for ${MGMT_CLUSTER_NAME}"
    AKS_MI_RESOURCE_ID=$(az aks show -n "${MGMT_CLUSTER_NAME}" -g "${AKS_RESOURCE_GROUP}" --output json \
    --only-show-errors | jq -r '.identityProfile.kubeletidentity.resourceId')
    export AKS_MI_RESOURCE_ID
    echo "mgmt resource identity: ${AKS_MI_RESOURCE_ID}"

    # save resource identity name and resource group
    MANAGED_IDENTITY_NAME=$(az identity show --ids "${AKS_MI_RESOURCE_ID}" --output json | jq -r '.name')
    # export MANAGED_IDENTITY_NAME
    echo "mgmt resource identity name: ${MANAGED_IDENTITY_NAME}"
    USER_IDENTITY=$MANAGED_IDENTITY_NAME
    export USER_IDENTITY

  fi

  MANAGED_IDENTITY_RG=$(az identity show --ids "${AKS_MI_RESOURCE_ID}" --output json | jq -r '.resourceGroup')
  export MANAGED_IDENTITY_RG
  echo "mgmt resource identity resource group: ${MANAGED_IDENTITY_RG}"

  # Configure workload identity if AZURE_FEDERATED_TOKEN_FILE is set
  if is_workload_identity_enabled; then
    echo "Configuring workload identity (AZURE_FEDERATED_TOKEN_FILE is set)..."

    # For AKS, we use the AKS cluster's built-in OIDC issuer
    echo "Retrieving AKS OIDC issuer URL..."
    AKS_OIDC_ISSUER=$(az aks show \
      -n "${MGMT_CLUSTER_NAME}" \
      -g "${AKS_RESOURCE_GROUP}" \
      --query "oidcIssuerProfile.issuerUrl" \
      -o tsv --only-show-errors)

    if [[ -z "${AKS_OIDC_ISSUER}" ]]; then
      echo "ERROR: Failed to retrieve AKS OIDC issuer URL. Make sure the AKS cluster was created with --enable-oidc-issuer"
      exit 1
    fi

    export AKS_OIDC_ISSUER
    echo "Using AKS OIDC Issuer: ${AKS_OIDC_ISSUER}"
  else
    echo "Workload identity not enabled (AZURE_FEDERATED_TOKEN_FILE not set), skipping workload identity configuration"
  fi

  # Only assign contributor role if using AKS-created managed identity (not user-provided)
  # Check if all user-provided identity variables are set - if so, skip role assignment
  if [[ -n "${AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY:-}" ]] && \
     [[ -n "${AZURE_OBJECT_ID_USER_ASSIGNED_IDENTITY:-}" ]] && \
     [[ -n "${AZURE_USER_ASSIGNED_IDENTITY_RESOURCE_ID:-}" ]]; then
    echo "skipping contributor role assignment for user-provided managed identity (assuming it already has necessary permissions)"
  else
    echo "assigning contributor role to managed identity over the $AZURE_SUBSCRIPTION_ID subscription"
    # Contributor is the only role this identity needs for the CI flavors run with an AKS
    # management cluster, so it is deliberately not granted any role that can write role
    # assignments. CAPZ creates role assignments only for AzureMachines and AzureMachinePools
    # with a SystemAssigned identity, and the CI templates use UserAssigned identities instead.
    # Jobs that apply ASO RoleAssignment resources use a kind management cluster, where
    # kind-with-registry.sh grants a narrowly conditioned role for that.
    # Note: Even though --assignee-principal-type ServicePrincipal is specified, this does not mean that the role assignment is for a secret of type service principal.
    # Creating a role assignment for a managed identity using other assignee-principal-type from (Group, User, ForeignGroup) will lead to RBAC error.
    # To avoid RBAC error, we need to assign the role to the managed identity using the --assignee-principal-type ServicePrincipal.
    # refer: https://learn.microsoft.com/en-us/azure/role-based-access-control/troubleshooting?tabs=bicep#symptom---assigning-a-role-to-a-new-principal-sometimes-fails
    until az role assignment create --assignee-object-id "${AKS_MI_OBJECT_ID}" --role "Contributor" \
    --scope "/subscriptions/${AZURE_SUBSCRIPTION_ID}" --assignee-principal-type ServicePrincipal --output none \
    --only-show-errors; do
      echo "retrying to assign contributor role"
      sleep 5
    done
  fi

  # Create federated credentials and configure workload identity if enabled
  if is_workload_identity_enabled; then
    echo "Creating federated credentials for workload identity..."

    # For CAPZ controller
    echo "Creating federated credential for capz-manager..."
    az identity federated-credential create \
      -n "capz-federated-identity" \
      --identity-name "${MANAGED_IDENTITY_NAME}" \
      -g "${MANAGED_IDENTITY_RG}" \
      --issuer "${AKS_OIDC_ISSUER}" \
      --audiences "api://AzureADTokenExchange" \
      --subject "system:serviceaccount:capz-system:capz-manager" \
      --output none --only-show-errors || true

    # For ASO controller
    echo "Creating federated credential for azureserviceoperator..."
    az identity federated-credential create \
      -n "aso-federated-identity" \
      --identity-name "${MANAGED_IDENTITY_NAME}" \
      -g "${MANAGED_IDENTITY_RG}" \
      --issuer "${AKS_OIDC_ISSUER}" \
      --audiences "api://AzureADTokenExchange" \
      --subject "system:serviceaccount:capz-system:azureserviceoperator-default" \
      --output none --only-show-errors || true

    echo "Federated credentials created successfully"

    echo "using ASO_CREDENTIAL_SECRET_MODE as workloadidentity"
    ASO_CREDENTIAL_SECRET_MODE="workloadidentity"
  else
    # Set the ASO_CREDENTIAL_SECRET_MODE to podidentity to
    # use the client ID of the managed identity created by AKS for authentication
    echo "using ASO_CREDENTIAL_SECRET_MODE as podidentity"
    ASO_CREDENTIAL_SECRET_MODE="podidentity"
  fi
}

set_env_variables(){
  # Ensure temporary files are removed on exit.
  trap 'rm -f tilt-settings-temp.yaml tilt-settings-new.yaml combined_contexts.yaml' EXIT

  # Preserve the original AZURE_CLIENT_ID when using workload identity
  if is_workload_identity_enabled; then
    # For workload identity: preserve the original AZURE_CLIENT_ID from Prow preset
    TILT_AZURE_CLIENT_ID="${AZURE_CLIENT_ID}"
    echo "Preserving original AZURE_CLIENT_ID for test runner: ${TILT_AZURE_CLIENT_ID}"
  else
    # For pod identity: use the AKS managed identity
    TILT_AZURE_CLIENT_ID="${AKS_MI_CLIENT_ID}"
  fi

  # Create a temporary settings file based on current environment values.
  cat <<EOF > tilt-settings-temp.yaml
aks_as_mgmt_settings:
  AKS_MGMT_VNET_NAME: "${AKS_MGMT_VNET_NAME}"
  AKS_NODE_RESOURCE_GROUP: "${AKS_NODE_RESOURCE_GROUP}"
  AKS_RESOURCE_GROUP: "${AKS_RESOURCE_GROUP}"
  APISERVER_LB_DNS_SUFFIX: "${APISERVER_LB_DNS_SUFFIX}"
  ASO_CREDENTIAL_SECRET_MODE: "${ASO_CREDENTIAL_SECRET_MODE}"
  AZURE_CLIENT_ID: "${TILT_AZURE_CLIENT_ID}"
  AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY: "${AKS_MI_CLIENT_ID}"
  AZURE_LOCATION: "${AZURE_LOCATION}"
  CI_RG: "${MANAGED_IDENTITY_RG}"
  CLUSTER_IDENTITY_TYPE: "UserAssignedMSI"
  CONTROL_PLANE_MACHINE_COUNT: "3"
  MGMT_CLUSTER_NAME: "${MGMT_CLUSTER_NAME}"
  REGISTRY: "${REGISTRY}"
  USER_IDENTITY: "${MANAGED_IDENTITY_NAME}"
  WORKER_MACHINE_COUNT: "1"
allowed_contexts:
  - "${MGMT_CLUSTER_NAME}"
  - "kind-capz"
EOF

  # create tilt-settings.yaml if it does not exist
  if [ -f tilt-settings.yaml ]; then
    echo "tilt-settings.yaml exists"
  else
    echo "tilt-settings.yaml does not exist, creating one"
    touch tilt-settings.yaml
  fi

  # copy over the existing allowed_contexts to tilt-settings.yaml if it does not exist
  allowed_contexts_exists=$(yq eval '.allowed_contexts' tilt-settings.yaml)
  if [ "$allowed_contexts_exists" == "null" ]; then
    yq eval --inplace '.allowed_contexts = load("tilt-settings-temp.yaml").allowed_contexts' tilt-settings.yaml
  fi

  # extract allowed_contexts from tilt-settings.yaml
  current_contexts=$(yq eval '.allowed_contexts' tilt-settings.yaml | sort -u)

  # extract allowed_contexts from tilt-settings-new.yaml
  new_contexts=$(yq eval '.allowed_contexts' tilt-settings-temp.yaml | sort -u)

  # combine current and new contexts, keeping the union of both
  combined_contexts=$(echo "$current_contexts"$'\n'"$new_contexts" | sort -u)

  # create a temporary file since env($combined_contexts) is not supported in yq
  echo "$combined_contexts" > combined_contexts.yaml

  # update allowed_contexts in tilt-settings.yaml with the combined contexts
  yq eval --inplace ".allowed_contexts = load(\"combined_contexts.yaml\")" tilt-settings.yaml

  # check if kustomize_substitutions exists, if not add empty one
  kustomize_substitutions_exists=$(yq eval '.kustomize_substitutions' tilt-settings.yaml)
  if [ "$kustomize_substitutions_exists" == "null" ]; then
    yq eval --inplace '.kustomize_substitutions = {}' tilt-settings.yaml
  fi

  # clear out existing aks_as_mgmt_settings before merging new settings
  yq eval --inplace 'del(.aks_as_mgmt_settings)' tilt-settings.yaml

  # merge the updated kustomize_substitution and azure_location with the existing one in tilt-settings.yaml
  yq eval-all 'select(fileIndex == 0) *+ {"aks_as_mgmt_settings": select(fileIndex == 1).aks_as_mgmt_settings}' tilt-settings.yaml tilt-settings-temp.yaml > tilt-settings-new.yaml

  mv tilt-settings-new.yaml tilt-settings.yaml
}

main
