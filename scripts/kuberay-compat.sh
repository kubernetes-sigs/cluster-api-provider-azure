#!/bin/bash

# Copyright 2026 The Kubernetes Authors.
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

# Runs the upstream KubeRay e2e suites (the jobs in kuberay-project/kuberay
# .buildkite/test-e2e.yml) against the cluster in KUBECONFIG, using the released
# kuberay-operator Helm chart. Writes one JUnit file per suite to ARTIFACTS and
# exits non-zero if any suite fails.
#
# KUBERAY_COMPAT_KUBERAY_VERSION must be a released KubeRay version (e.g. 1.7.0): the script clones
# tag v<version> for the tests and installs that version of the published chart. This doesn't work
# against KubeRay master or other branches, which have no matching tag or published chart.
#
# Called by the [KubeRay-Compat] e2e spec (test/e2e/azure_kuberay_compat.go). It can
# also be run directly against an existing cluster:
#   KUBECONFIG=<path> KUBERAY_COMPAT_KUBERAY_VERSION=1.7.0 \
#   KUBERAY_COMPAT_RAY_IMAGE=rayproject/ray:2.58.0 ./scripts/kuberay-compat.sh
#
# The operator's feature gates come from scripts/kuberay-compat-values/v<major.minor>.yaml, which
# copies the gates upstream CI enables for that release, or from the chart's defaults if there's no
# file for the version. Set KUBERAY_COMPAT_FEATURE_GATES to a comma-separated list of Name or
# Name=true|false to replace the whole feature gate list for one run. On Kubernetes 1.34,
# SidecarSubmitterRestart is forced off with a warning if enabled directly or via AllAlpha,
# even if KUBERAY_COMPAT_FEATURE_GATES enables it, because KubeRay requires 1.35+ for that gate.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

: "${KUBECONFIG:?KUBECONFIG must point at the cluster to test}"
KUBERAY_VERSION="${KUBERAY_COMPAT_KUBERAY_VERSION:?KUBERAY_COMPAT_KUBERAY_VERSION must be set to a released KubeRay version, e.g. 1.7.0}"
RAY_IMAGE="${KUBERAY_COMPAT_RAY_IMAGE:-}"
SUITES="${KUBERAY_COMPAT_SUITES:-}"
FEATURE_GATES="${KUBERAY_COMPAT_FEATURE_GATES:-}"
ARTIFACTS="${ARTIFACTS:-${REPO_ROOT}/_artifacts}"
LOG_DIR="${KUBERAY_COMPAT_LOG_DIR:-${ARTIFACTS}/kuberay-compat}"
KUBERAY_REPO="${KUBERAY_COMPAT_REPO:-https://github.com/kuberay-project/kuberay.git}"
KUBERAY_HELM_REPO="${KUBERAY_COMPAT_HELM_REPO:-https://ray-project.github.io/kuberay-helm/}"
OPERATOR_NAMESPACE="default"

# Upstream CI enables alpha feature gates through its kustomize overlay, and its Helm test values
# don't always match it. Install with a checked-in copy of the CI gate list for this minor version.
# When adding a v<major.minor>.yaml, copy the gates from that tag's
# ray-operator/config/overlays/test-overrides/deployment-override.yaml and any related settings
# (e.g. nodeEventForwarder) from its .buildkite/values-kuberay-operator-override.yaml.
# Versions without a checked-in file (e.g. a new release or RC) install with the chart's default
# gates, so gate-dependent tests may fail; set KUBERAY_COMPAT_FEATURE_GATES to the full gate list
# for those jobs. On Kubernetes 1.34, the gate list is rewritten with SidecarSubmitterRestart off
# (see below); other gates and settings are unchanged.
VALUES_FILE="${REPO_ROOT}/scripts/kuberay-compat-values/v$(cut -d. -f1,2 <<<"${KUBERAY_VERSION}").yaml"

# Helm replaces lists from later values files, so this replaces the whole featureGates list from
# VALUES_FILE, or the chart's defaults if there's no file.
GATE_VALUES=""
if [[ -n "${FEATURE_GATES}" ]]; then
  GATE_VALUES="featureGates:"
  IFS=',' read -r -a gates <<<"${FEATURE_GATES}"
  for gate in "${gates[@]}"; do
    name="${gate%%=*}"
    enabled=true
    [[ "${gate}" == *=* ]] && enabled="${gate#*=}"
    if [[ ! "${name}" =~ ^[A-Za-z0-9]+$ || ! "${enabled}" =~ ^(true|false)$ ]]; then
      echo "Invalid feature gate '${gate}' in KUBERAY_COMPAT_FEATURE_GATES; use Name or Name=true|false" >&2
      exit 1
    fi
    GATE_VALUES+=$'\n'"  - name: ${name}"$'\n'"    enabled: ${enabled}"
  done
fi

# name|go test timeout|go test args, mirroring the jobs in .buildkite/test-e2e.yml at v1.7.x.
# Upstream runs every job on its own Kind cluster; here all suites share one cluster, so
# "raycluster" skips the TLS tests that "mtls" runs once cert-manager is installed.
# "rayjob" skips four SidecarMode subtests on AKS:
#   - the submitter restart test stops the container with `docker exec <kind-node> crictl`, which only works on Kind.
#   - the SidecarMode retry test races https://github.com/kuberay-project/kuberay/issues/4945: when a retry's
#     submitter fails before its RayCluster is Ready, the RayJob stays in Initializing until the test times out.
#   - the failing-job and auth-token tests can hit the same #4945 deadlock: their short jobs often finish only
#     seconds after the worker becomes Ready, and when the submitter exits first the RayCluster never becomes Ready.
#     With SidecarSubmitterRestart enabled, the submitter exits 0 even when the Ray job failed.
# "rayservice" skips TestRayServiceRayClusterDeletionDelaySeconds: the operator starts the 10s deletion delay
# when it promotes the new cluster, but the test starts its 10s Consistently window only after it observes the
# switch, so it fails whenever the operator deletes the old cluster promptly.
ALL_SUITES=(
  "raycluster|30m|-skip TLS ./test/e2e"
  "rayjob|60m|-skip ^TestRayJobSidecarMode$/^RayJob_Sidecar_Mode_should_restart_submitter_container_on_non-zero_exit$|^TestRayJobRetry$/^Failing_RayJob_with_SidecarMode_submission_mode$|^TestRayJobSidecarMode$/^Failing_RayJob_without_cluster_shutdown_after_finished$|^TestRayJobSidecarMode$/^Successful_RayJob_in_Sidecar_mode_with_auth_token$ ./test/e2erayjob"
  "rayservice|30m|-skip Suspend|^TestRayServiceRayClusterDeletionDelaySeconds$ ./test/e2erayservice"
  "rayservice-suspend|30m|-run Suspend ./test/e2erayservice"
  "autoscaler-part1|60m|./test/e2eautoscaler/raycluster_autoscaler_test.go ./test/e2eautoscaler/support.go"
  "autoscaler-part2|60m|./test/e2eautoscaler/raycluster_autoscaler_part2_test.go ./test/e2eautoscaler/support.go"
  "mtls|30m|-run TLS ./test/e2e"
  "raycronjob|40m|./test/e2eraycronjob"
)

suite_selected() {
  [[ -z "${SUITES}" || ",${SUITES}," == *",$1,"* ]]
}

selected=()
for entry in "${ALL_SUITES[@]}"; do
  if suite_selected "${entry%%|*}"; then
    selected+=("${entry}")
  fi
done
if [[ -n "${SUITES}" ]]; then
  known_suites=$(printf '%s\n' "${ALL_SUITES[@]}" | cut -d'|' -f1 | paste -sd, -)
  IFS=',' read -r -a requested <<<"${SUITES}"
  for name in "${requested[@]}"; do
    known=false
    for entry in "${ALL_SUITES[@]}"; do
      if [[ "${name}" == "${entry%%|*}" ]]; then
        known=true
        break
      fi
    done
    if [[ "${known}" == false ]]; then
      echo "Unknown suite '${name}' in KUBERAY_COMPAT_SUITES; known suites: ${known_suites}" >&2
      exit 1
    fi
  done
fi

make --directory="${REPO_ROOT}" kubectl helm gotestsum yq
export PATH="${REPO_ROOT}/hack/tools/bin:${PATH}"

WORK_DIR="$(mktemp -d)"
mkdir -p "${ARTIFACTS}" "${LOG_DIR}"

collect_logs() {
  kubectl logs --namespace "${OPERATOR_NAMESPACE}" deployment/kuberay-operator --all-containers --tail=-1 > "${LOG_DIR}/kuberay-operator.log" 2>&1 || true
  kubectl get pods --all-namespaces -o wide > "${LOG_DIR}/pods.txt" 2>&1 || true
  rm -rf "${WORK_DIR}"
}
trap collect_logs EXIT

# Upstream tests delete their test-ns-* namespaces in t.Cleanup, which doesn't run when a suite
# hits its go test timeout or panics. Save what was left behind, then delete it so crash-looping
# Ray pods don't take capacity from the next suite. Only namespaces that didn't exist before the
# suite started are deleted, so running against an existing cluster leaves other test-ns-* alone.
# list_test_namespaces fails if kubectl fails, so a missed listing never makes old namespaces look new.
list_test_namespaces() {
  local names
  names=$(kubectl get namespaces -o jsonpath='{range .items[?(@.status.phase=="Active")]}{.metadata.name}{"\n"}{end}') || return 1
  grep '^test-ns-' <<<"${names}" | sort || true
}

cleanup_test_namespaces() {
  local dir=$1 before=$2 current leftovers ns
  if ! current=$(list_test_namespaces); then
    echo "Warning: could not list namespaces; skipping namespace cleanup"
    return 0
  fi
  leftovers=$(comm -13 <(printf '%s\n' "${before}") <(printf '%s\n' "${current}"))
  [[ -z "${leftovers}" ]] && return 0
  for ns in ${leftovers}; do
    echo "Deleting leftover namespace ${ns}"
    {
      kubectl get rayclusters,rayjobs,rayservices,pods --namespace "${ns}" -o wide
      kubectl describe pods --namespace "${ns}"
      kubectl get events --namespace "${ns}" --sort-by=.lastTimestamp
    } > "${dir}/leftover-${ns}.txt" 2>&1 || true
  done
  # shellcheck disable=SC2086 # leftovers holds one namespace name per line
  kubectl delete namespace ${leftovers} --timeout=10m || echo "Warning: leftover namespaces were not fully deleted"
}

echo "KubeRay ${KUBERAY_VERSION}, Ray image ${RAY_IMAGE:-<upstream default>}, suites: $(printf '%s\n' "${selected[@]}" | cut -d'|' -f1 | paste -sd, -)"
KUBERNETES_VERSION=$(kubectl version -o yaml)
printf '%s\n' "${KUBERNETES_VERSION}"
KUBERNETES_MINOR=$(yq -er '.serverVersion.minor | tostring | select(test("^[0-9]+\\+?$"))' <<<"${KUBERNETES_VERSION}")

# KubeRay exits at startup if SidecarSubmitterRestart is enabled on Kubernetes older than 1.35.
# This suite doesn't test below 1.34, so only 1.34 (minor "34" or "34+") needs the override.
# Helm replaces lists, so rewrite the whole effective featureGates list with only that gate off.
if [[ "${KUBERNETES_MINOR}" =~ ^34\+?$ ]]; then
  gate_list="${GATE_VALUES}"
  if [[ -z "${gate_list}" && -f "${VALUES_FILE}" ]]; then
    gate_list=$(yq '{"featureGates": (.featureGates // [])}' "${VALUES_FILE}")
  fi
  if [[ -z "${gate_list}" ]]; then
    gate_list="featureGates: []"
  fi
  has_sidecar_gate=$(yq '.featureGates | any_c(.name == "SidecarSubmitterRestart")' <<<"${gate_list}")
  sidecar_enabled=$(yq '.featureGates | any_c(.name == "SidecarSubmitterRestart" and .enabled == true)' <<<"${gate_list}")
  all_alpha_enabled=$(yq '.featureGates | any_c(.name == "AllAlpha" and .enabled == true)' <<<"${gate_list}")
  if [[ "${sidecar_enabled}" == true || ( "${has_sidecar_gate}" == false && "${all_alpha_enabled}" == true ) ]]; then
    echo "Warning: disabling SidecarSubmitterRestart; KubeRay requires Kubernetes 1.35+ for it"
    if [[ "${has_sidecar_gate}" == true ]]; then
      GATE_VALUES=$(yq '(.featureGates[] | select(.name == "SidecarSubmitterRestart") | .enabled) = false' <<<"${gate_list}")
    else
      GATE_VALUES=$(yq '.featureGates += [{"name": "SidecarSubmitterRestart", "enabled": false}]' <<<"${gate_list}")
    fi
  fi
fi

git clone --quiet --depth 1 --branch "v${KUBERAY_VERSION}" "${KUBERAY_REPO}" "${WORK_DIR}/kuberay"
SRC="${WORK_DIR}/kuberay/ray-operator"

# Upstream installs cert-manager before the operator for the mTLS job.
if suite_selected mtls; then
  make --directory="${SRC}" certmanager
fi

helm_values=()
if [[ -f "${VALUES_FILE}" ]]; then
  helm_values+=(--values "${VALUES_FILE}")
elif [[ -n "${GATE_VALUES}" ]]; then
  echo "Warning: no ${VALUES_FILE#"${REPO_ROOT}/"}; using only KUBERAY_COMPAT_FEATURE_GATES"
else
  echo "Warning: no ${VALUES_FILE#"${REPO_ROOT}/"}; using the chart's default feature gates"
fi
if [[ -n "${GATE_VALUES}" ]]; then
  printf '%s\n' "${GATE_VALUES}" > "${WORK_DIR}/feature-gates.yaml"
  helm_values+=(--values "${WORK_DIR}/feature-gates.yaml")
fi

helm upgrade --install kuberay-operator kuberay-operator \
  --repo "${KUBERAY_HELM_REPO}" \
  --version "${KUBERAY_VERSION}" \
  --namespace "${OPERATOR_NAMESPACE}" \
  ${helm_values[@]+"${helm_values[@]}"} \
  --wait --timeout 10m

# TestRayJobSidecarMode finds the operator by this Deployment label. Upstream's kustomize
# deploy sets it, but the Helm chart only puts it on the pod template.
kubectl label deployment kuberay-operator --namespace "${OPERATOR_NAMESPACE}" \
  app.kubernetes.io/component=kuberay-operator --overwrite

if [[ -n "${RAY_IMAGE}" ]]; then
  export KUBERAY_TEST_RAY_IMAGE="${RAY_IMAGE}"
  ray_tag="${RAY_IMAGE##*:}"
  export KUBERAY_TEST_RAY_VERSION="${KUBERAY_COMPAT_RAY_VERSION:-${ray_tag%%-*}}"

  # Pull the multi-GB Ray image onto every node up front so the first test in each suite
  # doesn't spend its (Kind-tuned) timeouts on the image pull.
  kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: kuberay-compat-prepull
  namespace: ${OPERATOR_NAMESPACE}
spec:
  selector:
    matchLabels:
      app: kuberay-compat-prepull
  template:
    metadata:
      labels:
        app: kuberay-compat-prepull
    spec:
      initContainers:
      - name: pull
        image: ${RAY_IMAGE}
        command: ["true"]
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.10
EOF
  kubectl rollout status --namespace "${OPERATOR_NAMESPACE}" daemonset/kuberay-compat-prepull --timeout=20m
  kubectl delete --namespace "${OPERATOR_NAMESPACE}" daemonset/kuberay-compat-prepull
fi

failed=()
for entry in "${selected[@]}"; do
  IFS='|' read -r name timeout args <<<"${entry}"
  suite_log_dir="${LOG_DIR}/${name}"
  mkdir -p "${suite_log_dir}"
  snapshot_ok=true
  existing_test_namespaces=$(list_test_namespaces) || snapshot_ok=false
  echo "--- Running KubeRay suite ${name}: go test -timeout ${timeout} ${args}"
  # shellcheck disable=SC2086 # args holds multiple go test arguments
  if ! (cd "${SRC}" &&
    KUBERAY_TEST_OUTPUT_DIR="${suite_log_dir}" \
    KUBERAY_TEST_TIMEOUT_SHORT="${KUBERAY_TEST_TIMEOUT_SHORT:-1m}" \
    KUBERAY_TEST_TIMEOUT_MEDIUM="${KUBERAY_TEST_TIMEOUT_MEDIUM:-5m}" \
    KUBERAY_TEST_TIMEOUT_LONG="${KUBERAY_TEST_TIMEOUT_LONG:-10m}" \
    gotestsum --format testname \
      --junitfile "${ARTIFACTS}/junit.kuberay-compat.${name}.xml" \
      --jsonfile "${suite_log_dir}/gotest.json" \
      -- -count=1 -timeout "${timeout}" ${args}); then
    failed+=("${name}")
  fi
  if [[ "${snapshot_ok}" == true ]]; then
    cleanup_test_namespaces "${suite_log_dir}" "${existing_test_namespaces}"
  else
    echo "Warning: could not list namespaces before suite ${name}; skipping namespace cleanup"
  fi
done

if [[ -n "${failed[*]-}" ]]; then
  echo "KubeRay suites failed: ${failed[*]}"
  exit 1
fi
echo "All KubeRay suites passed"
