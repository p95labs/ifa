# Configuration

The annotated reference is [`config.yaml`](../config.yaml) in the repository
root; it is the file you edit and it documents every key inline. This page
covers the rules that govern the file as a whole.

## Loading

```bash
control-plane -config /etc/ifa/config.yaml
```

- A path given with `-config` **must exist**. The default path (`config.yaml`)
  need not: the built-in defaults are a valid, inert configuration.
- **Unknown keys are a startup error.** A mistyped `kv_cache_high_pc` that was
  silently ignored would leave you convinced you had tuned something you had
  not. The error names the offending line.
- Durations are written as durations — `15s`, `2m30s`, `1h` — not as
  `*_seconds` integers. A field called `interval_seconds` holding `300` is read
  as five minutes by nobody.
- Validation runs at startup. A configuration that would make rules unfireable
  is rejected there rather than producing silence later.

## Environment overrides

Only the values that genuinely differ per deployment:

| Variable | Overrides |
|---|---|
| `IFA_DATABASE_DSN` | `database.dsn` |
| `IFA_ALERTING_WEBHOOK_URL` | `alerting.webhook_url` |
| `IFA_API_TOKEN` | `api_auth.token` |
| `IFA_LOG_LEVEL` | `logging.level` |
| `IFA_LOG_FORMAT` | `logging.format` |
| `IFA_ADDRESS` | `server.address` |
| `IFA_CLUSTER_NAME` | `cluster_name` |

`IFA_DATABASE_DSN`, `IFA_ALERTING_WEBHOOK_URL`, and `IFA_API_TOKEN` are
credentials. All three belong in a Kubernetes Secret, not in the ConfigMap —
values in a ConfigMap are world-readable inside the cluster. The chart wires
them from `database.existingSecret`, `alerting.existingSecret`, and
`apiAuth.existingSecret` respectively. Everything else stays in the file, where
it can be reviewed in a pull request.

## API authentication

IFA's data endpoints (`/api/v1/telemetry`, `/api/v1/recommendations`,
`/api/v1/workloads`, `/api/v1/rules`) can require a Bearer token:

```yaml
api_auth:
  enabled: true
  token: ""   # leave empty here; supply via IFA_API_TOKEN from a Secret
```

Health probes (`/api/v1/healthz`, `/api/v1/readyz`) and `/metrics` are always
unauthenticated — Kubernetes sends probes without credentials.

In Helm:

```yaml
# values.yaml
config:
  api_auth:
    enabled: true
    token: ""           # must stay empty

apiAuth:
  existingSecret: ifa-api-auth
  secretKey: token
```

Create the Secret before installing:

```bash
kubectl create secret generic ifa-api-auth \
    --namespace ifa \
    --from-literal=token="$(openssl rand -hex 32)"
```

The `ifa` CLI reads `IFA_API_TOKEN` automatically:

```bash
export IFA_API_TOKEN=<token>
ifa recommendations
```

There is deliberately no `-token` flag: flags appear in process listings and
shell history.

## Scrape targets

IFA watches nothing until targets are listed. There is no discovery-based
auto-targeting: a tool that starts scraping things nobody told it about is a
surprise, and in a cluster with mixed workloads it is a wrong one.

```yaml
collector:
  targets:
    - name: chat-llama3-8b        # identifies the workload in the API
      namespace: inference
      runtime: vllm               # vllm | triton
      model_name: meta-llama/Llama-3.1-8B-Instruct
      metrics_url: http://chat-llama3-8b.inference.svc:8000/metrics
      dcgm_url: http://dcgm-exporter.gpu-operator.svc:9400/metrics
      deployment: chat-llama3-8b  # defaults to `name`
```

`model_name` is **required when one server hosts several models.** vLLM labels
every series with it; without the filter the adapter aggregates across models and
produces a queue depth and a cache utilisation that belong to no actual
workload.

`dcgm_url` is optional but consequential: without it, GPU utilisation and memory
are not measured at all, and `IFA-CAP-001`, `IFA-CAP-002`, `IFA-EFF-002` and
`IFA-EFF-003` never run. IFA reports them as unmeasured rather than substituting
KV-cache occupancy, which is not GPU utilisation however similar the units look.

**GPU attribution scope.** When `dcgm_url` is set, every telemetry snapshot
includes a `gpu_attribution_scope` field that describes how GPU metrics were
attributed to this workload:

- `node_observation` — all devices on the node are aggregated (correct for
  dedicated GPU nodes; may include other workloads on shared nodes)
- `exclusive_device` — only the device(s) assigned to this workload's pods,
  matched by GPU UUID, **and** no other active workload is known to claim the
  same UUID(s)
- `shared_device` — UUID mapping is available but another active workload also
  claims the same UUID (time-slicing or MPS sharing); GPU utilisation and
  framebuffer metrics are withheld; GPU-dependent rules do not fire
- `ambiguous` — UUID mapping returned devices not in the DCGM payload (stale
  after pod migration); GPU metrics are withheld
- `unavailable` — `dcgm_url` not configured or endpoint unreachable

**Enabling exclusive-device attribution.** Add the annotation
`nvidia.com/gpu.uuids` to inference pods with the comma-separated GPU UUIDs
assigned by the NVIDIA device plugin:

```yaml
metadata:
  annotations:
    nvidia.com/gpu.uuids: "GPU-aaaa1111-bbbb-cccc-dddd-eeeeffffgggg"
```

IFA reads this annotation from the Kubernetes informer cache without any
additional RBAC. The standard NVIDIA device plugin does **not** set this
annotation automatically — GPU assignments are injected as container
environment variables at runtime and are not visible via the Kubernetes API
server. Set the annotation via a mutating admission webhook or by patching pods
after the device plugin assigns GPUs.

IFA detects sharing between workloads by scanning all pod annotations in the
informer cache: when two different Deployments both annotate the same UUID,
both receive `shared_device` scope and their GPU metrics are withheld. The
detection is bounded by the informer's visibility — a namespace-scoped watcher
cannot detect cross-namespace sharing. See [RUNTIMES.md](RUNTIMES.md) for
further details and limitations.

`deployment` is how replica counts are joined. Set it when the Deployment is
named differently from the target.

Before adding a target, check it:

```bash
ifa check http://chat-llama3-8b.inference.svc:8000/metrics -runtime vllm
```

## Interacting constraints

Several values have to agree with each other. Validation enforces all of these
at startup and names the fields involved.

**`collector.timeout` < `collector.interval`.** Otherwise a stuck target keeps a
scrape in flight past the point where the next one begins, and they overlap
indefinitely.

**`telemetry.retention_period` ≥ 3 × `recommender.thresholds.sustain_for`.**
Trend-based rules look back three sustain windows; if retention is shorter they
can never accumulate the history to fire.

**`collector.interval` ≪ `sustain_for`.** Not enforced, but a sustained rule
needs several samples inside its window, and `IFA-CAP-003` needs at least six.
A 60s interval with a 45s sustain window means no sustained rule ever fires. Keep
the interval below roughly `sustain_for / 6`.

**`gpu_util_low_pct` < `gpu_util_high_pct`.** With the bands inverted, a workload
is simultaneously "idle" and "saturated" and both queue rules fire on it, which
is worse than either firing alone.

## Thresholds

Every threshold, with the reasoning behind its default, is documented per rule
in [RECOMMENDATIONS.md](RECOMMENDATIONS.md). The defaults assume interactive
serving; that page has a starting point for batch workloads.

To see what a running instance is actually using:

```bash
curl -s localhost:8080/api/v1/rules | jq .thresholds
```

The keys and duration formats in that response match the config file exactly, so
you can diff them.

## Per-workload threshold overrides

Different inference workloads can have different budgets — a batch summariser
tolerates a 10 s TTFT while an interactive chat endpoint should alert at 500 ms.
Overrides are **partial**: only the fields you list change; every other threshold
falls through to the global default.

```yaml
recommender:
  thresholds:
    ttft_p95_ms: 1000          # global default
  workload_overrides:
    - namespace: inference
      workload: batch-summarizer
      thresholds:
        ttft_p95_ms: 10000     # batch budget
        tokens_per_second_low: 50
    - namespace: inference
      workload: chat-llama3
      thresholds:
        ttft_p95_ms: 500       # stricter for interactive chat
        queue_waiting_requests: 4
```

Rules:

- The `workload` field is **required**; `namespace` defaults to empty string
  (bare name) when omitted.
- Every explicitly set field is validated at startup using the same rules as the
  global thresholds. An invalid override — such as inverted GPU bands — is a
  startup error.
- Duplicate `namespace/workload` pairs are rejected at startup.
- A workload that has no matching override receives exactly the global defaults.

To inspect the effective (merged) thresholds per workload at runtime:

```bash
curl -s localhost:8080/api/v1/rules | jq .workload_overrides
```

Each entry in `workload_overrides` shows the **fully-merged** result — global
defaults with override fields applied — so you can see the exact values that
will be compared against telemetry, without needing to understand the merge
rules yourself.

Overrides are applied to both the API (`/api/v1/recommendations`) and to webhook
alerting, so the same effective thresholds govern both surfaces.

### Helm

```yaml
config:
  recommender:
    workload_overrides:
      - namespace: inference
        workload: batch-summarizer
        thresholds:
          ttft_p95_ms: 10000
```

The override list is part of the ConfigMap (not a Secret), because it contains
no credentials — only numbers and strings that are safe to review in a pull
request.

## Retention

```yaml
telemetry:
  retention_samples: 120
  retention_period: 15m
```

Bounded twice over, because the failure modes differ. The sample bound caps
memory on a fast-scraping deployment; the age bound stops a workload that
stopped reporting from keeping stale samples alive and being diagnosed on them.
Whichever binds first wins.

A snapshot is roughly 600 bytes, so 200 workloads at the default is on the order
of 15 MB.

## Helm

The chart carries the same structure under `config:` and renders it verbatim
into a ConfigMap. A test in this repository loads the chart's block through the
real config loader, so the two cannot drift apart without the build failing —
which matters because unknown keys are fatal, and a rename in Go that missed the
chart would produce a pod that crash-loops on startup.

The Deployment carries a checksum annotation over the ConfigMap, so `helm
upgrade` with a changed threshold restarts the pods. Without it the ConfigMap
updates and the running process keeps the old values.
