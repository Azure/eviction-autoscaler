# Eviction-Autoscaler

[![Go Report Card](https://goreportcard.com/badge/github.com/azure/eviction-autoscaler)](https://goreportcard.com/report/github.com/azure/eviction-autoscaler)
[![GoDoc](https://pkg.go.dev/badge/github.com/azure/eviction-autoscaler)](https://pkg.go.dev/github.com/azure/eviction-autoscaler)
[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![CI Pipeline](https://github.com/azure/eviction-autoscaler/actions/workflows/ci.yml/badge.svg)](https://github.com/azure/eviction-autoscaler/actions/workflows/ci.yml)

## Table of Contents

- [Introduction](#introduction)
- [Features](#features)
- [Installation](#installation)
- [Managed Prometheus Metrics](#managed-prometheus-metrics)
- [Networking](#networking)
- [Usage](#usage)
  - [Surge Annotations](#surge-annotations)
  - [How Surge Sizing Works](#how-surge-sizing-works)

## Introduction

Kubernetes (k8s) deployments already have a max surge concept, and there's no reason this surge should only apply to new rollouts and not to node maintenance or other situations where PodDisruptionBudget (PDB)-protected pods need to be evicted.
This project uses node cordons to signal eviction-autoscaler Custom Resources that correspond to a PodDisruptionBudget and target a deployment. An eviction autoscaler controller then attempts to scale up a the targeted deployment (or scaleset if you're feeling brave) when the pdb's allowed disruptions is zero and scales down once evictions have stopped.

### Why Not Overprovision?

Overprovisioning isn't free. Sometimes it makes sense to run as cost-effectively as possible, but you still don't want to experience downtime due to a cluster upgrade or even a VM maintenance event.  

Your app might also experience issues for unrelated reasons, and a maintenance event shouldn't result in downtime if adding extra replicas can save you.

## Features

- **Node Controller**: Signals eviction-autoscaler for all pods on cordoned nodes selected by corresponding pdb whose name/namespace it shares.
- **Eviction-autoscaler Controller**: Watches eviction-autoscale resources. If there a recent eviction singals and the PDB's AllowedDisruotions is zero, it triggers a surge in the corresponding deployment. Once evitions have stopped for some cooldown period and allowed diruptions has rised above zero it scales down.
- **HPA-aware surge**: When an HPA targets the deployment, the controller surges by temporarily raising the HPA's `minReplicas` instead of mutating deployment replicas directly. This prevents the HPA from immediately scaling the deployment back down during a surge. On revert, the original `minReplicas` floor is restored.
- **KEDA-aware surge**: When a KEDA ScaledObject targets the deployment, the controller surges by temporarily raising the ScaledObject's `minReplicaCount`. The same pattern applies — annotations on the ScaledObject track the surge state and original value for safe revert.
- **PDB Controller** (Optional): Automatically creates eviction-autoscalers Custom Resources for existing PDBs. When an HPA or KEDA ScaledObject targets the deployment, PDB `minAvailable` is set from the autoscaler's min replicas floor rather than `deployment.spec.replicas`.
- **Autoscaler-to-PDB Controller** (Optional): Watches HPA and KEDA ScaledObject changes and updates PDB `minAvailable` to track the autoscaler's min replicas floor, even when deployment replicas don't change.
- **Deployment Controller** (Optional): Creates PDBs for deployments that don't already have them and keeps min available matching the deployments replicas (not counting any surged in by eviction autoscaler). Defers to the Autoscaler-to-PDB controller when an HPA or KEDA ScaledObject is present.

```mermaid
graph TD;
    Cordon[Cordon]
    NodeController[Cordoned Node Controller]
    CRD[Eviction Autoscaler Custom Resource]
    Controller[Eviction-Autoscaler Controller]
    Deployment[Deployment or StatefulSet]
    HPA[HPA / KEDA ScaledObject]
    PDB[Pod Disruption Budget]
    PDBController[Optional PDB creator]
    AutoscalerToPDB[Autoscaler-to-PDB Controller]


    Cordon -->|Triggers| NodeController
    NodeController -->|writes spec| CRD
    CRD -->|spec watched by| Controller
    Controller -->|surges via| HPA
    Controller -->|surges directly if no HPA| Deployment
    Controller -->|Writes status| CRD
    Controller -->|reads allowed disruptions | PDB
    HPA -->|controls| Deployment
    AutoscalerToPDB -->|watches| HPA
    AutoscalerToPDB -->|updates minAvailable| PDB
    PDBController -->|watches | Deployment
    PDBController -->|creates if not exist| PDB
```

## Installation

### Prerequisites

- Docker
- kind for e2e tests.
- A sense of adventure

### Install

You can install Eviction-Autoscaler using the Azure Kubernetes Extension Resource Provider (RP).

### Install via Azure Kubernetes Extension RP

Follow the steps below to register the required features and deploy the extension to your AKS cluster.

#### 1. Register the Extensions Feature

```bash
az feature register --namespace Microsoft.KubernetesConfiguration --name Extensions
```

Wait until the feature state is `Registered`:

```bash
az feature show --namespace Microsoft.KubernetesConfiguration --name Extensions
```

#### 2. Register the Kubernetes Configuration Provider

```bash
az provider register -n Microsoft.KubernetesConfiguration
```

#### 3. Create an AKS Cluster (example)

```bash
az aks create \
        --resource-group <your-resource-group> \
        --name <your-aks-cluster-name> \
        --node-count 2 \
        --generate-ssh-keys
```

#### 4. Deploy the Eviction-Autoscaler Extension

```bash
az k8s-extension create \
    --cluster-name <your-cluster-name> \
    --cluster-type managedClusters \
    --extension-type microsoft.evictionautoscaler \
    --name <your-extension-name> \
    --resource-group <your-resource-group-name> \
    --release-train stable \
    --auto-upgrade-minor-version true
```

**With namespace configuration:**
```bash
az k8s-extension create \
    --cluster-name <your-cluster-name> \
    --cluster-type managedClusters \
    --extension-type microsoft.evictionautoscaler \
    --name eviction-autoscaler \
    --resource-group <your-resource-group-name> \
    --release-train stable \
    --configuration-settings controllerConfig.namespaces.actionedNamespaces="{kube-system,default}" \
    --auto-upgrade-minor-version true
```

**Cluster-wide auto-protection (enable all namespaces and auto-create PDBs):**
```bash
az k8s-extension create \
    --cluster-name <your-cluster-name> \
    --cluster-type managedClusters \
    --extension-type microsoft.evictionautoscaler \
    --name eviction-autoscaler \
    --resource-group <your-resource-group-name> \
    --release-train dev \
    --configuration-settings controllerConfig.namespaces.enabledByDefault=true controllerConfig.pdb.create=true\
    --config AgentTimeoutInMinutes=30 \
    --subscription <your-subscription-id> \
    --version 0.1.16 \
    --auto-upgrade-minor-version false
```

**Configuration Options:**

- `controllerConfig.pdb.create=true` - Automatically creates PDBs for deployments (default: true)
- `controllerConfig.namespaces.enabledByDefault=true` - Enables all namespaces (default: false, opt-in mode)
- `controllerConfig.namespaces.actionedNamespaces` - List of namespaces to enable when using opt-in mode (default: `[]`)
- `controllerConfig.metrics.podScrapeAnnotations=true` - Advertises the metrics endpoint to annotation-based Prometheus scrapers (default: false)
- `controllerConfig.podCache.enabled=true` - Uses a compact Pod cache and node-name index (default: true). Retains identity, labels, owners and node name, not status or unused spec/metadata. Set to false for direct Pod reads; other resource caches are unchanged.
- `resources.requests.memory` - Controller memory request (default: `128Mi`)
- `resources.limits.memory` - Controller memory limit (default: `512Mi`); size for startup and concurrent-drain peaks on the largest supported clusters
- `nodeSelector` - Pins the controller pod to nodes matching these labels (default: `{}`, no constraint)
- `affinity` - Full Kubernetes affinity spec for the controller pod, including `nodeAffinity` (default: `{}`)
- `tolerations` - Allows the controller pod to schedule onto tainted nodes (default: `[]`)

**Controller Pod Scheduling (node affinity / tolerations):**

Pin the controller to specific nodes with a node label:

```bash
az k8s-extension create \
    --cluster-name <your-cluster-name> \
    --cluster-type managedClusters \
    --extension-type microsoft.evictionautoscaler \
    --name eviction-autoscaler \
    --resource-group <your-resource-group-name> \
    --release-train stable \
    --configuration-settings nodeSelector."kubernetes\.io/os"=linux \
    --auto-upgrade-minor-version true
```

Tolerations (and other list values) can be set field-by-field using the indexed
form, where `[N]` is the list position:

```bash
az k8s-extension create \
    --cluster-name <your-cluster-name> \
    --cluster-type managedClusters \
    --extension-type microsoft.evictionautoscaler \
    --name eviction-autoscaler \
    --resource-group <your-resource-group-name> \
    --release-train stable \
    --configuration-settings \
        tolerations[0].key=CriticalAddonsOnly \
        tolerations[0].operator=Exists \
        tolerations[0].effect=NoSchedule \
    --auto-upgrade-minor-version true
```

When installing the chart directly with Helm, richer `affinity` / `tolerations`
specs are easiest to pass as JSON:

```bash
helm install eviction-autoscaler ./helm/eviction-autoscaler \
  --set-json 'affinity={"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"agentpool","operator":"In","values":["system"]}]}]}}}' \
  --set-json 'tolerations=[{"key":"CriticalAddonsOnly","operator":"Exists"}]'
```

Leaving these unset (the default) applies no placement constraints — the controller schedules like any other pod.

**Common Configuration Combinations:**

1. **Conservative (Manual Control)** - `pdb.create=false`, `enabledByDefault=false`, `actionedNamespaces=[kube-system]`
   - Only watches specific namespaces, requires manual PDB creation

2. **Targeted Auto-Protection** - `pdb.create=true`, `enabledByDefault=false`, `actionedNamespaces=[production,staging]`
   - Auto-creates PDBs only in specified namespaces
   - Most common production setup - balances automation with control

3. **Cluster-Wide Auto-Protection** - `pdb.create=true`, `enabledByDefault=true`
   - Auto-creates PDBs for all deployments across all namespaces
   - Maximum automation and protection, namespaces can opt-out with annotation `eviction-autoscaler.azure.com/enable: "false"`

4. **Monitoring Only** - `pdb.create=false`, `enabledByDefault=true`
   - Monitors all namespaces but doesn't create PDBs
   - The `eviction-autoscaler.azure.com/pdb-create: "true"` annotation is ignored when controller-level `pdb.create=false`
   - Good for migrating from manual PDB management

> **Note:** The `--configuration-settings controllerConfig.pdb.create=true` option enables automatic creation of PodDisruptionBudgets (PDBs) for deployments that do not already have one. ensuring your workloads are protected and enabling eviction-autoscaler to manage disruptions effectively. Eviction-autoscaler determines whether a deployment already has a corresponding PDB by comparing the PDB's label selector with the deployment's pod template labels. This ensures that each deployment is protected from disruptions and avoids duplicate PDBs. If you later disable `pdb.create`, eviction-autoscaler will not delete any existing PDBs—it will simply stop creating new ones.
> **Note:** The `--auto-upgrade-minor-version false` option is only required if you want to disable automatic minor version upgrades.
> **Note:** The `--release-train dev` option specifies that the extension will use the "dev" release train, which typically includes the latest development builds and experimental features.  
> Other available release train options include `stable` (recommended for production workloads) and `preview` (for pre-release features).  
> Use `dev` for testing or development environments, `preview` for evaluating upcoming features, and `stable` for production deployments.

Refer to the [extension documentation](https://github.com/azure/eviction-autoscaler/tree/main/charts/eviction-autoscaler) for configuration options.

Configuration options will be documented here in future updates. If you have suggestions, please open an issue or PR.

#### Updating Controller Configuration

For the OOM root cause, compact-cache design, status-write safety, and CI validation
layers, see [Pod cache memory design](docs/pod-cache-memory.md).

Controller environment settings, including `POD_CACHE_ENABLED`, are read at process
startup. Memory requests and limits are rendered into the Deployment's Pod template.
Neither is hot-reloaded by the running controller.

For Cosmic-managed installations, publish a chart/image version containing the new
setting, then update the desired chart values through the ring configuration patch
and deployment reconciliation path. The relevant **chart values** are:

```yaml
controllerConfig:
  podCache:
    enabled: true
resources:
  requests:
    memory: 128Mi
  limits:
    memory: 512Mi
```

This is a chart-values fragment, not a Cosmic PATCH request body. Cosmic's API schema
and patch handler are outside this repository. A configuration patch only takes
effect once the deployment pipeline applies it to the installed chart and changes
the rendered Deployment. For Azure extension installations, use the configuration
update mechanism supported by the installed extension version.

For a direct Helm installation, apply the same settings with:

```bash
helm upgrade eviction-autoscaler ./helm/eviction-autoscaler \
  --namespace kube-system --reuse-values \
  --set controllerConfig.podCache.enabled=true \
  --set resources.requests.memory=128Mi \
  --set resources.limits.memory=512Mi
```

Memory settings must be non-negative Kubernetes quantities. When both are set,
`resources.requests.memory` must not exceed `resources.limits.memory`, including
when the units differ. The Go preflight validator uses Kubernetes' own quantity
parser, supporting decimal, binary, fractional, and exponent forms without
reimplementing quantity arithmetic in Helm.

Run `make helm-validate` to render and validate the chart before deployment. To
validate custom values, use the same overrides as the intended installation:

```bash
helm template eviction-autoscaler ./helm/eviction-autoscaler \
  --namespace kube-system --show-only templates/deployment.yaml \
  --set resources.requests.memory=128Mi \
  --set resources.limits.memory=512Mi \
  | go run ./cmd/validate-chart-resources
```

**Validation stage:** the Go preflight rejects invalid settings; `helm template`
and `helm lint` alone do not compare memory requests and limits. Direct installs
or upgrades that omit the preflight still rely on Kubernetes admission to reject
invalid resources. Cosmic's deployment pipeline must invoke the preflight if it
needs validation before submitting an update.

**Upgrade note:** the default memory request increased from `64Mi` to `128Mi`.
If an existing installation overrides only the limit to a value below `128Mi`,
also set a compatible request explicitly. For example, an intentional `64Mi`
limit requires `resources.requests.memory=64Mi` (or lower). The preflight reports
an actionable error when only the limit is lowered. It does not silently reduce
the request or increase the limit.

Changing the Pod-cache setting or memory values changes the Pod template and
triggers a Deployment rollout, replacing the controller Pod. Increasing a memory
limit does not itself require an application restart on every Kubernetes version:
supported clusters can use the separate
[in-place Pod resize API](https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/).
However, this chart and the controller do not invoke that API; a normal chart update
uses a rollout, not an in-place resize.

### Leader-election recovery

With `--leader-elect` (enabled by the chart), the process keeps health and metrics
available when it loses leadership. It cancels the current reconciliation manager,
waits for its workers and caches to stop, and retries election with jitter. Only
after acquiring the lease again does it build a fresh reconciliation manager;
initial informer lists rediscover resources, including changes made while paused.
It never resumes the stopped manager or runs two leadership terms concurrently.

The default lease duration is **60s**, renewal deadline **40s**, and retry period
**2s**. Individual election requests time out after half the renewal deadline
(**20s** by default, with a 1s minimum). These larger budgets tolerate longer API
stalls, but are not a guarantee against leadership loss and can delay failover.
The existing lease name and namespace remain unchanged.

Override the CLI flags `--leader-election-lease-duration`,
`--leader-election-renew-deadline`, and `--leader-election-retry-period`, or set:

```yaml
controllerConfig:
  leaderElection:
    leaseDuration: 60s
    renewDeadline: 40s
    retryPeriod: 2s
```

Lease duration must exceed the renewal deadline, which must exceed 1.2 times the
positive retry period. Invalid settings fail startup. Monitor API latency and CPU
throttling when selecting budgets; increasing them does not fix those causes.

`/healthz` stays healthy while waiting for leadership; `/readyz` fails when this
process does not hold the lease. The `eviction_autoscaler_leader_active` gauge is
1 while holding leadership and 0 otherwise (when election is enabled). It does
not indicate that informer startup has completed. Metrics remain available while
paused. With election disabled, reconciliation starts directly as before.

If the old reconciliation manager cannot fully stop within **10s**, the process
still exits non-zero rather than risk overlapping workers. Unexpected manager
startup/runtime errors also remain fatal. A normal shutdown does not release the
lease early, so another replica waits for expiration. This is separate from OOM
mitigation and does not change the chart's replica count.

### Behavior during resource rollouts

The replacement controller resumes from existing Kubernetes resources and persisted
EAS spec/status. Expect a possible pause during startup and leader election; this is
not a zero-downtime guarantee. Prefer applying resource changes before enabling EAS
or starting drains, and ensure the replacement Pod can be scheduled with its new
request. During an active drain, a rollout can interrupt reconciliation and require
retries. Do not rely on a patch to rescue an already-running process before its next
OOM. Verify that rollout completes and the running Pod has the intended environment
and resources.

By default, the Pod informer stores a compact projection: identity, labels, owner
references and node name. Pod status, container specs, environment variables,
volumes, annotations and managed fields are not retained. The node controller
no longer publishes the anticipatory `DisruptionTarget` condition: scaling uses
the EAS `LastEviction` signal, so no Pod-status write is needed. This is an
intentional reporting change; existing Pod-status permissions remain only for
older images during rolling upgrades and rollbacks. Projected Pods are read models
and must not be used for full-object or full-status updates.

The node-name index and all existing namespace/label/node filters are preserved.
The node controller lists EAS resources once per namespace within one Pod traversal,
reusing an owned snapshot and refreshed resource versions. This avoids repeated
cache scans and copies; LastEviction is still updated for each matching Pod.
Per-EAS write deduplication is a separate optimization.

Namespace eligibility does not limit the compact cache's object count: it still
contains cluster-wide Pods, including when `enabledByDefault=true`. Watches still
receive full Pod objects, so transient decoding/initial-population costs remain.
The `512Mi` default provides additional headroom, not a guarantee every cluster
fits; startup, retained heap and concurrent-drain peaks still need measurement.

Set `controllerConfig.podCache.enabled=false` / `POD_CACHE_ENABLED=false` to bypass
cached Pod Get/List reads, preserving the existing filters. This is a direct-API
fallback, trading retained Pod memory for repeated API reads. Existing explicit
false overrides remain false on upgrade; set the value to true to select compact
caching.

Disabling Pod caching has two parts: the manager's `DisableFor: Pod` setting routes
Pod reads to the API server, and skipping `IndexField(Pod)` avoids creating an
informer just to maintain the node-name index. Removing only the index would not
disable cached reads; a later Pod list could still create the informer.

The node controller uses controller-runtime's default of one worker, so cordoned
nodes are processed sequentially rather than listing every cordoned node's Pods
in parallel. The EAS and PDB controllers have their own workers and can issue Pod
reads concurrently; this is not a global API request-rate limit.

### Excluding Deployments from Automatic PDB Creation

If you want to exclude a specific deployment from automatic PodDisruptionBudget (PDB) creation, add the following annotation to its manifest:

```yaml
metadata:
    annotations:
        eviction-autoscaler.azure.com/pdb-create: "false"
```

This annotation instructs eviction-autoscaler not to create a PDB for that deployment, regardless of whether you installed via the Azure Kubernetes Extension Resource Provider.

### Deployments with MaxUnavailable

Eviction-autoscaler automatically skips PDB creation for deployments that have a `maxUnavailable` value other than 0 in their rolling update strategy. This is because such deployments already tolerate some level of downtime during updates or maintenance.

For example, the following deployment will **not** get an automatic PDB:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-app
spec:
  replicas: 3
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 25%           # This doesn't affect PDB creation
      maxUnavailable: 1       # Allows 1 pod to be unavailable - skips PDB creation
  # ... rest of spec
```

In this case, since `maxUnavailable: 1`, the deployment is explicitly designed to tolerate one pod being down. Creating a PDB would conflict with this configuration. Note that `maxSurge` does not affect PDB creation - only `maxUnavailable` matters.

If you want a PDB for such a deployment, you can either:
- Set `maxUnavailable: 0` in the deployment strategy, or
- Manually create and manage the PDB yourself

This behavior applies to both integer values (`maxUnavailable: 1`) and percentage values (`maxUnavailable: 25%`). Only deployments with `maxUnavailable: 0` or `maxUnavailable: 0%` will automatically get PDBs created.

### Namespace Control: enabled_by_default Configuration

Eviction autoscaler provides flexible namespace-level control with two operational modes controlled by environment variables:

#### Environment Variables

- **`ENABLED_BY_DEFAULT`**: Controls the operational mode (default: `false`)
  - `false`: Namespaces disabled by default - only specified namespaces enabled
  - `true`: Namespaces enabled by default - all namespaces enabled unless disabled
- **`ACTIONED_NAMESPACES`**: Comma-separated list of namespaces with special behavior
- **`PDB_CREATE`**: Enable automatic PDB creation for deployments (default: `false`)
- **`ZERO_SURGE_OVERRIDE`**: Lets the controller surge a workload whose `maxSurge` resolves to 0 (an explicit `maxSurge: 0`, or a `Recreate` strategy) during a drain instead of refusing to surge. The value is an int-or-percentage, mirroring Kubernetes `maxSurge`: `"25%"` of `minReplicas` (rounded up) or an absolute `"10"`. Unset, or a value that resolves to zero (`"0"`/`"0%"`), leaves the feature off (default), so such a workload degrades as before; a negative or malformed value fails fast at startup. The actual surge stays demand-driven (`minReplicas + displaced`) and is capped at this amount, so larger drains proceed in waves. **Note:** workloads that omit `maxSurge` entirely (or omit the strategy altogether) are _not_ affected — Kubernetes defaults those to `25%` at admission time, so they already have a non-zero surge and the override does not apply.

#### Mode 1: `ENABLED_BY_DEFAULT=false` (Default)

When `ENABLED_BY_DEFAULT=false` (the default), eviction autoscaler operates as follows:

- **All namespaces are disabled by default**
- Namespaces listed in **`ACTIONED_NAMESPACES`** are **automatically enabled**
- Other namespaces can be **enabled** by adding the annotation `eviction-autoscaler.azure.com/enable: "true"`
- Namespaces in `ACTIONED_NAMESPACES` can be **overridden** with annotation `eviction-autoscaler.azure.com/enable: "false"`

**Configuration via environment variables:**

```bash
export ENABLED_BY_DEFAULT=false
export ACTIONED_NAMESPACES="kube-system,production,staging"
```

**Enabling a namespace when enabled_by_default=false:**

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: development
  annotations:
    eviction-autoscaler.azure.com/enable: "true"  # Explicitly enable
```

Or using kubectl:

```bash
kubectl annotate namespace development eviction-autoscaler.azure.com/enable=true
```

#### Mode 2: `ENABLED_BY_DEFAULT=true`

When `ENABLED_BY_DEFAULT=true` is set, eviction autoscaler operates as follows:

- **All namespaces are enabled by default**
- **`ACTIONED_NAMESPACES` is ignored** - only annotations control which namespaces are disabled
- Namespaces can be **disabled** by adding the annotation `eviction-autoscaler.azure.com/enable: "false"`
- Namespaces can be **explicitly enabled** with annotation `eviction-autoscaler.azure.com/enable: "true"` (though they're already enabled by default)

**Configuration via environment variables:**

Set the environment variable `ENABLED_BY_DEFAULT=true`.

**Disabling a namespace when enabled_by_default=true:**

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: development
  annotations:
    eviction-autoscaler.azure.com/enable: "false"  # Explicitly disable
```

Or using kubectl:

```bash
kubectl annotate namespace development eviction-autoscaler.azure.com/enable=false
```

**Enabling a namespace not in the list:**

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: development
  annotations:
    eviction-autoscaler.azure.com/enable: "true"  # Explicitly enable
```

#### Configuration Comparison

| Mode | `ENABLED_BY_DEFAULT` | Default Behavior | `ACTIONED_NAMESPACES` | Annotation Behavior |
|------|---------------------|------------------|----------------------|---------------------|
| **enabled_by_default=false** (default) | `false` or unset | All disabled | These namespaces are enabled | Can enable others with `enable: "true"` or override with `enable: "false"` |
| **enabled_by_default=true** | `true` | All enabled | Ignored | Can disable with `enable: "false"` |

**Important:** Annotations always take precedence over the default behavior and the `ACTIONED_NAMESPACES` list.

### Resource Cleanup and Deletion Behavior

When eviction-autoscaler is disabled for a namespace (either by annotation or configuration change), resources are automatically cleaned up based on their ownership:

#### Controller-Owned Resources (created by eviction-autoscaler)

Resources created by eviction-autoscaler with the `ownedBy: EvictionAutoScaler` annotation are fully managed by the controller:

1. **When a namespace is disabled:**
   - The `DeploymentToPDBReconciler` detects the namespace is disabled
   - It deletes all controller-owned PDBs in that namespace
   - The `EvictionAutoScaler` CRs are automatically deleted by Kubernetes garbage collection (via OwnerReference)

2. **When a deployment is deleted:**
   - The PDB is automatically deleted (via OwnerReference: PDB → Deployment)
   - The `EvictionAutoScaler` CR is automatically deleted (via OwnerReference: EvictionAutoScaler → PDB)

**Example of controller-owned resources:**

```bash
# PDB created by eviction-autoscaler
kubectl get pdb my-app -o yaml
# metadata:
#   annotations:
#     ownedBy: EvictionAutoScaler
#   ownerReferences:
#   - apiVersion: apps/v1
#     kind: Deployment
#     name: my-app
```

#### User-Owned Resources (manually created)

Resources created manually without the `ownedBy: EvictionAutoScaler` annotation are preserved:

1. **When a namespace is disabled:**
   - The `PDBToEvictionAutoScalerReconciler` deletes only the `EvictionAutoScaler` CR
   - **Your manually created PDB is left intact** - eviction-autoscaler never deletes resources it doesn't own

2. **When a deployment is deleted:**
   - If the PDB has no OwnerReference (user-owned), it remains untouched
   - Only the `EvictionAutoScaler` CR is deleted

**Example of user-owned PDB:**

```bash
# User creates their own PDB
kubectl apply -f - <<EOF
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: my-app
  namespace: default
spec:
  minAvailable: 2
  selector:
    matchLabels:
      app: my-app
EOF

# Eviction-autoscaler creates an EvictionAutoScaler CR but does NOT take ownership of the PDB
# If namespace is disabled, only the EvictionAutoScaler CR is deleted - the PDB remains
```

#### Performance Note

Namespace watches trigger reconciliation by listing all deployments/PDBs in that namespace. This is efficient because:
- The controller-runtime client uses an **in-memory cache**
- Deployment/PDB list operations read from cache, not the Kubernetes API server
- No API server round-trip overhead
- Fast local memory operations

Pod reads use a compact informer cache by default, retaining identity, labels,
owners and node name rather than Pod status or full spec/metadata. Setting
`controllerConfig.podCache.enabled=false` uses direct API reads with the existing
namespace, label, or node-name filters instead.

#### Example: enabled_by_default=false Configuration

**Via environment variables:**

Deploy with environment variables:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: eviction-autoscaler
  namespace: eviction-autoscaler
spec:
  template:
    spec:
      containers:
      - name: manager
        env:
        - name: ENABLED_BY_DEFAULT
          value: "true"
        - name: ACTIONED_NAMESPACES
          value: "kube-system,production,staging"
        - name: PDB_CREATE
          value: "true"
```

Deployments in `production` and `staging` namespaces will be managed by eviction autoscaler. Deployments in other namespaces (e.g., `development`, `testing`) will be ignored.

### PDB Ownership and Lifecycle Management

When eviction-autoscaler creates a PodDisruptionBudget (PDB) for a deployment, it manages the PDB's lifecycle using both Kubernetes owner references and annotations:

- **Owner Reference**: Links the PDB to its deployment, ensuring the PDB is deleted when the deployment is deleted
- **Annotation**: `ownedBy: EvictionAutoScaler` marks the PDB as managed by eviction-autoscaler

#### Taking Manual Control of a PDB

If you want to take manual control of a PDB that was created by eviction-autoscaler, remove the `ownedBy` annotation:

```bash
kubectl annotate pdb <pdb-name> -n <namespace> ownedBy-
```

When the annotation is removed, eviction-autoscaler will:
1. Detect the annotation removal (which triggers reconciliation)
2. Remove the owner reference from the PDB
3. Stop managing the PDB

After this, the PDB becomes user-managed and will **not** be deleted when the deployment is deleted. You take full responsibility for managing and cleaning up the PDB.

**Example workflow:**

```bash
# Check the current PDB annotations
kubectl get pdb my-app -n default -o jsonpath='{.metadata.annotations}'

# Remove the ownedBy annotation to take control
kubectl annotate pdb my-app -n default ownedBy-

# The PDB is now yours to manage
# Deleting the deployment will no longer delete the PDB
kubectl delete deployment my-app -n default

# You must manually delete the PDB when you're done with it
kubectl delete pdb my-app -n default
```

**Re-establishing controller ownership:**

If you want eviction-autoscaler to take control back of a PDB, simply add the annotation back:

```bash
# Add the annotation back to return control to eviction-autoscaler
kubectl annotate pdb my-app -n default ownedBy=EvictionAutoScaler

# The controller will re-establish the owner reference on the next reconciliation
# The PDB will now be deleted when the deployment is deleted
```

## Managed Prometheus Metrics

Set `controllerConfig.metrics.podScrapeAnnotations=true` to add the standard
Prometheus annotations to the controller pod:

```yaml
prometheus.io/scrape: "true"
prometheus.io/port: "8080"
prometheus.io/path: "/metrics"
```

The annotation-based `kubernetes-pods` scrape job used by managed Prometheus
discovers this endpoint automatically. Eviction-autoscaler does not need to
create a `ServiceMonitor` or `PodMonitor`.

Enable the annotations for an Azure Kubernetes extension installation with
`--configuration-settings controllerConfig.metrics.podScrapeAnnotations=true`,
or for a direct Helm installation with
`--set controllerConfig.metrics.podScrapeAnnotations=true`.

## Networking

### ARM Endpoint Usage

Eviction-Autoscaler is a **pure Kubernetes operator**. It makes no calls to Azure Resource Manager (ARM) or any other Azure control-plane API. All communication is with the in-cluster Kubernetes API server via `controller-runtime`. Consequently, **no ARM Private Link private endpoint is required** for this extension.

### Required Outbound Network Rules (Private / Restricted Clusters)

The only external network dependency is pulling the extension container image from Microsoft Container Registry (MCR) at install/upgrade time. For clusters with restricted egress (e.g., private AKS clusters with `--outbound-type userDefinedRouting`), allow the following outbound FQDNs:

| FQDN | Port | Purpose |
|---|---|---|
| `mcr.microsoft.com` | 443 | MCR redirect endpoint |
| `*.data.mcr.microsoft.com` | 443 | MCR blob storage (layer download) |

These are already included in the AKS-required FQDN list. Verify your cluster's rules against the official reference:

> **[AKS outbound network and FQDN rules for AKS clusters](https://learn.microsoft.com/azure/aks/outbound-rules-control-egress)**

No additional FQDNs are needed beyond what a standard AKS cluster already requires.

### Private AKS Clusters

Eviction-Autoscaler runs as an in-cluster pod and communicates with the Kubernetes API server through the in-cluster endpoint (`kubernetes.default.svc`). On a [private AKS cluster](https://learn.microsoft.com/azure/aks/private-cluster), this path is already fully private — no extra Private Endpoint configuration is needed for the extension itself.

If you use the `az k8s-extension create` CLI to install or upgrade the extension, that command calls ARM from your **local machine** (not from the cluster). Ensure your local machine or CI agent can reach `management.azure.com`, or use [Azure Private Link for ARM](https://learn.microsoft.com/azure/azure-resource-manager/management/create-private-link-access-portal) if your management plane is also locked down.

## Usage

### Surge Annotations

During a surge, the eviction autoscaler places annotations on the **autoscaler object** (HPA or KEDA ScaledObject) — not on the deployment. This avoids modifying the deployment's metadata and the generation-tracking complexity that comes with it.

| Annotation | Placed On | Value | Purpose |
|---|---|---|---|
| `evictionSurgeReplicas` | HPA or ScaledObject | Surged replica count (e.g., `"3"`) | Marks that a surge is active |
| `eviction-autoscaler.azure.com/original-min-replicas` | HPA or ScaledObject | Pre-surge min replicas (e.g., `"1"`) | Stores the original value for safe revert |
| `evictionSurgeReplicas` | Deployment | Surged replica count | Only used when **no** HPA/KEDA is present |

These annotations are managed automatically by the controller. They are set atomically with the `minReplicas`/`minReplicaCount` change during surge and removed during revert. You should not modify them manually.

**Inspecting surge state:**

```bash
# Check if a surge is active on an HPA
kubectl get hpa <name> -n <namespace> -o jsonpath='{.metadata.annotations}'

# Check if a surge is active on a KEDA ScaledObject
kubectl get scaledobject <name> -n <namespace> -o jsonpath='{.metadata.annotations}'

# Check the original minReplicas that will be restored on revert
kubectl get hpa <name> -n <namespace> -o jsonpath='{.metadata.annotations.eviction-autoscaler\.azure\.com/original-min-replicas}'
```

### How Surge Sizing Works

Eviction-autoscaler scales **to** a specific target rather than scaling **by** a fixed amount. The target is computed per reconcile:

```
surgeTarget = minReplicas + displaced
```

where `displaced` is the number of PDB-selected pods currently running on cordoned nodes. `surgeTarget` is capped at `minReplicas + maxSurge` (the deployment's configured max surge). This means the surge is right-sized to exactly what is needed — no over-provisioning.

#### Zero-maxSurge Drain Override

Drain surge normally comes from the target's rolling-update `maxSurge`. But safe-deployment guidance often mandates `maxSurge: 0` on the rollout strategy (serial rollouts, no extra pods during a version change), and a `Recreate` strategy has no surge either. With `maxSurge: 0` and nothing else, such a workload gets **no** drain-time surge — `calculateSurge` returns an error and the controller cannot add replicas to relieve a PDB-blocked drain.

The **zero-maxSurge override** is a fleet-wide setting that lets the controller surge these workloads during a drain. It applies **only** when the target's `maxSurge` resolves to 0 (an explicit `maxSurge: 0`, or a `Recreate` strategy); workloads with a non-zero `maxSurge` are unaffected and keep using their own `maxSurge`.

> **Important:** Workloads that _omit_ `maxSurge` (or omit the strategy altogether) are **not** treated as zero-surge. Kubernetes defaults an unset RollingUpdate strategy to `maxSurge: 25%` at admission time, so those workloads already have a non-zero surge and the override does not fire.

It is configured entirely on the controller — there is **no per-workload annotation** — so the platform operator, not individual workload owners, decides whether it applies:

- **`ZERO_SURGE_OVERRIDE`** — a single knob whose value is the drain surge applied when the override fires. It is an **int-or-percentage**, mirroring Kubernetes' own `maxSurge`: `"25%"` (a percent of `minReplicas`, rounded up) or `"10"` (an absolute number of extra pods). Unset, or a value that resolves to zero (`"0"`/`"0%"`), leaves the feature **off** (default), preserving today's degrade behavior. A negative or malformed value fails fast at startup. Set it (e.g. `"10%"`) at install time to enable.

The surge stays **demand-driven**: the actual scale-up is `minReplicas + displaced`, capped at `minReplicas +` the override value, so a drain larger than the cap simply proceeds in **waves**. When the override drives a surge, the controller emits a structured log line. Workloads whose rollout `maxSurge` resolves to 0 are also tracked by the `eviction_autoscaler_zero_maxsurge_workloads` metric (labels `namespace`, `name`), so operators can see how many such workloads exist in the cluster.

### Observability metrics

Beyond the counters above, the controller exports a set of gauges/histograms for surge and PDB-floor lifecycle so you can see, by name, what is happening right now and for how long:

| Metric | Type | Labels | Answers |
|---|---|---|---|
| `eviction_autoscaler_surge_active` | gauge (1/0) | namespace, target_name | Which workload is surged right now? (`== 1 for:` alerts a surge held too long) |
| `eviction_autoscaler_surge_replicas` | gauge | namespace, target_name | How many *extra* replicas is the surge requesting right now (surged count − baseline)? The EAS-only surge cost driver |
| `eviction_autoscaler_surge_replicas_ready` | gauge | namespace, target_name | How many of those extra replicas are actually Ready (bounded by requested)? Lags `surge_replicas` while pods are Pending on new nodes |
| `eviction_autoscaler_pdb_floor_pinned` | gauge (1/0) | namespace, pdb_name, target_name | Which PDB floor is pinned right now? (`== 1 for:` alerts pinned too long) |
| `eviction_autoscaler_pdb_mutated` | gauge (1/0) | namespace, pdb_name | Does the PDB's **live spec** currently carry the floor (minAvailable still equals the recorded floor)? Derived from the live spec, not just annotation presence, so a partner/GitOps spec revert flips it to 0. `pdb_mutated==1` without `pdb_floor_pinned==1` flags a PDB left mutated with no active pin (stuck/orphaned mutation); `pdb_floor_pinned==1` without `pdb_mutated==1` flags our pin having been overwritten externally |
| `eviction_autoscaler_degraded` | gauge (1/0) | namespace, name, reason | Is an EvictionAutoScaler degraded, and why? (e.g. `SurgeForbidden`) |

The `surge_active` / `pdb_floor_pinned` / `pdb_mutated` / `degraded` gauges are re-asserted from durable state on every reconcile, so they self-heal after a controller restart and a Prometheus `for:` measures true wall-clock duration. `surge_active` (and, alongside it, `surge_replicas` / `surge_replicas_ready`) tracks the durable surge marker exactly and topology-independently (by which object actually owns the marker, so it stays correct even if an HPA/ScaledObject is added or removed mid-surge) — set while the marker is present and cleared as soon as it is gone (a completed revert, an externally-removed marker, or a deleted target), so it can neither stick nor flap. The gauges are also cleared when their object goes away — `surge_active` / `surge_replicas` / `surge_replicas_ready` on EvictionAutoScaler teardown or when the target is deleted, `degraded` when the EvictionAutoScaler is deleted, and `pdb_floor_pinned` / `pdb_mutated` when the PDB is deleted — so a garbage-collected object never leaks a stuck series that would alert forever.

**Surge duration.** There is no dedicated surge-duration metric: how long a surge has been held is `surge_active == 1 for: <window>` (stuck-surge alerting), and the completed/elapsed duration is derivable from the `surge_active` time series (`sum_over_time(surge_active[$range]) * <scrape_interval>` for total surged time). Keeping duration in PromQL avoids an in-memory start-time that a controller restart would lose.

**Surge cost.** `surge_replicas` (requested) and `surge_replicas_ready` (actually Ready above baseline) are EAS-only — both derive from the surge marker, so a workload's own HPA/KEDA baseline scaling is excluded from `desired`. Integrating the time series gives a native surge cost, and comparing the two shows how much surge is still Pending on nodes coming up:

```promql
# Realized surge replica-hours for a workload over the dashboard window
sum_over_time(eviction_autoscaler_surge_replicas_ready{namespace="x",target_name="y"}[$__range])
  * <scrape_interval_seconds> / 3600     # × your $/replica-hour → pod-level surge cost
```

> `realized` is exact for a direct Deployment surge (baseline = pre-surge replica count). For an **HPA/KEDA** surge the baseline is the autoscaler's min floor, so `realized` is an **upper bound** on EAS-attributable capacity (it can include load-driven replicas already running above the floor).

Attributing a surge to a *new node* is not emitted directly (on managed AKS the Cluster Autoscaler does not tag nodes by cause, so no in-cluster controller can attribute them with certainty). Build a "surge nodes" series by walking the workload's pods → ReplicaSet → Deployment with kube-state-metrics, existence-gated on `surge_active` (which is labelled by `target_name`, the Deployment — not `pod`):

```promql
# Nodes hosting workload y's pods while it is surged (node-hours → × $/node-hour)
count by (node) (
  kube_pod_info{namespace="x"}
  * on(namespace, pod) group_left(replicaset)
    label_replace(kube_pod_owner{namespace="x", owner_kind="ReplicaSet"}, "replicaset", "$1", "owner_name", "(.*)")
  * on(namespace, replicaset) group_left
    kube_replicaset_owner{namespace="x", owner_kind="Deployment", owner_name="y"}
)
and on() (eviction_autoscaler_surge_active{namespace="x", target_name="y"} > 0)
# This counts ALL of workload y's pods during the surge window (not only the extra surge pods);
# intersect with kube_node_created to isolate NEWLY created nodes.
```

**When does the override apply?**

| Deployment strategy | maxSurge value | Kubernetes effective surge | Override applies? |
|---|---|---|---|
| `RollingUpdate` | `maxSurge: 0` | 0 | ✅ Yes |
| `RollingUpdate` | `maxSurge: 5` | 5 | ❌ No (non-zero) |
| `RollingUpdate` | `maxSurge: 25%` | 25% of replicas | ❌ No (non-zero) |
| `RollingUpdate` | _(omitted)_ | 25% (k8s default) | ❌ No (default is non-zero) |
| `Recreate` | _(n/a)_ | 0 | ✅ Yes |
| _(strategy omitted entirely)_ | _(omitted)_ | 25% (k8s default) | ❌ No (default is non-zero) |

**Examples:**

```yaml
# Example 1: Explicit maxSurge: 0 — override WILL apply during drains.
# The rollout never surges, but eviction-autoscaler can still add pods.
#   ZERO_SURGE_OVERRIDE=10%   # or an absolute count, e.g. ZERO_SURGE_OVERRIDE=5
apiVersion: apps/v1
kind: Deployment
metadata:
  name: safe-deploy-app
spec:
  strategy:
    rollingUpdate:
      maxSurge: 0        # rollout never surges; drains still get the fleet override
      maxUnavailable: 1
```

```yaml
# Example 2: Recreate strategy — override WILL apply during drains.
# Recreate has no rolling-update concept at all.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: recreate-app
spec:
  strategy:
    type: Recreate
```

```yaml
# Example 3: maxSurge omitted — override will NOT apply.
# Kubernetes defaults this to RollingUpdate with maxSurge: 25%, which is non-zero.
# The eviction-autoscaler uses that 25% for drain surge sizing.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: default-strategy-app
spec:
  replicas: 4
  # strategy not specified — k8s defaults to RollingUpdate, maxSurge: 25%
```

```yaml
# Example 4: Explicit non-zero maxSurge — override will NOT apply.
# The eviction-autoscaler uses the workload's own maxSurge (5) for drain surge.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: custom-surge-app
spec:
  strategy:
    rollingUpdate:
      maxSurge: 5
      maxUnavailable: 0
```

#### Incremental Scale-Up

As additional nodes are cordoned during a rolling drain, `displaced` grows and the controller tops the deployment up automatically on each reconcile.

**Example — two-node drain:**

| Event | Cordoned nodes | Displaced pods | Replicas |
|---|---|---|---|
| Initial state | 0 | 0 | `minReplicas` = 3 |
| Node A cordoned (2 pods) | 1 | 2 | 3 + 2 = **5** |
| Node B cordoned (1 pod) | 2 | 3 | 3 + 3 = **6** |
| Pods drain off node A | 1 | 1 | still **6** (see below) |
| All drains complete, cooldown expires | 0 | 0 | back to **3** |

#### Scale-Down Timing

Scale-down back to `minReplicas` happens only when **both** conditions are met:

1. The last eviction happened more than the cooldown period ago (default 30s).
2. The PDB's `DisruptionsAllowed` is greater than zero (i.e. the drain is no longer blocking evictions).

**Importantly, the replica count does not decrease while a drain is still in progress.** If node A drains but node B is still cordoned and blocking evictions, replicas stay at their current level until the full drain completes and the cooldown expires. This avoids a churn cycle where scale-down triggers new evictions, which trigger scale-up again.

```
# What you will see during a partial drain
$ kubectl get deployment my-app -o jsonpath='{.spec.replicas}'
6   # stays here even after some pods have moved, until all drains complete + cooldown
```

If you need to force a faster scale-down you can manually uncordon nodes; once `DisruptionsAllowed` rises and the cooldown passes, the controller will revert.

### Build and Push Multi-Arch Image

Use `docker buildx` through the Make target to build and push a manifest image for multiple architectures.

```bash
make docker-buildx \
  IMG=<registry>/<repo>/eviction-autoscaler:<tag> \
  PLATFORMS=linux/amd64,linux/arm64
```

Notes:
- `docker-buildx` pushes directly to the registry (`--push`), so `IMG` must be a pushable image reference.
- For the `docker-buildx` Makefile target, if `PLATFORMS` is omitted, it defaults to `linux/arm64,linux/amd64,linux/s390x,linux/ppc64le`.
- In `hack/release.sh`, if `RELEASE_PLATFORMS` is omitted, it defaults to `linux/amd64,linux/arm64`.

#### Security rebuild requirements

The Dockerfile pins Microsoft Go `1.26.11` and Azure Linux distroless base
`3.0.20261116` by multi-architecture digest. This base contains
`prebuilt-ca-certificates 3.0.0-20.azl3` on AMD64 and ARM64, newer than the
`3.0.0-19.azl3` minimum for distrusting the compromised eMudhra/emSign CAs.
Go `1.26.11` retains the GO-2026-6809 fix and updates the standard library
beyond `1.26.10`; local development and CI use the same minimum Go version.
The dependency baseline also includes KEDA `2.21.0`, `golang.org/x/net`
`0.62.0`, and `golang.org/x/text` `0.43.0` for the additional dependency
findings. The obsolete `knative.dev/pkg` dependency is no longer required.
Rebuild and scan the final image on both architectures; updating module
versions alone is not evidence that every finding is fixed or reachable.

For Managed DALEC builds, apply the same security requirements to its separate
production spec. Verify the published image's `manager` Go build metadata and
CA package inventory on both architectures before rolling out a new chart.
Rebuilding or publishing a chart alone does not remediate running clusters.

```bash
kubectl create ns laboratory
kubectl create deployment -n laboratory piggie --image nginx
# unless disabled there will now be a pdb and a pdbwatcher that map to the deployment
# show a starting state
kubectl get pods -n laboratory
kubectl get poddisruptionbudget piggie -n laboratory -o yaml # should be allowed disruptions 0
kubectl get evictionautoscalers piggie -n laboratory -o yaml
# cordon
NODE=$(kubectl get pods -n laboratory -l app=piggie -o=jsonpath='{.items[*].spec.nodeName}')
kubectl cordon $NODE
# show we've scaled up
kubectl get pods -n laboratory
kubectl get poddisruptionbudget piggie -n laboratory -o yaml # should be allowed disruptions 1
kubectl get evictionautoscalers piggie -n laboratory -o yaml
# actually kick the node off now that pdb isn't at zero.
kubectl drain $NODE --delete-emptydir-data --ignore-daemonsets

```

Here's a drain of  Node on a to node cluster that is running the [aks store demo](https://github.com/Azure-Samples/aks-store-demo) (4 deployments and two stateful sets). You can see the drains being rejected then going through on the left and new pods being surged in on the right.

![Screenshot 2024-09-07 173336](https://github.com/user-attachments/assets/c7407ae5-6fcd-48d4-900d-32a7c6ca8b08)

## Shout out

This project originated as an intern project and is still available at [github.com/Javier090/k8s-pdb-autoscaler](https://github.com/Javier090/k8s-pdb-autoscaler).

## Contributing

This project welcomes contributions and suggestions.  Most contributions require you to agree to a
Contributor License Agreement (CLA) declaring that you have the right to, and actually do, grant us
the rights to use your contribution. For details, visit <https://cla.opensource.microsoft.com>.

When you submit a pull request, a CLA bot will automatically determine whether you need to provide
a CLA and decorate the PR appropriately (e.g., status check, comment). Simply follow the instructions
provided by the bot. You will only need to do this once across all repos using our CLA.

This project has adopted the [Microsoft Open Source Code of Conduct](https://opensource.microsoft.com/codeofconduct/).
For more information see the [Code of Conduct FAQ](https://opensource.microsoft.com/codeofconduct/faq/) or
contact [opencode@microsoft.com](mailto:opencode@microsoft.com) with any additional questions or comments.

## Trademarks

This project may contain trademarks or logos for projects, products, or services. Authorized use of Microsoft
trademarks or logos is subject to and must follow
[Microsoft's Trademark & Brand Guidelines](https://www.microsoft.com/en-us/legal/intellectualproperty/trademarks/usage/general).
Use of Microsoft trademarks or logos in modified versions of this project must not cause confusion or imply Microsoft sponsorship.
Any use of third-party trademarks or logos are subject to those third-party's policies.
