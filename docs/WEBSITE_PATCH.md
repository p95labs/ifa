# Website patch — p95labs.com

Re-audited 2026-10-22 against the live site and the verified release `v0.2.0-alpha.1`.

This file lists every change needed, page by page, as exact find→replace pairs.
Nothing else on the site needs changing — the home-page validation ledger,
live-validation tables, "What broke" account, and DCGM lag section are all accurate.

---

## How to apply

For each page, open the file in your Vercel source, find the **Current text** block (copy it
exactly as shown, including surrounding context), and replace it with the **Replace with** block.
Nothing outside those blocks should change.

---

## Page 1 — Home page (`/`)

### Fix 1 — Broken rule-family links (7 links, rule taxonomy table)

All seven family links in the rule taxonomy table point to `internal/rules/<family>` which does not
exist. All 19 rules live in one file: `internal/recommender/rules.go`.

Replace every occurrence of this URL pattern in the rule-taxonomy table:

```
https://github.com/p95labs/ifa/tree/main/internal/rules/capacity
https://github.com/p95labs/ifa/tree/main/internal/rules/errors
https://github.com/p95labs/ifa/tree/main/internal/rules/kv
https://github.com/p95labs/ifa/tree/main/internal/rules/scaling
https://github.com/p95labs/ifa/tree/main/internal/rules/latency
https://github.com/p95labs/ifa/tree/main/internal/rules/observability
https://github.com/p95labs/ifa/tree/main/internal/rules/efficiency
```

Replace all seven with the same target — the actual file:

```
https://github.com/p95labs/ifa/blob/main/internal/recommender/rules.go
```

This affects the seven family rows in the taxonomy table and the five highlighted-rule cards
(IFA-CAP-001, IFA-CAP-002, IFA-LAT-001, IFA-LAT-002, IFA-KV-001) below it.

---

### Fix 2 — Broken "What broke" watcher link

**Current text (in the "What broke, and why" section):**
```
[internal/kubewatch]
```
linking to:
```
https://github.com/p95labs/ifa/tree/main/internal/kubewatch
```

**Replace with:**
```
[internal/k8s/watcher.go]
```
linking to:
```
https://github.com/p95labs/ifa/blob/main/internal/k8s/watcher.go
```

---

### Fix 3 — Install-into-a-cluster version reference

**Current text:**
```
The published image is ghcr.io/p95labs/ifa, tagged 0.1.0-alpha.1 with no v prefix,
even though the git tag has one.
```

**Replace with:**
```
The published image is ghcr.io/p95labs/ifa, tagged 0.2.0-alpha.1 with no v prefix,
even though the git tag has one.
```

---

### Fix 4 — Navigation bar release link text

**Current text (nav bar, top right):**
```
v0.1.0-alpha.1
```

**Replace with:**
```
v0.2.0-alpha.1
```

---

### Fix 5 — Footer release reference

**Current text (footer, bottom line):**
```
Solo-built · pre-users · alpha · v0.1.0-alpha.1
```

**Replace with:**
```
Solo-built · pre-users · alpha · v0.2.0-alpha.1
```

---

### Fix 6 — Footer rule taxonomy link

**Current text (footer Source section):**
```
Rule taxonomy  →  https://github.com/p95labs/ifa/tree/main/internal/rules
```

**Replace with:**
```
Rule taxonomy  →  https://github.com/p95labs/ifa/blob/main/internal/recommender/rules.go
```

---

## Page 2 — Technical overview (`/technical-overview`)

### Fix 1 — "Current status" block is wrong about GPU validation

**Current text:**
```
The vLLM and Triton adapters are both validated against live CPU-backed deployments, and the full
Kubernetes path is validated end to end in CI against a real cluster. The next milestone is
GPU-backed validation for either runtime — currently unvalidated.
```

**Replace with:**
```
The vLLM and Triton adapters are both validated against live CPU-backed deployments, and the full
Kubernetes path is validated end to end in CI against a real cluster. The vLLM adapter and DCGM
adapter have also been validated on an NVIDIA L4 under KV-cache exhaustion. GPU-backed Triton
and NVIDIA's own dcgm-exporter image remain unvalidated.
```

---

### Fix 2 — "Store" pipeline step describes storage model wrong

**Current text:**
```
Parsed telemetry is written to TimescaleDB, or an in-memory store when no database is configured.
```

**Replace with:**
```
Parsed telemetry is stored in-memory. When TimescaleDB is configured it also receives a copy as
an additional historical sink — the in-memory store is always present and is not a fallback.
```

---

### Fix 3 — Repository structure: "In-memory fallback store" label is wrong

**Current text (in the repository structure list):**
```
In-memory fallback store
```

**Replace with:**
```
In-memory store
```

---

### Fix 4 — Webhook alerting is absent from the pipeline and repository structure

After the **Serve** step (step 6) in the pipeline, add a new step 7:

```
7

Alert

When a webhook URL is configured, state-transition notifications are delivered outbound — firing,
escalation, resolution, and suppression. Delivery uses a bounded queue and retries. This is an
alert-delivery integration, not a routing or escalation platform.
```

In the repository structure list, after the `ifa CLI` line, add:

```
›Webhook alerting (outbound delivery, bounded queue, deduplication)
```

---

### Fix 5 — "No outbound connections" claim needs webhook caveat

**Current text:**
```
ifa makes no outbound connections of its own: no licence check, no usage telemetry, no update check,
no crash reporting. The only things that need to cross the boundary are the container image and the
Helm chart. scripts/package-offline.sh mirrors both for transfer, and docs/DEPLOYMENT.md documents
the full procedure.
```

**Replace with:**
```
ifa makes no passive outbound connections: no licence check, no usage telemetry, no update check,
no crash reporting. The one intentional outbound path is webhook alerting — when
IFA_ALERTING_WEBHOOK_URL is set, ifa sends state-transition notifications to that endpoint. In
air-gapped deployments, leave that variable unset. The only things that need to cross the
boundary for installation are the container image and the Helm chart.
scripts/package-offline.sh mirrors both for transfer, and docs/DEPLOYMENT.md documents the full
procedure.
```

---

### Fix 6 — Navigation bar and footer version references

Same as Home page Fix 4 and Fix 5 — change `v0.1.0-alpha.1` → `v0.2.0-alpha.1` in the nav bar
and the footer line.

---

### Fix 7 — Footer rule taxonomy link

Same as Home page Fix 6 — point the "Rule taxonomy" footer link to
`https://github.com/p95labs/ifa/blob/main/internal/recommender/rules.go`.

---

## Page 3 — Security (`/security`)

### Fix 1 — Data handling: storage model described wrong

**Current text:**
```
Telemetry is stored in TimescaleDB when configured, or an in-memory store otherwise; neither has
an integration test yet.
```

**Replace with:**
```
Telemetry is stored in-memory; TimescaleDB is an optional additional sink when configured.
Neither the TimescaleDB integration nor multi-scrape dynamic evaluation has an integration test yet.
```

---

### Fix 2 — "No outbound connections" claim needs webhook caveat

**Current text:**
```
ifa makes no outbound connections of its own: no licence check, no usage telemetry, no update check,
no crash reporting. The only things that need to cross the boundary are the container image and the
Helm chart. scripts/package-offline.sh mirrors both for transfer, and docs/DEPLOYMENT.md documents
the full procedure.
```

**Replace with:**
```
ifa makes no passive outbound connections: no licence check, no usage telemetry, no update check,
no crash reporting. The one intentional outbound path is webhook alerting — when
IFA_ALERTING_WEBHOOK_URL is set, ifa sends state-transition notifications to that endpoint. In
air-gapped deployments, leave that variable unset. The only things that need to cross the
boundary for installation are the container image and the Helm chart.
scripts/package-offline.sh mirrors both for transfer, and docs/DEPLOYMENT.md documents the full
procedure.
```

---

### Fix 3 — Current stage version reference

**Current text:**
```
An alpha release, v0.1.0-alpha.1, is published — the container image is public and a default helm
install resolves.
```

**Replace with:**
```
An alpha release, v0.2.0-alpha.1, is published — the container image is public and a default helm
install resolves.
```

---

### Fix 4 — Navigation bar and footer version references

Same as Home page Fix 4 and Fix 5 — change `v0.1.0-alpha.1` → `v0.2.0-alpha.1`.

---

### Fix 5 — Footer rule taxonomy link

Same as Home page Fix 6 — point the "Rule taxonomy" footer link to
`https://github.com/p95labs/ifa/blob/main/internal/recommender/rules.go`.

---

## What is already accurate — do not change

These claims on the live site are correct and should be left alone:

- Home-page validation ledger rows (vLLM, Kubernetes, Rule engine, Triton, DCGM, High KV-cache
  pressure, Counter-rate/queue-growth, TimescaleDB) — all accurate.
- Live-validation tables for vLLM CPU, vLLM L4, Triton CPU, and Kubernetes — all accurate.
- DCGM refresh lag section (18–20 seconds, one L4, DCGM-compatible exporter not official
  dcgm-exporter) — accurate.
- "What broke, and why" account of the label/annotation fix — accurate (just fix the link target).
- RBAC table and role YAML on the security page — accurate.
- "What is not collected" list — accurate.
- All text that distinguishes the JarvisLabs DCGM-compatible exporter from NVIDIA's own
  dcgm-exporter — accurate.
- Stage description ("Solo-built, pre-users, alpha") — accurate.
- demo and `ifa check` instructions — accurate.
