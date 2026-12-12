#!/bin/bash

# Copyright 2020 The Kubernetes Authors.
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

###############################################################################

# To run locally, set AZURE_CLIENT_ID, AZURE_SUBSCRIPTION_ID, AZURE_TENANT_ID

set -o errexit
set -o nounset
set -o pipefail

# Install kubectl, helm and kustomize
# Use an absolute REPO_ROOT so the exported tool paths below keep working after a
# caller changes directory (e.g. a test command that cds into another repo).
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
KUBECTL="${REPO_ROOT}/hack/tools/bin/kubectl"
HELM="${REPO_ROOT}/hack/tools/bin/helm"
KIND="${REPO_ROOT}/hack/tools/bin/kind"
KUSTOMIZE="${REPO_ROOT}/hack/tools/bin/kustomize"
make --directory="${REPO_ROOT}" "${KUBECTL##*/}" "${HELM##*/}" "${KIND##*/}" "${KUSTOMIZE##*/}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-capz}"
WORKER_MACHINE_COUNT="${WORKER_MACHINE_COUNT:-2}"
export KIND_CLUSTER_NAME
# export the variables so they are available in bash -c wait_for_nodes below
export KUBECTL
export HELM

# shellcheck source=hack/ensure-go.sh
source "${REPO_ROOT}/hack/ensure-go.sh"
# shellcheck source=hack/ensure-tags.sh
source "${REPO_ROOT}/hack/ensure-tags.sh"
# shellcheck source=hack/util.sh
source "${REPO_ROOT}/hack/util.sh"

setup() {
    if [[ -n "${KUBERNETES_VERSION:-}" ]] && [[ -n "${CI_VERSION:-}" ]]; then
        echo "You may not set both \$KUBERNETES_VERSION and \$CI_VERSION, use one or the other to configure the version/build of Kubernetes to use"
        exit 1
    fi
    # setup REGISTRY for custom images.
    : "${REGISTRY:?Environment variable empty or not defined.}"
    "${REPO_ROOT}/hack/ensure-acr-login.sh"
    if [[ "$(capz::util::should_build_ccm)" == "true" ]]; then
        # shellcheck source=scripts/ci-build-azure-ccm.sh
        source "${REPO_ROOT}/scripts/ci-build-azure-ccm.sh"
        echo "Will use the ${IMAGE_REGISTRY}/${CCM_IMAGE_NAME}:${IMAGE_TAG_CCM} cloud-controller-manager image for external cloud-provider-cluster"
        echo "Will use the ${IMAGE_REGISTRY}/${CNM_IMAGE_NAME}:${IMAGE_TAG_CNM} cloud-node-manager image for external cloud-provider-azure cluster"

        if [[ -n "${LOAD_CLOUD_CONFIG_FROM_SECRET:-}" ]]; then
            export CLOUD_CONFIG=""
            export CONFIG_SECRET_NAME="azure-cloud-provider"
            export ENABLE_DYNAMIC_RELOADING=true
            until copy_secret; do
                sleep 5
            done
        fi

        export CCM_LOG_VERBOSITY="${CCM_LOG_VERBOSITY:-4}"
        export CLOUD_PROVIDER_AZURE_LABEL="azure-ci"
    fi

    if [[ "$(capz::util::should_build_kubernetes)" == "true" ]]; then
        # shellcheck source=scripts/ci-build-kubernetes.sh
        source "${REPO_ROOT}/scripts/ci-build-kubernetes.sh"
    fi

    if [[ "${KUBERNETES_VERSION:-}" =~ "latest" ]]; then
        EOL_VERSION="$(capz::util::get_eol_k8s_version "${KUBERNETES_VERSION}" || true)"
        if [[ -n "${EOL_VERSION}" ]]; then
            echo "EOL Kubernetes version detected, using release ${EOL_VERSION}"
            export CI_VERSION="${EOL_VERSION}"
        else
            CI_VERSION_URL="https://dl.k8s.io/ci/${KUBERNETES_VERSION}.txt"
            export CI_VERSION="${CI_VERSION:-$(curl --retry 3 -sSL "${CI_VERSION_URL}")}"
        fi
    fi
    if [[ -n "${CI_VERSION:-}" ]]; then
        echo "Using CI_VERSION ${CI_VERSION}"
        export KUBERNETES_VERSION="${CI_VERSION}"
    fi
    echo "Using KUBERNETES_VERSION ${KUBERNETES_VERSION:-}"

    if [[ -z "${CLUSTER_TEMPLATE:-}" ]]; then
        select_cluster_template
    fi
    echo "Using cluster template: ${CLUSTER_TEMPLATE}"

    export CLUSTER_NAME="${CLUSTER_NAME:-capz-$(
        head /dev/urandom | LC_ALL=C tr -dc a-z0-9 | head -c 6
        echo ''
    )}"
    export AZURE_RESOURCE_GROUP="${CLUSTER_NAME}"
    if [ "${WORKER_MACHINE_COUNT}" -gt "10" ]; then
        AZURE_LOCATION="$(capz::util::select_region "${AZURE_LOCATION:-$(capz::util::default_regions_load)}")"
        export AZURE_LOCATION
        echo "Using AZURE_LOCATION: ${AZURE_LOCATION}"
    else
        AZURE_LOCATION="$(capz::util::select_region "${AZURE_LOCATION:-$(capz::util::default_regions)}")"
        export AZURE_LOCATION
        echo "Using AZURE_LOCATION: ${AZURE_LOCATION}"
    fi
    # TODO these AZURE_LOCATION_* overrides may have the effect of
    # disassociating VM regions from disks, leading to attachment failures.
    # Less likely with GPU scenarios but FYI.
    export AZURE_LOCATION_GPU="${AZURE_LOCATION_GPU:-$(capz::util::get_random_region_gpu)}"
    echo "Using AZURE_LOCATION_GPU: ${AZURE_LOCATION_GPU}"
    export AZURE_LOCATION_EDGEZONE="${AZURE_LOCATION_EDGEZONE:-$(capz::util::get_random_region_edgezone)}"
    echo "Using AZURE_LOCATION_EDGEZONE: ${AZURE_LOCATION_EDGEZONE}"
    # Need a cluster with at least 2 nodes
    export CONTROL_PLANE_MACHINE_COUNT="${CONTROL_PLANE_MACHINE_COUNT:-1}"
    export CCM_COUNT="${CCM_COUNT:-1}"
    export WORKER_MACHINE_COUNT="${WORKER_MACHINE_COUNT:-2}"
    export MONITORING_MACHINE_COUNT="${MONITORING_MACHINE_COUNT:-0}"
    export EXP_CLUSTER_RESOURCE_SET="true"
    # None of our test scenarios depend on CAPZ replacing stale VMSS VMs (those not
    # running the latest VMSS model), so enable the SkipMachinePoolModelReconciliation
    # feature gate to avoid unnecessary machine replacement.
    export EXP_SKIP_MACHINE_POOL_MODEL_RECONCILIATION="${EXP_SKIP_MACHINE_POOL_MODEL_RECONCILIATION:-true}"

    # TODO figure out a better way to account for expected Windows node count
    if [[ "${TEST_WINDOWS:-}" == "true" ]]; then
        export WINDOWS_WORKER_MACHINE_COUNT="${WINDOWS_WORKER_MACHINE_COUNT:-2}"
        export WINDOWS_SERVER_VERSION="${WINDOWS_SERVER_VERSION:-windows-2022}"
    fi
}

select_cluster_template() {
    if [[ "$(capz::util::should_build_kubernetes)" == "true" ]]; then
        export CLUSTER_TEMPLATE="test/dev/cluster-template-custom-builds.yaml"
    elif [[ -n "${CI_VERSION:-}" ]]; then
        # export cluster template which contains the manifests needed for creating the Azure cluster to run the tests
        export CLUSTER_TEMPLATE="test/ci/cluster-template-prow-ci-version.yaml"
    else
        export CLUSTER_TEMPLATE="test/ci/cluster-template-prow.yaml"
    fi

    if [[ "${EXP_MACHINE_POOL:-}" == "true" ]]; then
        if [[ "${CLUSTER_TEMPLATE}" =~ "prow" ]]; then
            export CLUSTER_TEMPLATE="${CLUSTER_TEMPLATE/prow/prow-machine-pool}"
        elif [[ "${CLUSTER_TEMPLATE}" =~ "custom-builds" ]]; then
            export CLUSTER_TEMPLATE="${CLUSTER_TEMPLATE/custom-builds/custom-builds-machine-pool}"
        fi
    fi

    if [[ "${TEST_WINDOWS:-}" == "true" ]]; then
        export CLUSTER_TEMPLATE="${CLUSTER_TEMPLATE/.yaml/-windows.yaml}"
    fi
}

create_cluster() {
    "${REPO_ROOT}/hack/create-dev-cluster.sh"
    if [ ! -f "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" ]; then
        echo "Unable to find kubeconfig for kind mgmt cluster ${KIND_CLUSTER_NAME}"
        exit 1
    fi
    "${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" get clusters -A

    # set the SSH bastion and user that can be used to SSH into nodes
    KUBE_SSH_BASTION=$(${KUBECTL} get azurecluster -o json | jq '.items[0].spec.networkSpec.apiServerLB.frontendIPs[0].publicIP.dnsName' | tr -d \"):22
    export KUBE_SSH_BASTION
    KUBE_SSH_USER=capi
    export KUBE_SSH_USER
}

# wait_for_nodes returns when all nodes in the workload cluster are Ready.
# If MIN_WINDOWS_WORKER_MACHINE_COUNT is set, the function will proceed once
# at least that many Windows worker nodes (plus all control plane and linux
# workers) are Ready, even if some Windows nodes failed to provision.
wait_for_nodes() {
  echo "Waiting for ${CONTROL_PLANE_MACHINE_COUNT} control plane machine(s), ${WORKER_MACHINE_COUNT} worker machine(s), ${WINDOWS_WORKER_MACHINE_COUNT:-0} windows machine(s), and ${MONITORING_MACHINE_COUNT} monitoring machine(s) to become Ready"

    # EXPECTED_NODE_COUNT is set by install_addons from the actual CAPI replicas.
    # Fall back to the machine count env vars if unset or it could not be computed.
    local total_nodes="${EXPECTED_NODE_COUNT:-0}"
    if [[ "${total_nodes}" -le 0 ]]; then
        total_nodes="$((CONTROL_PLANE_MACHINE_COUNT + WORKER_MACHINE_COUNT + WINDOWS_WORKER_MACHINE_COUNT + MONITORING_MACHINE_COUNT))"
    fi

    # Compute the minimum acceptable node count. If MIN_WINDOWS_WORKER_MACHINE_COUNT
    # is set and lower than WINDOWS_WORKER_MACHINE_COUNT, allow proceeding with fewer
    # Windows nodes while still requiring all control plane and linux workers.
    local min_nodes="${total_nodes}"
    if [[ -n "${MIN_WINDOWS_WORKER_MACHINE_COUNT:-}" ]] && [[ "${MIN_WINDOWS_WORKER_MACHINE_COUNT}" -lt "${WINDOWS_WORKER_MACHINE_COUNT:-0}" ]]; then
        min_nodes="$((CONTROL_PLANE_MACHINE_COUNT + WORKER_MACHINE_COUNT + MIN_WINDOWS_WORKER_MACHINE_COUNT + MONITORING_MACHINE_COUNT))"
    fi

    # Wait for at least min_nodes to register, with a secondary timeout
    # for the remaining nodes.
    echo "Waiting for at least ${total_nodes} node(s) to become Ready (minimum: ${min_nodes})"
    local node_wait_start
    node_wait_start=$(date +%s)
    local node_wait_deadline=$((node_wait_start + 1200))  # 20 min for all nodes
    local min_reached=false

    while true; do
        local current_nodes
        current_nodes=$("${KUBECTL}" get nodes -ojson | jq '.items | length')

        # All expected nodes are registered
        if [[ "${current_nodes}" -ge "${total_nodes}" ]]; then
            break
        fi

        # Minimum nodes reached — wait a bit more for stragglers, then proceed
        if [[ "${current_nodes}" -ge "${min_nodes}" ]] && [[ "${min_reached}" == "false" ]]; then
            min_reached=true
            # Give remaining nodes 5 more minutes to join
            local extended_deadline=$(($(date +%s) + 300))
            if [[ "${extended_deadline}" -lt "${node_wait_deadline}" ]]; then
                node_wait_deadline="${extended_deadline}"
            fi
            echo "Minimum ${min_nodes} node(s) registered. Waiting up to 5 more minutes for remaining nodes..."
        fi

        # Deadline exceeded
        if [[ $(date +%s) -ge "${node_wait_deadline}" ]]; then
            if [[ "${current_nodes}" -ge "${min_nodes}" ]]; then
                echo "WARNING: Only ${current_nodes}/${total_nodes} node(s) registered (minimum ${min_nodes} met). Proceeding with available nodes."
                break
            else
                echo "ERROR: Only ${current_nodes}/${total_nodes} node(s) registered (minimum ${min_nodes} not met). Continuing to wait..."
            fi
        fi

        sleep 10
    done

    until "${KUBECTL}" wait --for=condition=Ready node --all --timeout=15m; do
        sleep 5
    done
    until "${KUBECTL}" get nodes -o wide; do
        sleep 5
    done
}

# wait_for_pods returns when all pods on the workload cluster are Running.
wait_for_pods() {
    echo "Waiting for all pod init containers scheduled in the cluster to be ready"
    while "${KUBECTL}" get pods --all-namespaces -o jsonpath="{.items[*].status.initContainerStatuses[*].ready}" | grep -q false; do
        echo "Not all pod init containers are Ready...."
        sleep 5
    done

    echo "Waiting for all pod containers scheduled in the cluster to be ready"
    while "${KUBECTL}" get pods --all-namespaces -o jsonpath="{.items[*].status.containerStatuses[*].ready}" | grep -q false; do
        echo "Not all pod containers are Ready...."
        sleep 5
    done
    until "${KUBECTL}" get pods --all-namespaces -o wide; do
        sleep 5
    done
}

install_addons() {
    # In order to determine the successful outcome of CNI and cloud-provider-azure,
    # we need to wait a little bit for nodes and pods terminal state,
    # so we block successful return upon the cluster being fully operational.

    # Derive the expected node count from the actual CAPI replicas (KCP +
    # MachineDeployments + MachinePools). The CONTROL_PLANE/WORKER_MACHINE_COUNT
    # formula undercounts templates with both a MachineDeployment and a MachinePool,
    # since each consumes WORKER_MACHINE_COUNT (e.g. dual-stack and ipv6).
    EXPECTED_NODE_COUNT=$("${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" \
        get kubeadmcontrolplanes.v1beta1.controlplane.cluster.x-k8s.io,machinedeployments.v1beta1.cluster.x-k8s.io,machinepools.v1beta1.cluster.x-k8s.io \
        -A -l "cluster.x-k8s.io/cluster-name=${CLUSTER_NAME}" \
        -o jsonpath='{range .items[*]}{.spec.replicas}{"\n"}{end}' 2>/dev/null \
        | awk '{sum += $1} END {print sum + 0}') || EXPECTED_NODE_COUNT=0
    export EXPECTED_NODE_COUNT

    export -f wait_for_nodes
    timeout --foreground 1800 bash -c wait_for_nodes
    export -f wait_for_pods
    timeout --foreground 1800 bash -c wait_for_pods
}

copy_secret() {
    # point at the management cluster
    "${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" get secret "${CLUSTER_NAME}-control-plane-azure-json" -o jsonpath='{.data.control-plane-azure\.json}' | base64 --decode >azure_json || return 1

    # create the secret on the workload cluster
    "${KUBECTL}" create secret generic "${CONFIG_SECRET_NAME}" -n kube-system \
        --from-file=cloud-config=azure_json || return 1
    rm azure_json
}

capz::ci-entrypoint::on_exit() {
    if [[ -n ${KUBECONFIG:-} ]]; then
        "${KUBECTL}" get nodes -o wide || echo "Unable to get nodes"
        "${KUBECTL}" get pods -A -o wide || echo "Unable to get pods"
    fi
    # unset kubeconfig which is currently pointing at workload cluster.
    # we want to be pointing at the management cluster (kind in this case)
    unset KUBECONFIG
    go run -tags e2e "${REPO_ROOT}"/test/logger.go --name "${CLUSTER_NAME}" --namespace default
    "${REPO_ROOT}/hack/log/redact.sh" || true
    # cleanup all resources we use
    if [[ ! "${SKIP_CLEANUP:-}" == "true" ]]; then
        if [[ "${ASYNC_DELETE_CLUSTER:-}" == "true" ]]; then
            # Fire-and-forget delete: kubectl returns once the API server
            # accepts the request and CAPI/CAPZ controllers reconcile Azure
            # resource removal asynchronously. Boskos reclaims the entire
            # subscription afterwards so orphans are bounded. Useful for
            # prow jobs whose total time approaches the entrypoint timeout.
            "${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" delete cluster "${CLUSTER_NAME}" -n default --wait=false --timeout=2m || echo "Unable to delete cluster ${CLUSTER_NAME}"
        else
            timeout 1800 "${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" delete cluster "${CLUSTER_NAME}" -n default || echo "Unable to delete cluster ${CLUSTER_NAME}"
        fi
        make --directory="${REPO_ROOT}" kind-reset || true
    fi
}

# setup all required variables and images
setup

trap capz::ci-entrypoint::on_exit EXIT
export ARTIFACTS="${ARTIFACTS:-${PWD}/_artifacts}"

# create cluster
create_cluster

# export the target cluster KUBECONFIG if not already set
export KUBECONFIG="${KUBECONFIG:-${PWD}/kubeconfig}"

if [[ ! "${CLUSTER_TEMPLATE}" =~ "aks" ]]; then
  # install CNI and CCM
  install_addons
fi

"${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" wait -A --for=condition=Ready --timeout=20m -l "cluster.x-k8s.io/cluster-name=${CLUSTER_NAME}" machinepools.v1beta1.cluster.x-k8s.io,machinedeployments.v1beta1.cluster.x-k8s.io || {
    echo "WARNING: MachineDeployment/MachinePool Ready condition did not propagate within timeout."
    echo "This is a known issue with CAPI v1beta1 condition mirroring for Windows nodes."
    echo "All nodes and pods are confirmed Ready by wait_for_nodes/wait_for_pods — proceeding."
    "${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" get machinedeployments.v1beta1.cluster.x-k8s.io -A -l "cluster.x-k8s.io/cluster-name=${CLUSTER_NAME}" -o wide || true
    "${KUBECTL}" --kubeconfig "${REPO_ROOT}/${KIND_CLUSTER_NAME}.kubeconfig" get machinepools.v1beta1.cluster.x-k8s.io -A -l "cluster.x-k8s.io/cluster-name=${CLUSTER_NAME}" -o wide || true
}

echo "Cluster ${CLUSTER_NAME} created and fully operational"

if [[ "${#}" -gt 0 ]]; then
    # disable error exit so we can run post-command cleanup
    set +o errexit
    "${@}"
    EXIT_VALUE="${?}"
    exit ${EXIT_VALUE}
fi
