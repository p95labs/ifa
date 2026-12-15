#!/usr/bin/env bash
#
# kind-gpu-attribution-integration.sh — kind end-to-end GPU attribution test.
#
# Validates Step 8C.1: shared-GPU safety and per-workload UUID isolation.
# No physical GPU is required. All device metrics are served by the dynserver
# using synthetic DCGM payloads that are clearly labelled as such.
#
# Scenarios validated
# ───────────────────
# 1 — Exclusive isolation (workload-a and workload-b):
#     Two workloads each annotated with a different GPU UUID.
#     IFA must report distinct per-workload utilisation figures and
#     exclusive_device scope. Without UUID attribution both would report
#     the maximum across the node (the original bug).
#
# 2 — Shared-GPU safety (workload-c and workload-d):
#     Two workloads both annotated with the same GPU UUID (time-slicing).
#     IFA must detect sharing, emit shared_device scope, and withhold
#     GPU utilisation and framebuffer metrics for both workloads.
#     GPU-dependent recommendations must not fire.
#
# 3 — Node observation fallback (workload-e):
#     A workload with no UUID annotation.
#     IFA must fall back to node_observation and report the maximum GPU
#     utilisation across all devices in the DCGM payload.
#
# Test architecture
# ─────────────────
# A single dynserver serves both vLLM and DCGM payloads for all workloads.
# Five stub Kubernetes Deployments (workload-a … workload-e) exist solely
# to supply pod annotations; IFA's watcher reads those annotations to
# determine GPU UUID ownership.  The stub pods serve nothing useful — IFA
# targets are pointed at the dynserver, not at the stub pods.
#
# No GPU hardware, GPU drivers, or NVIDIA device plugin are needed.
# No synthetic metric is claimed as proof of real per-pod GPU utilisation.
#
# Prerequisites (all present on GitHub-hosted ubuntu-latest runners):
#   kind, kubectl, helm, docker, curl, jq
#
# Usage:
#   # CI: images already built and tagged
#   IFA_IMAGE=ifa:integration-test DYNSERVER_IMAGE=dynserver:integration-test \
#       bash scripts/kind-gpu-attribution-integration.sh
#
#   # Local:
#   docker build -t ifa:local -f deploy/docker/Dockerfile .
#   docker build -t dynserver:local -f deploy/docker/Dockerfile.dynserver .
#   IFA_IMAGE=ifa:local DYNSERVER_IMAGE=dynserver:local \
#       bash scripts/kind-gpu-attribution-integration.sh

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# ── Configuration ─────────────────────────────────────────────────────────────
KIND_CLUSTER="${KIND_CLUSTER:-ifa-gpu-attribution}"
KIND_NODE_IMAGE="kindest/node:v1.31.0@sha256:53df588e04085fd41ae12de0c3fe4c72f7013bba32a20e7325357a1ac94ba865"
IFA_IMAGE="${IFA_IMAGE:-ifa:integration-test}"
DYNSERVER_IMAGE="${DYNSERVER_IMAGE:-dynserver:integration-test}"
IFA_NAMESPACE="ifa"
TEST_NAMESPACE="gpu-attr-test"
LOCAL_PORT="${IFA_GPU_LOCAL_PORT:-18083}"
VALUES_FILE="${ROOT}/test/integration/kind-gpu-attribution-values.yaml"
CHART_DIR="${ROOT}/deploy/helm/ifa"
IFA_API="http://localhost:${LOCAL_PORT}"

PF_IFA_PID=""

# ── Cleanup ───────────────────────────────────────────────────────────────────
cleanup() {
    local rc=$?
    if [[ -n "${PF_IFA_PID}" ]] && kill -0 "${PF_IFA_PID}" 2>/dev/null; then
        kill "${PF_IFA_PID}" 2>/dev/null || true
        wait "${PF_IFA_PID}" 2>/dev/null || true
    fi
    echo "==> Deleting kind cluster ${KIND_CLUSTER}"
    kind delete cluster --name "${KIND_CLUSTER}" 2>/dev/null || true
    if [[ ${rc} -ne 0 ]]; then
        echo "==> GPU attribution integration test FAILED (exit ${rc})" >&2
    fi
}
trap cleanup EXIT INT TERM

# ── Prerequisites ─────────────────────────────────────────────────────────────
echo "==> Checking prerequisites"
for cmd in kind kubectl helm docker curl jq; do
    if ! command -v "${cmd}" >/dev/null 2>&1; then
        echo "ERROR: ${cmd} is required but not found in PATH" >&2
        exit 1
    fi
done
for f in "${VALUES_FILE}" "${CHART_DIR}"; do
    if [[ ! -e "${f}" ]]; then
        echo "ERROR: required file/dir not found: ${f}" >&2
        exit 1
    fi
done

# ── Kind cluster ──────────────────────────────────────────────────────────────
echo "==> Creating kind cluster ${KIND_CLUSTER}"
if kind get clusters 2>/dev/null | grep -qx "${KIND_CLUSTER}"; then
    echo "    cluster already exists — deleting it first"
    kind delete cluster --name "${KIND_CLUSTER}"
fi
kind create cluster --name "${KIND_CLUSTER}" --image "${KIND_NODE_IMAGE}" --wait 120s

# ── Load images ───────────────────────────────────────────────────────────────
echo "==> Loading images into kind"
kind load docker-image "${IFA_IMAGE}"       --name "${KIND_CLUSTER}"
kind load docker-image "${DYNSERVER_IMAGE}" --name "${KIND_CLUSTER}"

# ── Namespaces ────────────────────────────────────────────────────────────────
echo "==> Creating namespaces"
kubectl create namespace "${TEST_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace "${IFA_NAMESPACE}"  --dry-run=client -o yaml | kubectl apply -f -

# ── Deploy dynserver ──────────────────────────────────────────────────────────
# The dynserver serves all synthetic DCGM and vLLM payloads.  It is shared
# by all five workloads.  The stub deployments below are separate from this.
echo "==> Deploying dynserver (namespace: ${TEST_NAMESPACE})"
kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: dynserver
  namespace: ${TEST_NAMESPACE}
  labels:
    app: dynserver
spec:
  replicas: 1
  selector:
    matchLabels:
      app: dynserver
  template:
    metadata:
      labels:
        app: dynserver
    spec:
      containers:
        - name: dynserver
          image: ${DYNSERVER_IMAGE}
          imagePullPolicy: Never
          ports:
            - containerPort: 9100
          readinessProbe:
            httpGet:
              path: /healthz
              port: 9100
            initialDelaySeconds: 2
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: dynserver
  namespace: ${TEST_NAMESPACE}
spec:
  selector:
    app: dynserver
  ports:
    - port: 9100
      targetPort: 9100
EOF

kubectl rollout status deployment/dynserver \
    --namespace "${TEST_NAMESPACE}" \
    --timeout=90s

# ── Stub inference workloads ──────────────────────────────────────────────────
# These Deployments exist solely to supply the nvidia.com/gpu.uuids pod
# annotation that IFA's watcher reads.  The pods themselves are idle
# (dynserver image, not contacted by IFA directly).
# The inference.io/runtime=vllm label matches the watcher's label_selector.
#
# workload-a:  GPU-TEST-AAAA  (exclusive, high util)
# workload-b:  GPU-TEST-BBBB  (exclusive, low  util)
# workload-c:  GPU-TEST-SHARED (shared with workload-d → shared_device)
# workload-d:  GPU-TEST-SHARED (shared with workload-c → shared_device)
# workload-e:  no GPU UUID annotation      (→ node_observation fallback)
echo "==> Creating stub inference workloads"
for w in a b c d e; do
    uuid_ann=""
    case "${w}" in
        a) uuid_ann='nvidia.com/gpu.uuids: "GPU-TEST-AAAA"' ;;
        b) uuid_ann='nvidia.com/gpu.uuids: "GPU-TEST-BBBB"' ;;
        c) uuid_ann='nvidia.com/gpu.uuids: "GPU-TEST-SHARED"' ;;
        d) uuid_ann='nvidia.com/gpu.uuids: "GPU-TEST-SHARED"' ;;
        e) uuid_ann="" ;;
    esac

    # Build the annotations block only when non-empty.
    if [[ -n "${uuid_ann}" ]]; then
        ann_block="      annotations:
        ${uuid_ann}"
    else
        ann_block=""
    fi

    kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: workload-${w}
  namespace: ${TEST_NAMESPACE}
  labels:
    inference.io/runtime: vllm
spec:
  replicas: 1
  selector:
    matchLabels:
      app: workload-${w}
  template:
    metadata:
      labels:
        app: workload-${w}
        inference.io/runtime: vllm
${ann_block}
    spec:
      containers:
        - name: stub
          image: ${DYNSERVER_IMAGE}
          imagePullPolicy: Never
          ports:
            - containerPort: 9100
EOF
done

# Wait for stub pods to exist in the cache (Running state not required; the
# watcher reads annotations as soon as pod objects are created).
echo "==> Waiting for stub workload pods to be created"
for w in a b c d e; do
    for attempt in $(seq 1 30); do
        if kubectl get pods -n "${TEST_NAMESPACE}" \
                -l "app=workload-${w}" \
                --no-headers 2>/dev/null | grep -q .; then
            echo "    workload-${w}: pod exists"
            break
        fi
        if [[ ${attempt} -eq 30 ]]; then
            echo "ERROR: workload-${w} pod did not appear within 60s" >&2
            exit 1
        fi
        sleep 2
    done
done

# ── Install IFA ───────────────────────────────────────────────────────────────
echo "==> Installing IFA via Helm (namespace: ${IFA_NAMESPACE})"
helm install ifa "${CHART_DIR}" \
    --namespace "${IFA_NAMESPACE}" \
    --values "${VALUES_FILE}" \
    --wait \
    --timeout 120s

# ── Port-forward IFA ──────────────────────────────────────────────────────────
echo "==> Port-forwarding IFA API to localhost:${LOCAL_PORT}"
kubectl port-forward -n "${IFA_NAMESPACE}" \
    service/ifa "${LOCAL_PORT}:8080" &>/dev/null &
PF_IFA_PID=$!

# Give the port-forward a moment to establish.
sleep 3

# Wait for IFA to report ready (store populated with at least one snapshot).
echo "==> Waiting for IFA to become ready"
for attempt in $(seq 1 40); do
    if curl -fsS "${IFA_API}/api/v1/readyz" >/dev/null 2>&1; then
        echo "    IFA ready"
        break
    fi
    if [[ ${attempt} -eq 40 ]]; then
        echo "ERROR: IFA did not become ready within 80s" >&2
        exit 1
    fi
    sleep 2
done

# ── Helpers ───────────────────────────────────────────────────────────────────

# telemetry_field <workload> <jq-field>
# Returns the field value for the named workload from /api/v1/telemetry.
telemetry_field() {
    local workload="$1" field="$2"
    curl -fsS "${IFA_API}/api/v1/telemetry" \
        | jq -r ".items[] | select(.workload_name==\"${workload}\") | ${field}"
}

# wait_field <workload> <jq-field> <expected-value> [timeout-seconds]
# Polls until the field equals the expected value or the timeout expires.
wait_field() {
    local workload="$1" field="$2" expected="$3" timeout="${4:-120}"
    local deadline=$(( $(date +%s) + timeout ))
    while true; do
        local got
        got=$(telemetry_field "${workload}" "${field}" 2>/dev/null || true)
        if [[ "${got}" == "${expected}" ]]; then
            return 0
        fi
        if [[ $(date +%s) -ge ${deadline} ]]; then
            echo "ERROR: ${workload} ${field}: expected ${expected}, got ${got}" >&2
            return 1
        fi
        sleep 3
    done
}

# assert_eq <actual> <expected> <message>
assert_eq() {
    if [[ "$1" != "$2" ]]; then
        echo "FAIL: $3: expected '$2', got '$1'" >&2
        exit 1
    fi
    echo "    PASS: $3"
}

# assert_null <actual> <message>
assert_null() {
    if [[ "$1" != "null" && "$1" != "" ]]; then
        echo "FAIL: $2: expected null, got '$1'" >&2
        exit 1
    fi
    echo "    PASS: $2"
}

# assert_not_null <actual> <message>
assert_not_null() {
    if [[ "$1" == "null" || "$1" == "" ]]; then
        echo "FAIL: $2: expected non-null, got null" >&2
        exit 1
    fi
    echo "    PASS: $2"
}

# assert_range <value> <min> <max> <message>
assert_range() {
    local v="$1" lo="$2" hi="$3"
    if ! awk "BEGIN { exit (!($v >= $lo && $v <= $hi)) }"; then
        echo "FAIL: $4: ${v} not in [${lo}, ${hi}]" >&2
        exit 1
    fi
    echo "    PASS: $4 (${v} in [${lo}, ${hi}])"
}

# ── Scenario 1: Exclusive GPU isolation ───────────────────────────────────────
echo ""
echo "==> Scenario 1: Exclusive GPU isolation"
echo "    workload-a → GPU-TEST-AAAA (95%); workload-b → GPU-TEST-BBBB (5%)"
echo "    Expected: each workload gets its own device's utilisation at exclusive_device"

echo "    Waiting for workload-a to show exclusive_device scope..."
wait_field "workload-a" ".gpu_attribution_scope" "exclusive_device" 120

echo "    Waiting for workload-b to show exclusive_device scope..."
wait_field "workload-b" ".gpu_attribution_scope" "exclusive_device" 120

scope_a=$(telemetry_field "workload-a" ".gpu_attribution_scope")
scope_b=$(telemetry_field "workload-b" ".gpu_attribution_scope")
util_a=$(telemetry_field "workload-a" ".gpu_utilization_percent")
util_b=$(telemetry_field "workload-b" ".gpu_utilization_percent")

assert_eq "${scope_a}" "exclusive_device" "workload-a scope"
assert_eq "${scope_b}" "exclusive_device" "workload-b scope"
assert_not_null "${util_a}" "workload-a GPU util measured"
assert_not_null "${util_b}" "workload-b GPU util measured"
assert_range "${util_a}" 90 100 "workload-a GPU util ≈95%% (GPU-TEST-AAAA)"
assert_range "${util_b}" 0 10   "workload-b GPU util ≈5%%  (GPU-TEST-BBBB, not 95%%)"

echo ""
echo "    Key correctness check: workload-b must not show workload-a's 95%% utilisation"
if awk "BEGIN { exit (!(${util_b} < 50)) }"; then
    echo "    PASS: workload-b GPU util (${util_b}%%) is below 50%% — no cross-contamination"
else
    echo "FAIL: workload-b GPU util (${util_b}%%) is above 50%% — cross-workload contamination detected" >&2
    exit 1
fi

# ── Scenario 2: Shared GPU safety ─────────────────────────────────────────────
echo ""
echo "==> Scenario 2: Shared GPU safety"
echo "    workload-c and workload-d both → GPU-TEST-SHARED (75%)"
echo "    Expected: shared_device scope, GPU metrics null for both"

echo "    Waiting for workload-c to show shared_device scope..."
wait_field "workload-c" ".gpu_attribution_scope" "shared_device" 120

echo "    Waiting for workload-d to show shared_device scope..."
wait_field "workload-d" ".gpu_attribution_scope" "shared_device" 120

scope_c=$(telemetry_field "workload-c" ".gpu_attribution_scope")
scope_d=$(telemetry_field "workload-d" ".gpu_attribution_scope")
util_c=$(telemetry_field "workload-c" ".gpu_utilization_percent")
util_d=$(telemetry_field "workload-d" ".gpu_utilization_percent")
mem_c=$(telemetry_field  "workload-c" ".gpu_memory_used_percent")
mem_d=$(telemetry_field  "workload-d" ".gpu_memory_used_percent")

assert_eq   "${scope_c}" "shared_device" "workload-c scope"
assert_eq   "${scope_d}" "shared_device" "workload-d scope"
assert_null "${util_c}"  "workload-c GPU util withheld (shared device)"
assert_null "${util_d}"  "workload-d GPU util withheld (shared device)"
assert_null "${mem_c}"   "workload-c GPU memory withheld (shared device)"
assert_null "${mem_d}"   "workload-d GPU memory withheld (shared device)"

echo ""
echo "    Checking that GPU-dependent recommendations do not fire for shared workloads"
# Wait for the sustain window so IFA has had enough history.
sleep 15

recs_c=$(curl -fsS "${IFA_API}/api/v1/recommendations" \
    | jq "[.items[] | select(.workload_name==\"workload-c\") | .code] | \
           map(select(. == \"IFA-CAP-001\" or . == \"IFA-EFF-002\" or . == \"IFA-EFF-003\")) | length")
recs_d=$(curl -fsS "${IFA_API}/api/v1/recommendations" \
    | jq "[.items[] | select(.workload_name==\"workload-d\") | .code] | \
           map(select(. == \"IFA-CAP-001\" or . == \"IFA-EFF-002\" or . == \"IFA-EFF-003\")) | length")

if [[ "${recs_c}" -gt 0 ]]; then
    echo "FAIL: workload-c has ${recs_c} GPU-dependent finding(s) with shared_device scope" >&2
    curl -fsS "${IFA_API}/api/v1/recommendations" \
        | jq "[.items[] | select(.workload_name==\"workload-c\")]" >&2
    exit 1
fi
echo "    PASS: workload-c has no GPU-dependent findings (scope=shared_device)"

if [[ "${recs_d}" -gt 0 ]]; then
    echo "FAIL: workload-d has ${recs_d} GPU-dependent finding(s) with shared_device scope" >&2
    exit 1
fi
echo "    PASS: workload-d has no GPU-dependent findings (scope=shared_device)"

# ── Scenario 3: Node observation fallback ─────────────────────────────────────
echo ""
echo "==> Scenario 3: Node observation fallback"
echo "    workload-e — no UUID annotation → node_observation, util=max(95%%,5%%)=95%%"

echo "    Waiting for workload-e telemetry..."
wait_field "workload-e" ".gpu_attribution_scope" "node_observation" 120

scope_e=$(telemetry_field "workload-e" ".gpu_attribution_scope")
util_e=$(telemetry_field  "workload-e" ".gpu_utilization_percent")

assert_eq       "${scope_e}" "node_observation" "workload-e scope"
assert_not_null "${util_e}"  "workload-e GPU util measured (node-level)"
assert_range    "${util_e}" 90 100 "workload-e GPU util ≈95%% (max across node)"

# ── Summary ───────────────────────────────────────────────────────────────────
echo ""
echo "════════════════════════════════════════════════════════════════"
echo " GPU attribution integration test PASSED"
echo " Scenario 1: exclusive_device — workload-a ${util_a}%%, workload-b ${util_b}%%"
echo "             Cross-workload contamination: none"
echo " Scenario 2: shared_device   — GPU metrics withheld for c and d"
echo "             GPU-dependent recommendations: absent"
echo " Scenario 3: node_observation — workload-e ${util_e}%%"
echo ""
echo " NOTE: All GPU metrics are synthetic dynserver payloads."
echo "       These results do not validate real GPU hardware behaviour."
echo "════════════════════════════════════════════════════════════════"
