# Storage Bench — OpenShift Community Tools

> **Community project.** This is not officially supported by Red Hat.

A storage benchmarking tool for the OpenShift Console. Benchmark storage performance with FIO-based workloads against any storage backend. Includes RADOS tests for Ceph clusters. Run benchmarks directly from the console UI, watch live terminal output while tests run, and compare results over time with built-in history and charts.

## Features

- **RADOS Bench** — Low-level Ceph RADOS object store benchmark (write, sequential read, random read) with automatic test pool creation and cleanup. Multus-aware: detects the Ceph OSD network and annotates benchmark pods so they can reach OSDs on Multus subnets.
- **FIO Bench** — Flexible I/O tester for PVC-backed block storage. Supports 6 workload profiles (random read/write/mixed, sequential read/write/mixed) with configurable I/O depth, jobs, and duration. Benchmarks **any** StorageClass, Ceph or not, also on clusters without ODF.
- **ODF Detection** — Automatically detects whether ODF has a Ceph cluster; disables RADOS if not.
- **Free-space check** — Before a RADOS run, or a FIO run on Ceph storage, the runner checks Ceph's free space and refuses to start while any OSD or pool is nearfull, backfillfull or full, or when the run could push the fullest OSD past Ceph's nearfull ratio. The page shows the free space and the reason before you start.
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
| Version | `0.2.2` |
| Proxy alias | `benchmark-runner` |

## Image tags

Image tags follow the `<semver>-ocp<major.minor>` convention:

```
quay.io/openshift-community-tools/oct-storage-bench:0.2.2-ocp4.22
quay.io/openshift-community-tools/oct-storage-bench:0.2.2-ocp4.21
quay.io/openshift-community-tools/oct-storage-bench-runner:0.2.2-ocp4.22
quay.io/openshift-community-tools/oct-storage-bench-runner:0.2.2-ocp4.21
```

## Quick start

### Install via OCT Storefront

1. Open the OCT Storefront in the OpenShift Console.
2. Navigate to **Storage** → **Storage Bench** tile.
3. Click **Add** — the storefront creates the namespace, RBAC, deployments, and ConsolePlugin.
4. Reload the console when prompted.
5. Open **Community Tools** → **Storage** → **Storage Bench**.

Storage Bench installs on any cluster: FIO needs nothing else. RADOS needs ODF, and its first run grants Storage Bench access to the `openshift-storage` namespace, so a cluster admin starts it (see [RADOS access](#rados-access)).

Storage Bench 0.2.1 and later need storefront 1.7.0 or later. They reach the storefront through its catalog, without a storefront update: each release publishes its own install bundle (see [Releases](#releases)).

### Manual install

Each release from 0.2.1 on has one file with everything, its images pinned by digest:

```bash
oc apply -f https://raw.githubusercontent.com/openshift-community-tools/oct-storage-bench/v0.2.1/deploy/bundle.yaml
```

Or apply the manifests in `deploy/` one by one (they name images by tag):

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

The first RADOS run also grants Storage Bench itself access to `openshift-storage` with the permissions of the user who starts it, so a cluster admin must start it (see below).

### RADOS access

Storage Bench's RADOS permissions apply only in the Ceph namespace (`openshift-storage`), which exists only with ODF. So the install doesn't grant them: it has them as the ClusterRole `oct-storage-bench-rados`, bound nowhere, and nothing in `openshift-storage`. That is what lets Storage Bench install on clusters without ODF.

- **Before each RADOS run** (after the free-space check, before anything is created), the runner asks the API server whether it holds every rule of that ClusterRole in `openshift-storage`.
- **The first run grants it.** If a rule is missing, the runner creates the RoleBinding `oct-storage-bench-rados` in `openshift-storage` (label `app.kubernetes.io/managed-by=oct-storage-bench`), which binds the ClusterRole to its ServiceAccount, using the token of the user who started the run. The binding is owned by the namespace `oct-storage-bench`, so Kubernetes deletes it when that namespace is deleted. The API server allows that only for someone who may create RoleBindings there and holds those permissions (or may bind the ClusterRole), such as a cluster admin, so nobody gains access through Storage Bench. Until then the RADOS panel says that the first run grants access.
- **Anyone else** gets a message with the API server's reason and the command for a cluster admin to run instead:

  ```bash
  oc create rolebinding oct-storage-bench-rados -n openshift-storage \
    --clusterrole=oct-storage-bench-rados --serviceaccount=oct-storage-bench:benchmark-runner
  ```

- **A RoleBinding of that name that refers to another role or subject** stops the run, with the commands to replace it. If the binding is right but a rule is still missing, the ClusterRole is out of date: update Storage Bench.
- **Upgrading from 0.2.1 or earlier:** those versions installed a Role and RoleBinding `oct-storage-bench-rados` in `openshift-storage`. The storefront never deletes objects a new release drops, so they stay; they grant the same rules, and RADOS keeps working without a new grant. To move to the ClusterRole (optional), remove them when no RADOS run is in progress; the next RADOS run by a cluster admin grants access again:

  ```bash
  oc delete rolebinding,role oct-storage-bench-rados -n openshift-storage --ignore-not-found
  ```

- **Removing Storage Bench:** deleting the RoleBinding is part of uninstalling. It reads the Ceph admin keyring, and it is bound to the ServiceAccount by name: whoever can create a namespace `oct-storage-bench` and a ServiceAccount `benchmark-runner` in it later would get that access (as long as the ClusterRole exists). The binding the first RADOS run creates goes away with the namespace `oct-storage-bench` (owner reference). A binding created with the command above, by 0.2.1 or earlier, or by a user who couldn't read that namespace (the runner logs it) has no owner, so delete it yourself:

  ```bash
  oc delete rolebinding oct-storage-bench-rados -n openshift-storage --ignore-not-found
  ```

  Deleting the namespace with `--cascade=orphan` also leaves the binding without its owner: delete it by hand then too.

With another Ceph namespace (`CEPH_NAMESPACE`), all of this happens there.

## RADOS Bench details

- Without ODF, a RADOS run is refused with "ODF is not detected on this cluster; RADOS needs ODF" (the RADOS tile is disabled then too).
- Checks Ceph's free space first (see below); a refused run creates nothing.
- The first run grants Storage Bench access to `openshift-storage` (see [RADOS access](#rados-access)).
- Creates a **CephBlockPool** CR (`bench-test` by default; names start with `bench-`, and a name that is already a Ceph pool is refused unless it is a kept Storage Bench pool; 3 replicas). Right after a run, Ceph's figures still list the pool it deleted for a little while: the next run then shows "Waiting for the previous test pool to finish deleting..." (up to a minute) before it starts. The pool gets 32 PGs (autoscaler off for this pool, so the benchmark spreads over the OSDs instead of the 1 PG the autoscaler starts a new pool with) and a quota (`max_bytes`) of the run's write limit.
- Waits for the pool to be Ready (up to 5 min); the run fails if it isn't.
- Uses the **Ceph v20 toolbox image** (`quay.io/ceph/ceph:v20`).
- Authenticates via `rook-ceph-admin-keyring` or `rook-ceph-client.admin` secret.
- Runs Jobs in the **openshift-storage** namespace so pods inherit Multus networking.
- Detects Ceph Multus network from `rook-ceph-tools` or OSD pod annotations.
- Supports write, sequential read, and random read tests (30s per phase). The write test stops at its write limit (`--max-objects`, with no more threads than objects): 10 GiB by default, less when less is safe. Objects are 4K to 64M. Every rados command has a time limit, so a write blocked by a full pool fails the test instead of hanging.
- Progress shows the phase: checking free space, running each test, collecting results, removing the pool.
- Deletes its test pool after results (optional "Keep pool" checkbox), which removes the benchmark objects with it. Only a kept pool, or a pool that already existed, has its objects removed one by one (`rados cleanup`).
- If Rook doesn't remove the deleted test pool within 2 minutes (it doesn't delete pools while Ceph is HEALTH_ERR), the run shows a warning with the command that removes it. A pool that is still being deleted is never reused.
- If a rados test fails, the run fails with rados's error message instead of completing with that test's results missing.

## Free-space check

The runner reads Ceph's free space from the Ceph mgr's Prometheus metrics (`http://rook-ceph-mgr.<ceph namespace>.svc:9283/metrics`; ODF enables this mgr module), so the check needs no Ceph credentials. For FIO the namespace is the StorageClass's `clusterID`. A run is refused, before anything is created, when:

- Ceph is HEALTH_ERR, or any OSD or pool is nearfull, backfillfull or full (Ceph health checks `OSD_NEARFULL`, `OSD_BACKFILLFULL`, `OSD_FULL` and the `POOL_` ones);
- the run's worst-case write doesn't fit in the safe space. The safe space is what a pool can take before its fullest OSD reaches Ceph's **nearfull** ratio: Ceph's own figure for the full ratio (`avail_raw`, the raw bytes behind `MAX AVAIL`) minus `(full_ratio - nearfull_ratio) × raw capacity`, divided by the pool's replication. The worst-case write is the RADOS write limit, or the PVC size for FIO;
- the metrics can't be read (for RADOS, and for FIO on Ceph storage), or don't list the StorageClass's pool.

Ceph before version 20 doesn't export its nearfull and full ratios; the check then assumes the default margin between them (10% of the raw capacity) and says so. A FIO run on storage that isn't Ceph is not checked.

Right before writing, the RADOS bench pod checks again with the Ceph CLI: Ceph health, and every up and in OSD against Ceph's nearfull ratio. An OSD can receive the whole write when placement is uneven, so each one must have room for all of it. This check is exact, current, and works on every Ceph version.

## FIO Bench details

- On Ceph RBD or CephFS StorageClasses, checks the pool's free space first (see above).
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
| `CEPH_METRICS_URL` | `http://rook-ceph-mgr.<CEPH_NAMESPACE>.svc:9283/metrics` | Ceph mgr Prometheus endpoint for the free-space check |
| `RADOS_MAX_WRITE` | `10Gi` | Most a RADOS write test writes (at least `1Gi`); also the test pool's quota |
| `RADOS_POOL_PGS` | `32` | PG count of the temporary RADOS test pool (1-1024) |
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
- For RADOS only: ODF (OpenShift Data Foundation) with its Ceph cluster. FIO benchmarks any StorageClass and needs no ODF.
- The benchmark runner's own RBAC (`deploy/rbac.yaml`) is limited to the `oct-storage-bench` namespace, plus listing StorageClasses. Its RADOS permissions apply only in `openshift-storage`, once the first RADOS run has granted them (see [RADOS access](#rados-access)), and it reads only the named Rook secrets it needs.

## Releases

Each release publishes `deploy/bundle.yaml` at its `v<version>` tag, rendered from `deploy/` with the storefront's `scripts/render-module-bundle.sh`, which pins every image by digest. The storefront catalog points at that commit and checks the file's sha256, so a Storage Bench release doesn't need a storefront release. The maintainer steps are in [AGENTS.md](AGENTS.md) ("Releasing").

## License

Apache-2.0

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md): setup, `yarn verify`, testing on your own cluster, the project rules and what maintainers do at release.
