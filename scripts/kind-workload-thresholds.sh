#!/usr/bin/env bash
#
# kind-workload-thresholds.sh — integration test for per-workload threshold overrides.
#
# Two logical workloads point at the same vLLM fixture (TTFT p95 ≈ 32 s):
#
#   inference/vllm-fixture          — global thresholds (ttft_p95_ms=1000)
#                                     IFA-LAT-002 MUST fire (32 000 ms > 1 000 ms)
#
#   inference/vllm-fixture-override — per-workload override (ttft_p95_ms=50000)
#                                     IFA-LAT-002 MUST NOT fire (32 000 ms < 50 000 ms)
#
# The second workload is backed by the same busybox httpd pod but reached
# through a second Kubernetes Service with a different name, so IFA stores it
# under a different namespace/workload key and applies the matching override.
#
# Prerequisites: kind, kubectl, helm, docker, curl, jq

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

KIND_CLUSTER="${KIND_CLUSTER:-ifa-wt-integration}"
KIND_NODE_IMAGE="kindest/node:v1.31.0@sha256:53df588e04085fd41ae12de0c3fe4c72f7013bba32a20e7325357a1ac94ba865"
IFA_IMAGE="${IFA_IMAGE:-ifa:integration-test}"
BUSYBOX_IMAGE="busybox-fixture:1.36"
IFA_NAMESPACE="ifa"
FIXTURE_NAMESPACE="inference"
LOCAL_PORT="${IFA_LOCAL_PORT:-18083}"
FIXTURE_PATH="${ROOT}/internal/runtime/vllm/testdata/vllm_v1_queued.txt"
VALUES_FILE="${ROOT}/test/integration/kind-workload-thresholds-values.yaml"
CHART_DIR="${ROOT}/deploy/helm/ifa"
IFA_API="http://localhost:${LOCAL_PORT}"

PF_PID=""

cleanup() {
    local rc=$?
    if [[ -n "${PF_PID}" ]] && kill -0 "${PF_PID}" 2>/dev/null; then
        kill "${PF_PID}" 2>/dev/null || true
        wait "${PF_PID}" 2>/dev/null || true
    fi
    if kind get clusters 2>/dev/null | grep -q "^${KIND_CLUSTER}$"; then
        kind delete cluster --name "${KIND_CLUSTER}" 2>/dev/null || true
    fi
    exit "${rc}"
}
trap cleanup EXIT INT TERM

log() { echo "[$(date -u +%H:%M:%S)] $*"; }

# ── Create cluster ────────────────────────────────────────────────────────────
log "Creating kind cluster ${KIND_CLUSTER}"
kind create cluster \
    --name "${KIND_CLUSTER}" \
    --image "${KIND_NODE_IMAGE}" \
    --wait 120s

# ── Build busybox fixture image ───────────────────────────────────────────────
log "Building busybox fixture image"
FIXTURE_DIR="$(mktemp -d)"
mkdir -p "${FIXTURE_DIR}/www"
cp "${FIXTURE_PATH}" "${FIXTURE_DIR}/www/metrics"
cat > "${FIXTURE_DIR}/Dockerfile" << 'EOF'
FROM busybox:1.36
COPY www /www
WORKDIR /www
EXPOSE 9090
CMD ["httpd", "-f", "-p", "9090", "-h", "/www"]
EOF
docker build --platform linux/amd64 -t "${BUSYBOX_IMAGE}" "${FIXTURE_DIR}"

# ── Load images into kind ──────────────────────────────────────────────────────
log "Loading images into kind"
kind load docker-image --name "${KIND_CLUSTER}" "${IFA_IMAGE}"
kind load docker-image --name "${KIND_CLUSTER}" "${BUSYBOX_IMAGE}"

# ── Create namespaces ─────────────────────────────────────────────────────────
kubectl --context "kind-${KIND_CLUSTER}" create namespace "${FIXTURE_NAMESPACE}" --dry-run=client -o yaml | kubectl --context "kind-${KIND_CLUSTER}" apply -f -

# ── Deploy fixture pod + two Services ────────────────────────────────────────
log "Deploying fixture"
kubectl --context "kind-${KIND_CLUSTER}" apply -f - << EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: vllm-fixture
  namespace: ${FIXTURE_NAMESPACE}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: vllm-fixture
  template:
    metadata:
      labels:
        app: vllm-fixture
    spec:
      containers:
        - name: httpd
          image: ${BUSYBOX_IMAGE}
          imagePullPolicy: Never
          ports:
            - containerPort: 9090
---
apiVersion: v1
kind: Service
metadata:
  name: vllm-fixture
  namespace: ${FIXTURE_NAMESPACE}
spec:
  selector:
    app: vllm-fixture
  ports:
    - port: 9090
      targetPort: 9090
---
apiVersion: v1
kind: Service
metadata:
  name: vllm-fixture-override
  namespace: ${FIXTURE_NAMESPACE}
spec:
  selector:
    app: vllm-fixture
  ports:
    - port: 9090
      targetPort: 9090
EOF

kubectl --context "kind-${KIND_CLUSTER}" -n "${FIXTURE_NAMESPACE}" rollout status deployment/vllm-fixture --timeout=60s

# ── Deploy IFA via Helm ───────────────────────────────────────────────────────
log "Deploying IFA with per-workload threshold override"
kubectl --context "kind-${KIND_CLUSTER}" create namespace "${IFA_NAMESPACE}" --dry-run=client -o yaml | kubectl --context "kind-${KIND_CLUSTER}" apply -f -

helm install ifa "${CHART_DIR}" \
    --kube-context "kind-${KIND_CLUSTER}" \
    --namespace "${IFA_NAMESPACE}" \
    --values "${VALUES_FILE}" \
    --wait \
    --timeout 90s

# ── Port-forward ──────────────────────────────────────────────────────────────
log "Starting port-forward on :${LOCAL_PORT}"
kubectl --context "kind-${KIND_CLUSTER}" -n "${IFA_NAMESPACE}" \
    port-forward svc/ifa "${LOCAL_PORT}:8080" &
PF_PID=$!
sleep 3

# ── Wait for /api/v1/readyz ───────────────────────────────────────────────────
log "Waiting for IFA to become ready"
for i in $(seq 1 60); do
    if curl -fsS "${IFA_API}/api/v1/readyz" >/dev/null 2>&1; then
        log "IFA is ready after ${i}s"
        break
    fi
    sleep 1
done
curl -fsS "${IFA_API}/api/v1/readyz" >/dev/null || { log "IFA never became ready"; exit 1; }

# ── Wait for findings to stabilise ───────────────────────────────────────────
# sustain_for=10s, interval=5s — after 15 s the window is fully populated.
log "Waiting 30 s for findings to stabilise"
sleep 30

# ── Assert per-workload thresholds ────────────────────────────────────────────
RECS=$(curl -fsS "${IFA_API}/api/v1/recommendations")
log "Recommendations: $(echo "${RECS}" | jq -c '.count, [.items[].code]')"

# 1. IFA-LAT-002 fires for inference/vllm-fixture (global threshold = 1 000 ms)
FIXTURE_LAT=$(echo "${RECS}" | jq -r '[.items[] | select(.workload_name=="vllm-fixture" and .namespace=="inference" and (.code=="IFA-LAT-001" or .code=="IFA-LAT-002"))] | length')
if [ "${FIXTURE_LAT}" -lt 1 ]; then
    log "FAIL: expected IFA-LAT-001 or IFA-LAT-002 for inference/vllm-fixture (global ttft_p95_ms=1000), got ${FIXTURE_LAT}"
    echo "${RECS}" | jq .
    exit 1
fi
log "✓ TTFT finding fires for inference/vllm-fixture with global threshold"

# 2. No TTFT finding for inference/vllm-fixture-override (ttft_p95_ms=50 000 ms)
OVERRIDE_LAT=$(echo "${RECS}" | jq -r '[.items[] | select(.workload_name=="vllm-fixture-override" and .namespace=="inference" and (.code=="IFA-LAT-001" or .code=="IFA-LAT-002"))] | length')
if [ "${OVERRIDE_LAT}" -gt 0 ]; then
    log "FAIL: expected NO TTFT finding for inference/vllm-fixture-override (override ttft_p95_ms=50000), got ${OVERRIDE_LAT}"
    echo "${RECS}" | jq .
    exit 1
fi
log "✓ No TTFT finding for inference/vllm-fixture-override with raised threshold"

# 3. /api/v1/rules exposes the workload override in the response
RULES=$(curl -fsS "${IFA_API}/api/v1/rules")
OVERRIDE_COUNT=$(echo "${RULES}" | jq '.workload_overrides | length')
if [ "${OVERRIDE_COUNT}" -lt 1 ]; then
    log "FAIL: /api/v1/rules.workload_overrides is empty, expected at least 1"
    echo "${RULES}" | jq .workload_overrides
    exit 1
fi
OVERRIDE_TTFT=$(echo "${RULES}" | jq -r '.workload_overrides[] | select(.workload=="vllm-fixture-override") | .thresholds.ttft_p95_ms')
if [ "${OVERRIDE_TTFT}" != "50000" ]; then
    log "FAIL: /api/v1/rules workload_override ttft_p95_ms=${OVERRIDE_TTFT}, want 50000"
    exit 1
fi
log "✓ /api/v1/rules exposes per-workload override with ttft_p95_ms=50000"

log "All per-workload threshold integration checks passed"
