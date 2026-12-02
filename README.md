# Storage Bench — OpenShift Community Tools

> **Community project.** This is not officially supported by Red Hat.

A storage benchmarking tool for the OpenShift Console. Benchmark storage performance with FIO-based workloads against any storage backend. Includes RADOS tests for Ceph clusters. Run benchmarks directly from the console UI, watch live terminal output while tests run, and compare results over time with built-in history and charts.

## Features

- **RADOS Bench** — Low-level Ceph RADOS object store benchmark (write, sequential read, random read) with automatic test pool creation and cleanup. Multus-aware: detects the Ceph OSD network and annotates benchmark pods so they can reach OSDs on Multus subnets.
- **FIO Bench** — Flexible I/O tester for PVC-backed block storage. Supports 6 workload profiles (random read/write/mixed, sequential read/write/mixed) with configurable I/O depth, jobs, and duration. Works on **any** cluster with block storage — no ODF required.
- **ODF Detection** — Automatically detects ODF/Ceph availability; disables RADOS if not present.
- **Live Output** — Real-time terminal view of benchmark console output while running (poll-based, every 4s).
- **Cancel** — Cancel running benchmarks with full resource cleanup (K8s Jobs, PVCs, test pools).
- **History** — Browse past results stored in a ConfigMap. Add optional descriptions to label your runs.
- **Comparison** — Side-by-side comparison charts of multiple benchmark results with resizable columns.
- **Auto-comparison** — Automatic comparison with the previous benchmark result of the same type.

## Architecture

```
┌──────────────────────────────────────────────────────────┐
│  OpenShift Console                                       │
│  ┌────────────────────────────────────────────────────┐  │
│  │  oct-storage-bench plugin (PatternFly 6 React UI)  │  │
│  │  Route: /community-tools/storage/bench             │  │
│  └──────────────────┬─────────────────────────────────┘  │
│                     │ proxy                               │
│  ┌──────────────────▼─────────────────────────────────┐  │
│  │  benchmark-runner (Go sidecar, HTTPS 8443)         │  │
│  │  - Creates K8s Jobs for RADOS / FIO                │  │
│  │  - Manages Ceph test pools (CephBlockPool CR)      │  │
│  │  - Streams live pod logs                           │  │
│  │  - Stores results in ConfigMap sb-bench-results    │  │
│  └──────────────────┬─────────────────────────────────┘  │
│                     │                                     │
│  ┌──────────────────▼─────────────────────────────────┐  │
│  │  Benchmark Jobs                                    │  │
│  │  RADOS: openshift-storage ns (Ceph toolbox v20)    │  │
│  │  FIO:   oct-storage-bench ns (cloud-bulldozer/fio) │  │
│  └────────────────────────────────────────────────────┘  │
└──────────────────────────────────────────────────────────┘
```

## Plugin identifiers

| | Value |
| --- | --- |
| Plugin ID | `oct-storage-bench` |
| Route | `/community-tools/storage/bench` |
| Namespace | `oct-storage-bench` |
| Version | `0.2.0` |
| Proxy alias | `benchmark-runner` |

## Image tags

Image tags follow the `<semver>-ocp<major.minor>` convention:

```
quay.io/openshift-community-tools/oct-storage-bench:0.2.0-ocp4.22
quay.io/openshift-community-tools/oct-storage-bench:0.2.0-ocp4.21
quay.io/openshift-community-tools/oct-storage-bench-runner:0.2.0-ocp4.22
quay.io/openshift-community-tools/oct-storage-bench-runner:0.2.0-ocp4.21
```

## Quick start

### Install via OCT Storefront

1. Open the OCT Storefront in the OpenShift Console.
2. Navigate to **Storage** → **Storage Bench** tile.
3. Click **Add** — the storefront creates the namespace, RBAC, deployments, and ConsolePlugin.
4. Reload the console when prompted.
5. Open **Community Tools** → **Storage** → **Storage Bench**.

### Manual install

```bash
oc apply -f deploy/namespace.yaml
oc apply -f deploy/rbac.yaml
oc apply -f deploy/service.yaml
oc apply -f deploy/deployment.yaml
oc apply -f deploy/networkpolicy.yaml
oc apply -f deploy/consoleplugin.yaml
```

### Who can run benchmarks

The runner checks every request with the signed-in user's own permissions:

- Viewing the page, StorageClasses, logs and saved results needs `list` on StorageClasses (any user who can pick storage in the console).
- **FIO** needs permission to create PVCs and Jobs in `oct-storage-bench`; cancelling needs `delete` on its Jobs.
- **RADOS** needs permission to create CephBlockPools and Jobs in `openshift-storage` (the bench Job uses the Ceph admin keyring); cancelling needs `delete` on Jobs there.
- Deleting a saved result needs `update` on the ConfigMap `sb-bench-results` in `oct-storage-bench`.

Cluster admins can do all of this. To let others run FIO benchmarks, for example: `oc adm policy add-role-to-user edit <user> -n oct-storage-bench`.

## RADOS Bench details

- Creates a **CephBlockPool** CR (`bench-test` by default, 3 replicas). Ceph's PG autoscaler sets its PG count, as for any other ODF pool.
- Waits for PG distribution before starting (up to 5 min timeout).
- Uses the **Ceph v20 toolbox image** (`quay.io/ceph/ceph:v20`).
- Authenticates via `rook-ceph-admin-keyring` or `rook-ceph-client.admin` secret.
- Runs Jobs in the **openshift-storage** namespace so pods inherit Multus networking.
- Detects Ceph Multus network from `rook-ceph-tools` or OSD pod annotations.
- Supports write, sequential read, and random read tests (30s per phase).
- Auto-cleans up test pool after results (optional "Keep pool" checkbox).
- If a rados test fails, the run fails with rados's error message instead of completing with that test's results missing.

## FIO Bench details

- Creates a **temporary PVC** from the selected StorageClass (deleted after run).
- Runs Jobs in the **oct-storage-bench** namespace.
- 6 workload profiles: `randread`, `randwrite`, `randrw` (70/30), `read`, `write`, `rw` (50/50).
- Live ETA progress via `--eta=always --eta-newline=5`.
- JSON results extracted via `FIO_RESULT` markers in pod output.
- Each job's test file is sized from the PVC: 80% of it shared between the jobs, at most 2 GiB per job. A PVC too small for the job count is refused.
- If fio reports an error (for example no space left on device) or completes no I/O, the run fails with fio's message instead of showing numbers.
- Parses throughput, IOPS, and latency percentiles (p50, p95, p99).

## Configuration

| Parameter | Default | Description |
| --- | --- | --- |
| `RADOS_TOOLBOX_IMAGE` | `quay.io/ceph/ceph:v20` | Ceph toolbox image for RADOS jobs |
| `FIO_IMAGE` | `quay.io/cloud-bulldozer/fio:latest` | FIO container image |
| `CEPH_NAMESPACE` | `openshift-storage` | Namespace where Ceph/ODF is installed |
| `NAMESPACE` | `oct-storage-bench` | Plugin namespace for FIO jobs and results |
| `TLS_CERT` | `/var/serving-cert/tls.crt` | TLS certificate path |
| `TLS_KEY` | `/var/serving-cert/tls.key` | TLS key path |
| `AUTH_MODE` | `enforce` (set in `deploy/deployment.yaml`) | Permission checks: `enforce`, or `audit` to only log what would be denied |

## Development

```bash
# Install dependencies
yarn install

# Build production bundle
yarn build

# Start dev server (with OpenShift Console bridge)
yarn start

# Type check
yarn ts-check

# Lint
yarn lint
```

## Requirements

- OpenShift 4.21+ (PatternFly 6)
- ODF/Rook-Ceph installed (for RADOS bench; FIO works without it)
- The benchmark runner's own RBAC (`deploy/rbac.yaml`) is limited to the `oct-storage-bench` and `openshift-storage` namespaces, plus listing StorageClasses; it reads only the named Rook secrets it needs

## License

Apache-2.0

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md): setup, `yarn verify`, testing on your own cluster, the project rules and what maintainers do at release.
