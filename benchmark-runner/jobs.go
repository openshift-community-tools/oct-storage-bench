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

// radosScript runs the selected rados bench modes in order, then removes the
// benchmark objects. Arguments: pool threads object-size duration test...
// A failed test doesn't stop the later ones (each still prints its marker and
// output, so the logs show the error) or the cleanup, but the script then exits with
// its status, so the Job fails.
const radosScript = `pool=$1 threads=$2 size=$3 duration=$4
shift 4
status=0
for t in "$@"; do
  case $t in
    write) echo '=== RADOS WRITE ===' && rados bench -p "$pool" "$duration" write --no-cleanup -t "$threads" -b "$size" 2>&1 ;;
    seq) echo '=== RADOS SEQ ===' && rados bench -p "$pool" "$duration" seq -t "$threads" 2>&1 ;;
    rand) echo '=== RADOS RAND ===' && rados bench -p "$pool" "$duration" rand -t "$threads" 2>&1 ;;
  esac || status=$?
done
rados -p "$pool" cleanup 2>&1 || true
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

// radosCommand is the RADOS bench container's command.
func radosCommand(req RadosBenchRequest) []string {
	cmd := []string{"/bin/bash", "-c", radosScript, "rados-bench",
		req.PoolName, strconv.Itoa(req.Threads), req.ObjectSize, strconv.Itoa(radosDuration)}
	return append(cmd, req.Tests...)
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
