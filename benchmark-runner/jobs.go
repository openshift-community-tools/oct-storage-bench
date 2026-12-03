package main

import (
	"fmt"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// kubeClients returns API clients that act as the runner's ServiceAccount. Callers
// have already passed the permission check for their route. Tests replace it with
// fakes.
var kubeClients = func() (kubernetes.Interface, dynamic.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("in-cluster config: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, nil, fmt.Errorf("kubernetes client: %v", err)
	}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, nil, fmt.Errorf("dynamic client: %v", err)
	}
	return clientset, dyn, nil
}

// pollInterval is how often the runner checks a benchmark Job or test pool.
var pollInterval = 5 * time.Second

// benchTimeout bounds how long the runner waits for a benchmark Job, so a pod that
// never starts (Pending, image pull errors) can't hold the one-benchmark-at-a-time
// lock forever. It is generous: 30 minutes for scheduling, image pulls and volume
// provisioning, plus each test's run time and 10 minutes per test for its setup
// (fio lays out its files before the timed run).
var benchTimeout = func(runSeconds, tests int) time.Duration {
	return 30*time.Minute + time.Duration(runSeconds)*time.Second + time.Duration(tests)*10*time.Minute
}

// timeoutMessage is the error shown when a benchmark Job runs past benchTimeout.
func timeoutMessage(d time.Duration, namespace, jobName string) string {
	return fmt.Sprintf("timed out after %s waiting for Job %s/%s to finish; its pod may be stuck "+
		"(for example Pending for lack of resources, or unable to pull its image)", d.Round(time.Second), namespace, jobName)
}

// The benchmark Jobs run a fixed script. Request values reach it only as separate
// arguments ($1, $2, ...), so the shell never parses them as code; they are also
// validated in the handlers (validate.go).

// radosScript runs the selected rados bench modes in order. Arguments: pool threads
// object-size duration cleanup max-objects write-bytes test...
//
// First it checks Ceph right before writing (=== RADOS CHECK ===), and refuses to run
// (=== RADOS REFUSED ===, its reason, exit 3) when Ceph is HEALTH_ERR, any OSD or
// pool is nearfull, backfillfull or full (muted or not), or any up and in OSD has
// less room than write-bytes before Ceph's nearfull ratio (from "ceph osd dump"); it
// also refuses when it can't read the OSDs' usage or finds no up and in OSD in it. An
// OSD holds at most one copy of each object, so it can receive up to the whole write
// when placement is uneven. The runner's own check (capacity.go) uses the mgr
// metrics, which can be a few seconds old and assume an even spread; this one is
// current and exact.
//
// The write test writes at most max-objects objects (the runner's write limit, see
// capacity.go; threads is never more than max-objects), and every rados command has a
// time limit, so an operation blocked by a full pool or quota fails the test instead
// of hanging until the runner's timeout.
//
// cleanup is 1 when the benchmark objects must be removed afterwards (=== RADOS
// CLEANUP ===): a kept or reused pool. The runner's own temporary pool is deleted as a
// whole instead, which is much faster than removing the objects one by one.
//
// A failed test doesn't stop the later ones (each still prints its marker and
// output, so the logs show the error) or the cleanup, but the script then exits with
// its status, so the Job fails.
const radosScript = `pool=$1 threads=$2 size=$3 duration=$4 cleanup=$5 maxobjects=$6 writebytes=$7
shift 7
refuse() {
  echo '=== RADOS REFUSED ==='
  printf '%s\n' "$@"
  exit 3
}
echo '=== RADOS CHECK ==='
health=$(timeout -k 10 60 ceph health detail 2>&1) ||
  refuse "Could not read the Ceph cluster's health, so the benchmark did not run:" "$(printf '%s\n' "$health" | tail -n 3)"
case $health in
  HEALTH_ERR*) refuse 'Ceph is HEALTH_ERR, so the benchmark did not run. Fix the cluster health first.' "$(printf '%s\n' "$health" | grep -F '[ERR]')" ;;
esac
low=$(printf '%s\n' "$health" | grep -E '\[(WRN|ERR)\] (OSD|POOL)_(NEAR|BACKFILL)?FULL:')
[ -z "$low" ] ||
  refuse 'Ceph is low on free space. A benchmark could fill an OSD, and a full OSD stops writes to every pool on the cluster. Free up space or add capacity first.' "$low"
{ timeout -k 10 60 ceph osd df -f json > /tmp/osd-df.json && timeout -k 10 60 ceph osd dump -f json > /tmp/osd-dump.json; } 2> /tmp/osd.err ||
  refuse "Could not read the OSDs' usage, so the benchmark did not run:" "$(tail -n 3 /tmp/osd.err)"
tight=$(jq -rn --slurpfile df /tmp/osd-df.json --slurpfile dump /tmp/osd-dump.json --argjson w "$writebytes" '
    $dump[0].nearfull_ratio as $near
    | [$dump[0].osds[] | select(.up == 1 and .in == 1) | .osd] as $ids
    | [$df[0].nodes[] | select(.id as $i | any($ids[]; . == $i))] as $osds
    | if ($osds | length) == 0 then error("no up and in OSDs in the OSD usage") else $osds[] end
    | (($near * .kb - .kb_used) * 1024) as $room
    | select($room < $w)
    | "osd.\(.id): \(.utilization | floor)% used, \([$room, 0] | max / 1048576 | floor) MiB left before the nearfull ratio (\($near * 100 | round)%)"' 2> /tmp/jq.err) ||
  refuse "Could not check the OSDs' usage, so the benchmark did not run:" "$(tail -n 3 /tmp/jq.err)"
[ -z "$tight" ] ||
  refuse "The write test writes up to $((writebytes >> 20)) MiB, and one OSD can receive all of it. These OSDs have less room than that before Ceph's nearfull ratio, so the benchmark did not run. Free up space first." "$tight"
limit=$((duration + 120))
status=0
for t in "$@"; do
  case $t in
    write) echo '=== RADOS WRITE ===' && timeout -k 10 "$limit" rados bench -p "$pool" "$duration" write --no-cleanup --max-objects "$maxobjects" -t "$threads" -b "$size" 2>&1 ;;
    seq) echo '=== RADOS SEQ ===' && timeout -k 10 "$limit" rados bench -p "$pool" "$duration" seq -t "$threads" 2>&1 ;;
    rand) echo '=== RADOS RAND ===' && timeout -k 10 "$limit" rados bench -p "$pool" "$duration" rand -t "$threads" 2>&1 ;;
  esac || {
    status=$?
    [ "$status" = 124 ] && echo "rados bench did not finish within ${limit}s and was stopped (a full pool or quota blocks writes)"
  }
done
if [ "$cleanup" = 1 ]; then
  echo '=== RADOS CLEANUP ==='
  timeout -k 10 900 rados -p "$pool" cleanup 2>&1 || true
fi
exit $status`

// fioScript runs one fio invocation per workload. Arguments: iodepth numjobs size
// (bytes per job's test file, see fioFileBytes), then five per workload: name rw bs
// runtime rwmixread ("" for fio's default).
//
// The JSON result goes to a file (--output) so stdout stays clean for live ETA
// progress. --eta=always forces ETA output without a TTY; --eta-newline=5 prints each
// ETA update on its own line so Kubernetes pod logs capture them. Do NOT use
// --status-interval: with --output-format=json and --output=FILE it writes
// intermediate JSON dumps into the result file and corrupts it. --unlink=1 deletes
// each workload's files when it ends, so every workload has the whole PVC.
// After each fio run the script prints the FIO_RESULT marker (even if fio failed) and
// the JSON file for the result parser. A failed fio doesn't stop later workloads,
// but the script then exits with its status, so the Job fails.
const fioScript = `iodepth=$1 numjobs=$2 size=$3
shift 3
status=0 total=$(($# / 5)) i=0
while [ "$#" -ge 5 ]; do
  name=$1 rw=$2 bs=$3 runtime=$4 mix=$5
  shift 5
  i=$((i + 1))
  echo "=== FIO $name ($i/$total) ==="
  fio --name="$name" --ioengine=libaio --iodepth="$iodepth" --rw="$rw" --bs="$bs" --direct=1 --size="$size" --unlink=1 --numjobs="$numjobs" --runtime="$runtime" --time_based --group_reporting --output-format=json --output="/tmp/fio-$name.json" --eta=always --eta-newline=5 --directory=/data ${mix:+"--rwmixread=$mix"} 2>&1 || status=$?
  echo "=== FIO_RESULT $name ==="
  cat "/tmp/fio-$name.json" 2>/dev/null
done
exit $status`

// radosCommand is the RADOS bench container's command. cleanup says whether the
// script removes the benchmark objects (not needed when the pool is deleted), and
// writeLimit is the most the write test may write, in bytes.
func radosCommand(req RadosBenchRequest, cleanup bool, writeLimit int64) []string {
	cleanupArg := "0"
	if cleanup {
		cleanupArg = "1"
	}
	maxObjects := radosMaxObjects(req.ObjectSize, writeLimit)
	cmd := []string{"/bin/bash", "-c", radosScript, "rados-bench",
		req.PoolName, strconv.Itoa(radosThreads(req, writeLimit)), req.ObjectSize, strconv.Itoa(radosDuration),
		cleanupArg, strconv.FormatInt(maxObjects, 10), strconv.FormatInt(maxObjects*sizeBytes(radosSizeRe, req.ObjectSize), 10)}
	return append(cmd, req.Tests...)
}

// radosThreads is the thread count the write runs with: rados starts one write per
// thread before it checks --max-objects, so more threads than objects would write
// more than the limit.
func radosThreads(req RadosBenchRequest, writeLimit int64) int {
	return int(min(int64(req.Threads), radosMaxObjects(req.ObjectSize, writeLimit)))
}

// radosMaxObjects is how many objects the write test may write: 90% of the write
// limit, so the objects stay below the test pool's quota (the full limit) with room
// for rados bench's own metadata object.
func radosMaxObjects(objectSize string, writeLimit int64) int64 {
	size := sizeBytes(radosSizeRe, objectSize)
	if size <= 0 {
		return 1
	}
	return max(1, writeLimit/10*9/size)
}

// fioWorkload returns the fio settings and run time (seconds) for one workload, or
// ok=false for an unknown workload.
func fioWorkload(wl string, req FioBenchRequest) (cfg fioArgs, runtime int, ok bool) {
	runtime = req.Duration
	if wl == "custom" {
		cw := req.CustomWorkload
		if cw == nil {
			return cfg, 0, false
		}
		cfg = fioArgs{bs: cw.BS, rw: customRW[cw.Pattern][cw.Operation]}
		if cfg.rw == "" {
			cfg.rw = "randread"
		}
		if cw.Operation == "mixed" {
			cfg.rwmixread = cw.RWMixRead
		}
		if cw.Duration > 0 {
			runtime = cw.Duration
		}
		return cfg, runtime, true
	}
	cfg, ok = workloadConfigs[wl]
	return cfg, runtime, ok
}

// fioCommand is the FIO bench container's command.
func fioCommand(req FioBenchRequest) []string {
	cmd := []string{"/bin/sh", "-c", fioScript, "fio-bench", strconv.Itoa(req.IODepth), strconv.Itoa(req.NumJobs),
		strconv.FormatInt(fioFileBytes(req.PvcSize, req.NumJobs), 10)}
	for _, wl := range req.Workloads {
		cfg, runtime, ok := fioWorkload(wl, req)
		if !ok {
			continue
		}
		mix := ""
		if cfg.rwmixread > 0 {
			mix = strconv.Itoa(cfg.rwmixread)
		}
		cmd = append(cmd, wl, cfg.rw, cfg.bs, strconv.Itoa(runtime), mix)
	}
	return cmd
}

// Each fio job writes one test file. It gets an equal share of 80% of the PVC (the
// rest is room for the filesystem's own overhead), rounded down to whole MiB and
// capped at the 2 GiB per job that earlier versions always used. Requests whose share
// would be under minFioFileBytes are refused (validateFioRequest).
const (
	maxFioFileBytes = 2 << 30
	minFioFileBytes = 16 << 20
)

// fioFileBytes is the size of each fio job's test file for a PVC of pvcSize. It
// returns 0 for a size that doesn't parse (validation rejects those first).
func fioFileBytes(pvcSize string, numJobs int) int64 {
	q, err := resource.ParseQuantity(pvcSize)
	if err != nil || numJobs < 1 {
		return 0
	}
	share := q.Value() / 10 * 8 / int64(numJobs)
	return min(share, maxFioFileBytes) &^ (1<<20 - 1)
}

// fioRunSeconds is the total timed run of all workloads.
func fioRunSeconds(req FioBenchRequest) int {
	total := 0
	for _, wl := range req.Workloads {
		if _, runtime, ok := fioWorkload(wl, req); ok {
			total += runtime
		}
	}
	return total
}

// fioLabel is the display label of a workload in this run's results.
func fioLabel(wl string, cw *FioCustomWorkload) string {
	if wl == "custom" && cw != nil {
		return fmt.Sprintf("Custom (%s %s %s)", cw.BS, cw.Pattern, cw.Operation)
	}
	if l := workloadLabels[wl]; l != "" {
		return l
	}
	return wl
}
