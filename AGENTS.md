# AGENTS.md — Storage Bench (OCT extension)

This is **OpenShift Community Tools (OCT)**, a **community project**, not an official Red Hat supported product. Do not describe it as official Red Hat software.

This repository is the **Storage Bench** ConsolePlugin: a storage benchmarking tool for the OpenShift Console. Benchmark storage performance with FIO-based workloads against any storage backend. Includes RADOS tests for Ceph clusters. Compare results over time. It is the first tool in the **Storage** category.

## How this module fits OCT

This repository is an OCT extension. Build and release it as the guide says: **[Building an OCT extension](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md)** (oct-storefront `docs/extension-standard.md`). When this file and the guide disagree, the guide wins; fix this file. The exception: released identifiers on the do-not-break list below (routes, proxy aliases, ports, Service and ServiceAccount names) stay as they are, even where they differ from the guide's conventions.

- **Shape:** plugin plus a backend: the `benchmark-runner` sidecar behind the console proxy, on `backend-security-kit`, with its RBAC.
- **Catalog entry:** oct-storefront `catalog/tools/oct-storage-bench.yaml`. After editing it, run `python3 scripts/gen-catalog.py` there; `catalog/community.yaml` is generated from the tool files and never edited by hand.
- **Current release model: module-owned bundle, since 0.2.1.** Each release publishes a digest-pinned `deploy/bundle.yaml` at its `v<x.y.z>` tag, and the catalog rows pin it by `deployURL` and `deploySHA256`. A release needs a catalog pull request but no storefront release ("Releasing" below). The storefront's `catalog/deploy/oct-storage-bench.yaml` is frozen at 0.2.0, which the older rows still install from.

## Identifiers

| | Value |
| --- | --- |
| Plugin ID / ConsolePlugin / `package.json` `consolePlugin.name` | **`oct-storage-bench`** |
| Image (plugin) | `quay.io/openshift-community-tools/oct-storage-bench:0.2.2-ocp4.22` (`<semver>-ocp<major.minor>`) |
| Image (sidecar) | `quay.io/openshift-community-tools/oct-storage-bench-runner:0.2.2-ocp4.22` |
| i18n | `plugin__oct-storage-bench` |
| Proxy | `/api/proxy/plugin/oct-storage-bench/benchmark-runner` |
| CSS prefix | `sb-` |

**Migration:** lab clusters that still run `oct-odf-benchmark` must reinstall (remove the old ConsolePlugin, delete the old namespace `oct-odf-benchmark`, apply new manifests under `oct-storage-bench`). Changing the plugin ID is a breaking install.

Display name is **Storage Bench**.

**Installs without ODF.** `deploy/` (and so the release bundle) has no object outside `oct-storage-bench`: the storefront refuses a bundle whose objects need a namespace that neither the bundle creates nor the cluster has, and `openshift-storage` exists only with ODF. The RADOS rules are the ClusterRole `oct-storage-bench-rados`, which the bundle doesn't bind; the first RADOS run binds it in the Ceph namespace with the caller's token (see "RADOS access"). FIO works on any cluster. Up to 0.2.1 the bundle had a Role and RoleBinding in `openshift-storage`, so it needed ODF even for FIO; `TestBundleNeedsNoODF` keeps that from coming back.

**Current version:** `0.2.2` (package.json / consolePlugin.version).

## Architecture

| Piece | Role |
| --- | --- |
| Console dynamic plugin (`src/`, `console-extensions.json`) | Storage benchmark routes only. PatternFly 6 UI with tile-based layout (Windows Builder pattern). |
| Plugin nginx container (`Containerfile`, `deploy/`) | Serves webpack `dist/`. ConsolePlugin **oct-storage-bench**. |
| Benchmark runner (`benchmark-runner/`) | In-cluster Go sidecar that creates Kubernetes Jobs for RADOS bench and FIO benchmarks, manages test pools, detects ODF, streams live logs, supports cancellation. |

## Exposed modules

| Module | Route | Description |
| --- | --- | --- |
| `StorageBenchPage` | `/community-tools/storage/bench` | Main page with RADOS Bench and FIO Bench tiles (accordion pattern), benchmark configuration, live output, results, and history. |

## Benchmark modes

### RADOS Bench

- **Runs Jobs in the `openshift-storage` namespace** so pods inherit the Ceph/Multus network.
- **Multus detection:** `cephMultusAnnotation()` checks `rook-ceph-tools` pods first (simple `k8s.v1.cni.cncf.io/networks` string annotation), then falls back to OSD pods (JSON array with public + cluster networks). Only the public network is selected (contains `"public"` in the NAD name). The annotation is applied to the bench pod template so it can reach OSDs on the Multus subnet.
- **Ceph v20 toolbox image:** `quay.io/ceph/ceph:v20` (env `RADOS_TOOLBOX_IMAGE`).
- **ODF first:** without ODF (as "ODF detection" tells) a RADOS start gets a 409 "ODF is not detected on this cluster; RADOS needs ODF." before any other check, and `GET /api/v1/capacity?type=rados` answers `cephBacked: false, ok: false` with that reason (`radosUnavailable`).
- **Free-space check first** (`capacity.go`, see "Free-space check" below): a refused run gets a 409 and creates nothing.
- **Pool lifecycle:** create → wait for Ready (up to 5 min; the run fails if the pool isn't Ready, since it may not have its PG count and quota yet) → bench → delete the pool.
  - Pool names must start with `bench-` (400 otherwise). Rook adopts an existing Ceph pool of the CR's name and would set the test pool's PG count and quota on it, so a name Ceph's metrics list is checked against its CephBlockPool (`poolStatusOf`), after the access check (so the runner can read the CRs) and before anything is created. Order of a start: ODF, the one-run lock, free space (health and sizes), access check and grant, pool name, then the run.
    - A CephBlockPool with the managed label is reused; one without it is refused (409, "isn't a Storage Bench test pool"); a CephBlockPool that can't be read is refused with the reason (409, "can't tell").
    - Listed but **no CephBlockPool**: most likely the pool of the run that just ended, which the mgr metrics list for a while after Rook deleted it (back-to-back runs hit this). The run starts and first shows "Waiting for the previous test pool to finish deleting...", reading the metrics every poll for up to 60 s (`poolUnlistWait`). If the pool goes, it runs; if not, it fails as a pool that isn't Storage Bench's. Nothing is created before that.
    - `GET /api/v1/capacity?type=rados` refuses only a foreign CephBlockPool; a listed pool without one, or one it can't read yet (before the grant), gets a `note` instead.
  - Creates a `CephBlockPool` CR (`bench-test` by default, configurable name; 3 replicas, failure domain host) with `parameters` `pg_autoscale_mode: off`, `pg_num: 32` (env `RADOS_POOL_PGS`, 1-1024) and `quotas.maxSize` = the run's write limit. The autoscaler starts a new pool at 1 PG, which put a whole benchmark on 3 OSDs and filled one of them (0.2.0). Older UIs send `pgCount`; it is ignored.
  - Labels the pool `oct-storage-bench/managed: true`; `cleanupTestPool` refuses to delete pools without that label.
  - Optional "Keep pool" checkbox skips cleanup.
  - A pool the run created and doesn't keep is deleted as a whole, so the script skips `rados cleanup` (removing the objects one by one took minutes with the progress stuck at 95%). A kept pool, or one that already existed ("already exists, reusing"), still gets `rados cleanup`. A pool that exists but is being deleted is never reused (the run fails and says so).
  - Cleanup order: Job, then the `ceph-bench-config` Secret, then the pool, after which the run waits up to 2 minutes (`poolDeleteWait`) for the pool to go. Rook doesn't delete pools while Ceph is HEALTH_ERR (for example an OSD is full), so a full cluster can't free the space itself. Then the run's status gets a `warning` with the command to remove the pool in Ceph (`ceph osd pool rm <pool> <pool> --yes-i-really-really-mean-it`); a delete call that fails gets a warning too. Every path that fails or completes the run cleans up first, so the warning is in the final status. A cancel is final at once; the UI waits for the lock to be released, then reads the status again for the warning.
- **Keyring auth:** reads `rook-ceph-admin-keyring` secret (field `keyring`, pre-formatted) first; falls back to `rook-ceph-client.admin` secret (field `key`, wraps it in `[client.admin]` block). FSID from `rook-ceph-mon` secret. Monitor endpoints from `rook-ceph-mon-endpoints` ConfigMap with `[v2:]` wrapper stripping for `rook-ceph-config` compatibility.
- Writes `ceph.conf` and the keyring to the **Secret** `ceph-bench-config` in the Ceph namespace (recreated each run for credential rotation), mounted as `/etc/ceph` in the bench pod. The run deletes it when it ends (success, failure, timeout or cancel; the delete carries the Secret's UID so a late run never removes the next run's copy). At startup the runner deletes a leftover `ceph-bench-config` Secret, and the `ceph-bench-config` ConfigMap that versions up to 0.1.2 left behind.
- Runs `rados bench <pool> <duration> <mode>` with internal 30s duration per phase. Modes: `write`, `seq` (sequential read), `rand` (random read). `seq` and `rand` read the objects `write --no-cleanup` leaves in the same run, so the request must include `write` (400 otherwise; the UI disables them without it); the runner dedupes the tests and runs them as write, seq, rand.
- The script (arguments: pool threads size duration cleanup max-objects write-bytes tests...) first prints `=== RADOS CHECK ===` and checks Ceph with the CLI. It prints `=== RADOS REFUSED ===` with the reason and exits 3 (the run fails with that reason alone) when Ceph is HEALTH_ERR, any `OSD_`/`POOL_` `NEARFULL`/`BACKFILLFULL`/`FULL` check is active (muted or not, like the runner's check), or any up and in OSD has less room than write-bytes before the nearfull ratio (`ceph osd df -f json`, `ceph osd dump -f json`, jq; stderr goes to separate files and their error is shown). It also refuses when it can't read or check the OSDs' usage, or finds no up and in OSD in it. An OSD holds at most one copy of each object, so it can receive the whole write when placement is uneven; this check is exact and current and works on every Ceph version. The write test has `--max-objects` (90% of the write limit in objects, so it stays under the pool quota) and `-t` at most that many (rados starts one write per thread before it checks the cap; the result's `config.threads` is the count used). Every `rados` command runs under `timeout -k 10` (duration + 120 s; 900 s for cleanup), and `=== RADOS CLEANUP ===` precedes `rados cleanup` when it runs.
- **Progress** comes from the last marker in the pod log, read each poll: "Starting the benchmark pod...", "Checking Ceph free space...", "Running write (1/3)...", "Cleaning up benchmark objects...", then "Collecting results..." and "Cleaning up test pool...".
- Parses throughput (MB/s), IOPS, avg/stddev/min/max latency via regex.
- **Failures:** a failed test doesn't stop the later tests or `rados cleanup` (every `=== RADOS <MODE> ===` marker and its output is still printed), but the script exits non-zero, so the Job fails. The parser fails the run when a test's section is missing, has no `Bandwidth (MB/sec)` summary, or shows no I/O; the error names the test and the last lines rados printed. The Job, test pool (unless "Keep pool") and Ceph config Secret are still removed. A failed run is not saved to History.

### FIO Bench

- **Runs Jobs in the `oct-storage-bench` namespace** (env `NAMESPACE`).
- **Creates a temporary PVC** (`fio-bench-<id>`) from the selected StorageClass; PVC is deleted after the benchmark completes or is cancelled.
- **Workload profiles:** `rand-read` (4k randread), `rand-write` (4k randwrite), `rand-mixed` (4k randrw 70/30), `seq-read` (128k read), `seq-write` (128k write), `seq-mixed` (128k rw 50/50). Uses `libaio` engine, `direct=1`.
- **Test file size** (`fioFileBytes` in `jobs.go`): each fio job's file is an equal share of 80% of the PVC (room for filesystem overhead), rounded down to whole MiB and capped at 2 GiB per job (the old fixed size). `--unlink=1` deletes each workload's files when it ends, so every workload gets the whole PVC. A request whose share would be under 16 MiB (for example 1Gi with 64 jobs) gets a 400, and so does a custom block size larger than the per-job file. Every PVC size, job count and block size the UI offers fits.
- **Failures:** the script runs every workload, but exits with fio's non-zero status so the Job fails. The parser fails the run when a workload's JSON has a non-zero `error`, no completed I/O (`total_ios`), or is missing; the error names the workload, fio's errno and the `fio: ...` lines it printed. A failed run is not saved to History.
- **Live ETA progress:** `--eta=always --eta-newline=5` forces ETA output without a TTY and prints each update on its own line (newline instead of `\r`) so Kubernetes pod logs capture them properly.
- **JSON results via FIO_RESULT markers:** FIO writes JSON to `/tmp/fio-<wl>.json` (via `--output-format=json --output=FILE`). After each workload, an `=== FIO_RESULT <workload> ===` marker is echoed, followed by `cat` of the JSON file. The parser locates these markers, extracts the JSON block, and parses throughput (KB/s → MB/s), IOPS, and latency percentiles (p50/p95/p99 from `clat_ns.percentile`). Mixed workloads weight latency by IOPS share.
- Does **not** use `--status-interval` (corrupts JSON output file with intermediate dumps).
- FIO image: `quay.io/cloud-bulldozer/fio:latest` (env `FIO_IMAGE`).
- Benchmarks any StorageClass, Ceph or not, also on a cluster without ODF (no `openshift-storage`): FIO never touches the Ceph namespace, and the free-space check passes storage that isn't Ceph (`cephBacked: false`).

## Free-space check

Before a RADOS run, and a FIO run on a Ceph RBD or CephFS StorageClass, the start handler checks Ceph's free space (`capacity.go`) and refuses with a 409 (nothing created, no lock taken) when the run isn't safe. `GET /api/v1/capacity?type=rados&poolName=` (which also checks the `bench-` name rule) or `?type=fio&storageClass=&pvcSize=` returns the same verdict, so the UI shows the free space and the reason before a run (`CapacityNotice.tsx`; the Run button is disabled while refused).

- **Source:** the Ceph mgr Prometheus metrics of the Ceph cluster's namespace: `CEPH_NAMESPACE` for RADOS, the StorageClass's `clusterID` for FIO, falling back to `CEPH_NAMESPACE` when there is no `rook-ceph-mgr` Service there (DNS "no such host"; the pools must still be listed) (`CEPH_METRICS_URL` overrides the URL for `CEPH_NAMESPACE`; default `http://rook-ceph-mgr.<namespace>.svc:9283/metrics`). No Ceph credentials and no extra RBAC; the runner has no egress NetworkPolicy. Metrics that can't be read refuse the run (RADOS, and FIO on Ceph).
- **Refused** while Ceph is HEALTH_ERR (Rook neither creates nor deletes pools then) or `ceph_health_detail` has `OSD_NEARFULL`, `OSD_BACKFILLFULL`, `OSD_FULL`, `POOL_NEARFULL`, `POOL_BACKFILLFULL` or `POOL_FULL` active.
- **Ceph before 20** exports no `ceph_osd_nearfull_ratio`/`ceph_osd_full_ratio`: the check then assumes the default margin between them (0.10, ODF's and upstream's 0.85 − 0.75) and says so in the verdict's `note`. For RADOS the bench pod's per-OSD check (with the real ratios) is authoritative. Misordered ratios give a margin of 0.
- **Safe space** (stored bytes) = (`ceph_pool_avail_raw` − (`ceph_osd_full_ratio` − `ceph_osd_nearfull_ratio`) × `ceph_cluster_total_bytes`) / replication (from `ceph_pool_metadata` description `replica:N` or `ec:K+M`). `avail_raw` is Ceph's own figure for the raw bytes the pool's rule can take before its fullest OSD reaches the full ratio, so this is what it can take before the fullest OSD reaches nearfull (assuming data spreads by OSD size; counting all OSDs in the total errs on the safe side). RADOS uses the smallest `avail_raw` of any pool (its pool doesn't exist yet) and 3 replicas; FIO uses the StorageClass's pools (`parameters.pool` and an RBD `dataPool`, the smaller safe space of the two; `<fsName>-data0` for CephFS), and is refused when the metrics don't list one of them (rather than using another pool's figure).
- **Worst-case write:** RADOS writes as fast as it can for 30 s, so threads × object size × duration bounds nothing; its write limit is `min(RADOS_MAX_WRITE (10Gi), safe space)`, enforced by `--max-objects` (with no more threads than objects) and the pool quota, and a limit under 1 GiB is refused. RADOS objects are at least 4K (smaller objects take more raw space per byte than the limit assumes). FIO: the PVC size (fio writes up to 80% of it; RBD keeps written blocks until the PVC is deleted); refused when larger than the safe space.
- Storage that isn't Ceph isn't checked.

## ODF detection

On page load, the frontend calls `GET /api/v1/odf-status` (`available`, `message`, `accessGranted`). The sidecar checks for the `rook-ceph-mon` secret in the Ceph namespace or a `StorageCluster` CR there. Both reads need the runner's RADOS access, which the first RADOS run grants; before that (and on a cluster without ODF) the API server refuses them, so the sidecar looks for a Ceph RBD or CephFS StorageClass of that Ceph cluster instead (`hasCephStorageClass`: its `clusterID` is the Ceph namespace, or its provisioner starts with `<ceph namespace>.`, since the clusterID can be a hash; it may list StorageClasses anyway). Found that way, the answer has `accessGranted: false` and a `message` saying the first RADOS run grants access, which the RADOS panel shows before a run; the page reads the status again once a RADOS start has been accepted (`onStartAccepted`), keeping the status it has when that read fails. If ODF is not found, the RADOS tile is disabled with a message ("ODF not detected"), a RADOS start is refused with a 409 saying so (see "RADOS Bench"), and the startup cleanup logs "ODF not detected; RADOS is unavailable".

## Benchmark Job commands

Both Jobs run a **fixed shell script** (`radosScript`, `fioScript` in `benchmark-runner/jobs.go`). Request values are passed as separate arguments (`$1`, `$2`, ...) and never become part of the script text, and the handlers validate every field first (`validate.go`): sizes like `4M`/`64k`, Kubernetes names for the pool and StorageClass, known test and workload ids, and numeric ranges. Invalid input gets a 400 with a message naming the field. Do not build shell strings from request values.

A benchmark Job that doesn't finish within its run time plus a generous allowance (30 min, plus 10 min per test) fails with a timeout message and is cleaned up, so a pod stuck Pending can't hold the one-benchmark-at-a-time lock forever.

## Cancel support

Both benchmark types support cancellation via `DELETE /api/v1/bench/{id}`. The handler marks the run cancelled and cancels its context; nothing else. The run's goroutine owns all cleanup: however it ends (success, failure, timeout or cancel, even during pool creation) it deletes its K8s Job (with `Background` propagation), the PVC for FIO, the test pool for RADOS unless "Keep pool" was checked, and the Ceph config Secret. A run's end state is final: a poll that was already under way can't turn "cancelled" into "failed" or "completed" (`benchmarkJob.finished`), and a run cancelled while pending never starts. Only one benchmark runs at a time: a run holds the lock (`benchmarkJob.active`) from `startBenchmark`, which checks and registers under one lock, until its goroutine has finished cleaning up, so a new run can't start while the previous one's pool is still being deleted.

## Live output

While a benchmark runs, the frontend shows a collapsible "Live Output" terminal panel that polls `GET /api/v1/bench/logs/{id}` every 4 seconds. The sidecar reads the last 100 lines of the benchmark pod's stdout. `\r` characters are normalized to `\n` so FIO ETA progress renders correctly. FIO_RESULT JSON blocks are filtered out of live display via `filterLiveLogLines()`.

## Access control

- **Who may do what:** the runner uses [backend-security-kit](https://github.com/openshift-community-tools/oct-storefront/tree/main/backend-security-kit) and ships `AUTH_MODE=enforce`. The ConsolePlugin proxy forwards the user's token (`authorization: UserToken`), and every route is checked with the caller's own permissions (permission table `apiRoutes()` in `handlers.go`). The rule is "what you would need to do the same with `oc`":

  | Route | Caller needs |
  | --- | --- |
  | `GET` status, StorageClasses, capacity, active, logs, results | `list storageclasses` (any user who can pick storage in the console) |
  | `POST /api/v1/bench/fio` | `create persistentvolumeclaims` and `create jobs` in `oct-storage-bench` |
  | `POST /api/v1/bench/rados` | `create cephblockpools` and `create jobs` in `openshift-storage`; the first run also creates the RoleBinding that grants the runner its RADOS rules there, with the caller's token (see "RADOS access"), so it needs a cluster admin |
  | `DELETE /api/v1/bench/{id}` | `delete jobs` in the namespace the run's Job is in |
  | `DELETE /api/v1/results/{id}` | `update` ConfigMap `sb-bench-results` in `oct-storage-bench` |

  A cluster admin can override the mode in the cluster policy (`backends.oct-storage-bench.authMode`).
- **Network:** the NetworkPolicy `benchmark-runner-console-only` lets only the console reach the API port (8443) and kubelet probes reach the health port (8080). The runner Deployment's liveness probe is `GET /healthz` and its readiness probe `GET /readyz`, both on 8080.

## RBAC

The sidecar's `benchmark-runner` ServiceAccount has only what the code uses (`deploy/rbac.yaml`; the test `TestEveryAPICallIsAllowedByRBAC` checks every API call the runner makes with its own token against it, with the RADOS RoleBinding in place; the SelfSubjectAccessReviews of "RADOS access" are allowed for every account by Kubernetes' `system:basic-user`):

- **ClusterRole** `oct-storage-bench`: `storageclasses` list.
- **Role** `oct-storage-bench` in `oct-storage-bench` (FIO and results):
  - `batch/jobs`: get, create, delete
  - `pods`: list; `pods/log`: get
  - `persistentvolumeclaims`: create, delete
  - `configmaps`: get, create, update (results)
- **ClusterRole** `oct-storage-bench-rados`, **not bound in the bundle** (RADOS, ODF detection and the startup cleanup, in the Ceph namespace only, once the first RADOS run has bound it there with RoleBinding `oct-storage-bench-rados`; see "RADOS access"):
  - `batch/jobs`: get, create, delete
  - `pods`: list; `pods/log`: get
  - `secrets` get, by name only: `rook-ceph-mon`, `rook-ceph-admin-keyring`, `rook-ceph-client.admin`, `rook-ceph-config`
  - `configmaps` get, by name: `rook-ceph-mon-endpoints`
  - `secrets` create, and delete by name `ceph-bench-config` (no get)
  - `configmaps` delete by name `ceph-bench-config` (startup cleanup of the old ConfigMap)
  - `ceph.rook.io/cephblockpools`: get, create, delete
  - `ocs.openshift.io/storageclusters`: list

## RADOS access

The RADOS rules can't be bound in the bundle (see the top of this file), so the runner binds them itself at the first RADOS run, as OCT Bare Metal does for its image namespaces (`benchmark-runner/access.go`):

- **When:** in `handleStartRadosBench`, after the free-space check (a refused run grants nothing) and before the pool-name check and anything created; nothing else checks or grants.
- **Check:** one SelfSubjectAccessReview per rule of the ClusterRole (each verb, resource and name, `radosAccess`; `TestRadosAccessMatchesTheClusterRole` keeps the list and the ClusterRole the same) in the Ceph namespace, as the runner. Which binding grants them doesn't matter, so the Role and RoleBinding that 0.2.1 and earlier installed work too.
- **Grant:** when a rule is missing, the runner creates RoleBinding `oct-storage-bench-rados` in the Ceph namespace (ClusterRole `oct-storage-bench-rados` to ServiceAccount `oct-storage-bench:benchmark-runner`, labels `app.kubernetes.io/part-of` and `app.kubernetes.io/managed-by: oct-storage-bench`) with the caller's token (`auth.UserToken`, a client with no fallback to the ServiceAccount). The API server allows it only for someone who may create RoleBindings there and holds the rules (or may `bind` the ClusterRole): a cluster admin. The runner's own RBAC needs nothing for this. A mutex makes check-and-grant one step.
  - **Owner:** the binding has an ownerReference to the cluster-scoped Namespace `oct-storage-bench` (its UID, read with the caller's token; no `blockOwnerDeletion`), so the garbage collector deletes it with that namespace. Otherwise whoever recreates the namespace and ServiceAccount later would inherit read access to the Ceph admin keyring. When the API server answers Forbidden or NotFound for the Namespace, the binding is created without the owner and, once created, the runner logs that; any other failure to read it is a 502 and nothing is created.
  - **Wait:** after a real create, and after AlreadyExists with a correct binding that grants nothing yet (another runner pod or an admin may have just created it), it checks again until the binding applies (up to 10 × 500 ms). A correct binding that grants some rules but not all gets no wait.
- **Answers** (409 with the explanation; 502 when a review itself fails or the create fails for another reason than permissions; never 403, whose text the console replaces with its own):
  - the caller can't grant: what is missing, the API server's reason (for example "attempting to grant RBAC permissions not currently held") and the `oc create rolebinding ...` command;
  - a RoleBinding of that name with another roleRef or subject: the commands to replace it;
  - the binding of 0.2.1 and earlier (roleRef Role) whose Role is missing or out of date: `oc delete rolebinding,role oct-storage-bench-rados -n <ceph ns> --ignore-not-found` when no RADOS run is in progress, then the next admin run grants;
  - the right binding (read with the caller's token) while a rule is still missing (CephBlockPool create allowed, a later rule not, or still missing after the wait): ClusterRole out of date, update Storage Bench. A correct binding with extra subjects works, with a warning in the log;
  - CephBlockPool create allowed but a later rule not, and the caller can't grant (so the binding wasn't read): the role behind the runner's binding is missing rules.
- **Before the grant**, reads in the Ceph namespace are refused: ODF detection falls back to StorageClasses (see "ODF detection"), the startup cleanup logs one line and stops, and the page's capacity check, which can't read CephBlockPools yet, notes a listed pool name it can't attribute (`poolUnknown`) instead of refusing it; the run checks the name after the grant.
- **Upgrade from 0.2.1:** its Role and RoleBinding stay (the storefront never deletes dropped objects); same name as the new binding, same rules. The README gives the optional cleanup.
- **Uninstall:** the runtime RoleBinding goes with the namespace `oct-storage-bench` when it has its owner reference. Without one (made by hand, by 0.2.1, or by a caller who couldn't read the Namespace), deleting it is part of uninstalling; the README gives the command.
- **Storefront security review:** it sees the unbound ClusterRole (rated as if cluster-wide, finding `rbac-unbound-clusterrole`) and declares the binding in `spec.security.privileged.runtimeCreates`, like Bare Metal.
- Tests: `access_test.go` (grant with owner, grant without reading the Namespace, a failed Namespace read, refused grant with the API's reason, wrong binding, extra subjects, out-of-date ClusterRole, wait after create, a binding created by others meanwhile, concurrent first runs, a failed review, a failed create, the old Role, ODF detection from StorageClasses, FIO without ODF). The fake cluster enforces RBAC in `openshift-storage` from its RoleBindings and answers the runner's access reviews the same way.

## Results storage (History)

- Results stored in ConfigMap **`sb-bench-results`** in the `oct-storage-bench` namespace.
- Each result is a JSON entry keyed by benchmark ID, containing: `id`, `benchmarkType`, `description`, `timestamp`, `status`, `result` (structured metrics), and `logs` (raw output).
- The **description field** is user-provided at benchmark start (optional text label for the run).
- Frontend History tab loads results via `GET /api/v1/results` and sorts by timestamp descending.
- **Comparison charts** allow side-by-side comparison of multiple historical results.
- Individual results can be deleted via `DELETE /api/v1/results/{id}`.
- **Resizable columns** in the history table.

## Sidecar API endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/odf-status` | Check ODF/Ceph availability |
| `GET` | `/api/v1/storageclasses` | List StorageClasses |
| `GET` | `/api/v1/capacity` | Free-space check for a planned run (`type=rados&poolName=`, or `type=fio&storageClass=&pvcSize=`) |
| `GET` | `/api/v1/bench/active` | Check if a benchmark is running (mutual exclusion) |
| `POST` | `/api/v1/bench/rados` | Start RADOS benchmark |
| `POST` | `/api/v1/bench/fio` | Start FIO benchmark |
| `GET` | `/api/v1/bench/status/{id}` | Poll benchmark status (progress %, result, error) |
| `GET` | `/api/v1/bench/logs/{id}` | Get live pod logs (last 100 lines, filtered) |
| `DELETE` | `/api/v1/bench/{id}` | Cancel running benchmark |
| `GET` | `/api/v1/results` | Get historical results from ConfigMap |
| `DELETE` | `/api/v1/results/{id}` | Delete a single historical result |
| `GET` | `/healthz` | Health check (HTTP 8080 and HTTPS 8443, no auth); `/readyz` on 8080 |

## OpenShift and extension versions

- Git: `main` tracks the newest supported minor (currently **4.22**). Optional `ocp-4.22`, `ocp-4.21`.
- Images: `oct-storage-bench:0.2.2-ocp4.22` and `:0.2.2-ocp4.21`; runner `oct-storage-bench-runner` with same pair.
- **Always publish both** OpenShift minor tags (same digest if bits match).
- PatternFly 6 on 4.22; do not mix PF majors on one branch.

## Navigation (React Router v6 via v5-compat)

This plugin **does not** register the Community Tools section or hubs. Open from the storefront Storage tile or directly:

- `/community-tools/storage/bench`

## PatternFly 6

- Import from `@patternfly/react-core` ^6. Do **not** import PatternFly CSS.
- Prefix new CSS `sb-`. Include `CommunityDisclaimer` on tool pages.
- Disclaimer title: "Community project. Not officially supported by Red Hat."

## Companion images

The runner is a second image in `deploy/deployment.yaml`, released with the plugin under the same version. When bumping either image, update `deploy/deployment.yaml` and this section.

| Image | Current version | Quay repo |
| --- | --- | --- |
| `oct-storage-bench-runner` | **0.2.2** | `quay.io/openshift-community-tools/oct-storage-bench-runner` |

**Ship a new runner image with the new `deploy/` manifests, in the same release.** The manifests after 0.1.2 (narrow RBAC, `authorization: UserToken` proxy, NetworkPolicy, probes) and the runner code that matches them only work together:

- the 0.1.2 runner breaks under the new RBAC: it writes the Ceph keyring to a ConfigMap, which the new Role doesn't allow, and it has no permission checks of its own;
- a newer runner breaks under the old manifests: without `UserToken` every API call is refused.

So 0.2.0 shipped a new runner tag (published tags are never overwritten), with `deploy/deployment.yaml` and the storefront's bundle pointing at it together with the new manifests. Keep the runner and the manifests in step in every later release. Since 0.2.1 the release bundle `deploy/bundle.yaml` is rendered from `deploy/` (see "Releasing"), so they ship as one file.

## Releasing

From 0.2.1 on, Storage Bench is a **module-owned release**: this repository publishes its own install bundle, `deploy/bundle.yaml`, at its `v<version>` tag, and the storefront catalog rows point at that commit. **A Storage Bench release no longer needs a storefront release:** no storefront version bump, image or tag, only a catalog pull request with the new rows. The steps follow the guide, [3.7](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#37-release-images-bundle-tag-catalog-pull-request); the storefront side is in its AGENTS.md ("Module-owned bundles").

- **The bundle:** `deploy/bundle.yaml` is generated by the storefront's `scripts/render-module-bundle.sh`. It joins `deploy/` in apply order and pins every container image to `tag@sha256` (the lookup is anonymous, so it also proves the images are public). Never edit it by hand: change `deploy/*.yaml` and render again at the next release. Between releases it stays at the last release, while `deploy/` on `main` may move ahead.
- **The rows** (one per OpenShift minor) keep the plain combined tag in `image` and add `gitRef: v<version>`, `deployURL` (the raw GitHub URL of `deploy/bundle.yaml` at the 40-hex commit the tag names), `deploySHA256` (the file's sha256) and `minStorefront: "1.7.0"`. Storefront 1.7.0 and later install and update from a row's `deployURL`. Both rows of a release share the bundle, so the `-ocp4.21` and `-ocp4.22` tags must be the same build (the render script refuses otherwise).
- **The storefront's copy is frozen:** its `catalog/deploy/oct-storage-bench.yaml` stays at 0.2.0, which still installs from it. Don't regenerate it.
- **A published release never changes:** never move a tag and never change a published row; fix a mistake with a new version.
- **Module CI** (the `module-bundle` job in `.github/workflows/ci.yml`, the storefront's reusable `module-bundle.yml`; the guide's [4.1](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#41-without-a-cluster)): on every pull request it checks `deploy/` against `spec.security` in the storefront's `catalog/tools/oct-storage-bench.yaml` and the module rules, so RBAC beyond the declaration, or an object in `openshift-storage`, fails here, not in the catalog pull request. If the tool really needs more, widen `spec.security` in a storefront catalog pull request first, then rerun. On a `v*` tag it also checks the release bundle (committed, pinned, public, the tag's version, no drift from `deploy/`) and puts its sha256 and the catalog rows in the job summary. Locally, from a storefront checkout: `yarn check-module --tool oct-storage-bench --module <this repository>` (add `--tag v<x.y.z>` with the tag checked out).
- The guide's [release checklist](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#37-release-images-bundle-tag-catalog-pull-request) has the same steps as below. The order differs in one place, and either works: rendering again for the rows and tagging the bundle's commit can come in either order.

**Steps (maintainers):**

1. **Bump** the version (`package.json` in both places, the images in `deploy/deployment.yaml`, README, AGENTS.md) in a pull request and squash-merge it.
2. **Publish images** from `main`: `oct-storage-bench` and `oct-storage-bench-runner`, each `<version>-ocp4.22` and `<version>-ocp4.21` on one digest, public. Never overwrite a published tag.
3. **Render** from a checkout of `main` (needs git, Python 3 with PyYAML and `skopeo`; no credentials):

   ```bash
   <storefront>/scripts/render-module-bundle.sh --tool oct-storage-bench --version <x.y.z> \
     deploy/namespace.yaml deploy/rbac.yaml deploy/service.yaml deploy/deployment.yaml \
     deploy/consoleplugin.yaml deploy/networkpolicy.yaml
   ```

   It writes `deploy/bundle.yaml` and prints its sha256. It refuses images that are missing, not public, `:latest` or already pinned, minors that are different builds, a plugin image of another version and uncommitted manifests. It never builds, pushes, commits or tags.
4. **Commit** `deploy/bundle.yaml` alone, open a pull request and squash-merge it.
5. **Tag** `v<x.y.z>` (annotated) on the squash commit and push the tag. Never create a branch with that name. Module CI runs on the tag and must pass; its summary shows the sha256 and the rows.
6. **Render again** with the same command, with `main` checked out at that commit. When the committed bundle is exactly what it renders, the script prints the two catalog rows, with `deployURL` at that commit and `deploySHA256`.
7. **Catalog pull request** in the storefront, from the checkout you rendered with: add the rows at the top of `versions` in `catalog/tools/oct-storage-bench.yaml` (keep the older rows) and run `python3 scripts/gen-catalog.py`. Update `spec.security` only if the bundle needs it, as a superset that still fits the older versions. `yarn security-check --strict --local-bundles` checks it before the tag is public (on declaration drift, check `spec.security` against the bundle and run `yarn security-check --local-bundles --mark-reviewed oct-storage-bench`), then `scripts/validate-catalog.sh` and `yarn verify`. Commit the tool's file, the regenerated `catalog/community.yaml` and `catalog/declaration-review.json` if it changed; storefront CI checks the tag, the file's sha256, the pinned digests and each row's plugin image. Merge.
8. **Seed** the public API from `octools-stats-worker` (`DRY_RUN=1 TOOL=oct-storage-bench node seed.js` first). Clusters on storefront 1.7.0 or later see the release within their one-hour sync, or at once with "Check for updates".

**Limits of the storefront's apply engine** (1.7.0) for anything in `deploy/`: never change an existing binding's `roleRef` (add a binding under a new name) or a Deployment's selector; use only kinds the storefront can apply; put nothing in a namespace that may not exist on a cluster (see the top of this file); keep `AUTH_MODE` in the Deployment's `communitytools.io/preserve-env` annotation. On update the bundle wins, except for the guide's preserve list ([section 5](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#5-updating-an-existing-extension)). Objects a release drops stay on clusters, listed as "left in place".

## Do-not-break list

- Route `/community-tools/storage/bench`
- Plugin ID `oct-storage-bench`
- Sidecar proxy alias `benchmark-runner`
- Results ConfigMap name `sb-bench-results`
- Ceph config Secret name `ceph-bench-config` (the RBAC limits delete to this name)
- ClusterRole and RoleBinding name `oct-storage-bench-rados` (clusters bind the ClusterRole at runtime under that name, and the runner checks the binding by name)
- Sidecar port 8443 (HTTPS) / 8080 (health)
- FIO_RESULT marker format `=== FIO_RESULT <workload> ===`

## Catalog tile

Storefront `catalog/tools/oct-storage-bench.yaml` (run `scripts/gen-catalog.py` after editing it): `metadata.name: oct-storage-bench`, `consolePlugin: oct-storage-bench`, `spec.href: /community-tools/storage/bench` (must match `console-extensions.json`), `spec.versions[]` with semver + `openshift` and a **public combined image tag that exists**. From 0.2.1 the rows also carry `gitRef`, `deployURL`, `deploySHA256` and `minStorefront` (see "Releasing").

## Verify

```bash
yarn install
yarn verify   # ts-check, check-i18n, check-repo, unit tests (src/utils/http.test.ts), build (same as CI)
```

`yarn check-i18n --fix` adds missing translation keys. Contributor workflow and the maintainer-only release steps: [CONTRIBUTING.md](CONTRIBUTING.md).
