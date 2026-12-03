package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"syscall"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const defaultFioDuration = 30

// FioCustomWorkload describes a user-defined workload profile.
type FioCustomWorkload struct {
	BS        string `json:"bs"`
	Pattern   string `json:"pattern"`   // "random" or "sequential"
	Operation string `json:"operation"` // "read", "write", "mixed"
	RWMixRead int    `json:"rwmixread"`
	Duration  int    `json:"duration"`
}

// FioBenchRequest is the JSON body for POST /api/v1/bench/fio.
type FioBenchRequest struct {
	StorageClass   string             `json:"storageClass"`
	PvcSize        string             `json:"pvcSize"`
	Workloads      []string           `json:"workloads"`
	IODepth        int                `json:"ioDepth"`
	NumJobs        int                `json:"numJobs"`
	Duration       int                `json:"duration,omitempty"`
	Description    string             `json:"description,omitempty"`
	CustomWorkload *FioCustomWorkload `json:"customWorkload,omitempty"`
}

// FioTestResult holds parsed FIO JSON output for one workload.
type FioTestResult struct {
	WorkloadID    string  `json:"workloadId"`
	Label         string  `json:"label"`
	ThroughputMBs float64 `json:"throughputMBs"`
	IOPS          float64 `json:"iops"`
	AvgLatencyUs  float64 `json:"avgLatencyUs"`
	P50LatencyUs  float64 `json:"p50LatencyUs"`
	P95LatencyUs  float64 `json:"p95LatencyUs"`
	P99LatencyUs  float64 `json:"p99LatencyUs"`
}

// fioImage is the container image with fio installed.
var fioImage = envOrDefault("FIO_IMAGE", "quay.io/cloud-bulldozer/fio:latest")

// workloadLabels maps workload IDs to human-readable labels.
var workloadLabels = map[string]string{
	"rand-read":  "Random Read",
	"rand-write": "Random Write",
	"rand-mixed": "Random Mixed 70/30",
	"seq-read":   "Sequential Read",
	"seq-write":  "Sequential Write",
	"seq-mixed":  "Sequential Mixed",
}

// workloadFioArgs maps workload IDs to FIO command args.
type fioArgs struct {
	bs        string
	rw        string
	rwmixread int
}

var workloadConfigs = map[string]fioArgs{
	"rand-read":  {bs: "4k", rw: "randread"},
	"rand-write": {bs: "4k", rw: "randwrite"},
	"rand-mixed": {bs: "4k", rw: "randrw", rwmixread: 70},
	"seq-read":   {bs: "128k", rw: "read"},
	"seq-write":  {bs: "128k", rw: "write"},
	"seq-mixed":  {bs: "128k", rw: "rw", rwmixread: 50},
}

func handleStartFioBench(w http.ResponseWriter, r *http.Request) {
	var req FioBenchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := validateFioRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	namespace := envOrDefault("NAMESPACE", "oct-storage-bench")

	// On Ceph storage, check its free space before creating anything.
	if running, bt, _ := isAnyBenchmarkRunning(); running {
		writeError(w, http.StatusConflict,
			fmt.Sprintf("A %s benchmark is already running. Wait for it to complete before starting another.", bt))
		return
	}
	if verdict := checkFioCapacity(r.Context(), req.StorageClass, req.PvcSize); !verdict.OK {
		log.Printf("FIO run refused by the free-space check: %s", verdict.Reason)
		writeError(w, http.StatusConflict, verdict.Reason)
		return
	} else if verdict.CephBacked {
		log.Printf("FIO pre-flight: Ceph pool %s can take %s safely; the PVC is %s", verdict.Pool, humanBytes(verdict.SafeBytes), humanBytes(verdict.WriteBytes))
	}

	ctx, cancel := context.WithCancel(context.Background())
	id := fmt.Sprintf("fio-%d", time.Now().UnixMilli())
	pvcName := fmt.Sprintf("fio-bench-%s", id)
	job := &benchmarkJob{
		ID:            id,
		BenchmarkType: "fio",
		Status:        "pending",
		StartedAt:     time.Now(),
		Description:   req.Description,
		ctx:           ctx,
		cancelFunc:    cancel,
		jobName:       id,
		jobNamespace:  namespace,
		pvcName:       pvcName,
	}

	if bt, ok := startBenchmark(job); !ok {
		cancel()
		writeError(w, http.StatusConflict,
			fmt.Sprintf("A %s benchmark is already running. Wait for it to complete before starting another.", bt))
		return
	}

	go runFioBench(job, req)

	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"id":     id,
		"status": "pending",
	})
}

func runFioBench(job *benchmarkJob, req FioBenchRequest) {
	defer job.release()
	if !job.begin() {
		return
	}
	job.setProgress("Creating FIO benchmark PVC...")

	ctx := job.ctx
	clientset, _, err := kubeClients()
	if err != nil {
		job.fail(err.Error())
		return
	}

	namespace := job.jobNamespace

	// The run removes its Job and PVC however it ends, also when cancelled, and
	// keeps the one-benchmark lock until then.
	cleanedUp := false
	cleanupRun := func() {
		if !cleanedUp {
			cleanedUp = true
			cleanup(clientset, namespace, job.ID, job.pvcName)
		}
	}
	defer cleanupRun()

	// Validated in the handler; checked again so a bad value can never panic here.
	pvcSize, err := resource.ParseQuantity(req.PvcSize)
	if err != nil {
		job.fail(fmt.Sprintf("invalid PVC size: %v", err))
		return
	}

	pvcSpec := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.pvcName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/part-of":  "oct-storage-bench",
				"oct-storage-bench/bench-id": job.ID,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: pvcSize,
				},
			},
		},
	}

	if req.StorageClass != "" {
		pvcSpec.Spec.StorageClassName = &req.StorageClass
	}

	_, err = clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, pvcSpec, metav1.CreateOptions{})
	if err != nil {
		job.fail(fmt.Sprintf("create PVC: %v", err))
		return
	}

	if job.isCancelled() {
		return
	}

	job.setProgress("PVC created, starting FIO job...")

	totalWorkloads := len(req.Workloads)
	duration := req.Duration

	backoff := int32(0)
	jobObj := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.ID,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/part-of":  "oct-storage-bench",
				"oct-storage-bench/bench-id": job.ID,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:    "fio-bench",
							Image:   fioImage,
							Command: fioCommand(req),
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "data",
									MountPath: "/data",
								},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "data",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: job.pvcName,
								},
							},
						},
					},
				},
			},
		},
	}

	_, err = clientset.BatchV1().Jobs(namespace).Create(ctx, jobObj, metav1.CreateOptions{})
	if err != nil {
		job.fail(fmt.Sprintf("create job: %v", err))
		return
	}

	// Poll job completion
	timeout := benchTimeout(fioRunSeconds(req), totalWorkloads)
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}

		if time.Now().After(deadline) {
			job.fail(collectJobErrorDetails(clientset, namespace, job.ID, timeoutMessage(timeout, namespace, job.ID)))
			return
		}

		elapsed := int(time.Since(job.StartedAt).Seconds())
		estTotal := duration * totalWorkloads
		pct := 0
		if estTotal > 0 {
			pct = min(95, (elapsed*100)/estTotal)
		}
		job.setProgress(fmt.Sprintf("Running FIO bench... %d%% (%ds elapsed, %d workloads × %ds)", pct, elapsed, totalWorkloads, duration))

		k8sJob, err := clientset.BatchV1().Jobs(namespace).Get(ctx, job.ID, metav1.GetOptions{})
		if err != nil {
			job.fail(fmt.Sprintf("get job: %v", err))
			return
		}

		if _, failed := jobFailure(k8sJob); k8sJob.Status.Succeeded > 0 || failed {
			job.setProgress("Collecting FIO results...")
			logs, logErr := collectJobLogs(clientset, namespace, job.ID)
			var results []FioTestResult
			var fioErr error
			if logErr != nil {
				fioErr = fmt.Errorf("could not read the Job's output: %v", logErr)
			} else {
				results, fioErr = parseFioOutput(logs, req.Workloads, req.CustomWorkload)
			}
			errMsg := jobOutcomeError(clientset, namespace, job.ID, k8sJob, fioErr,
				logErr == nil && strings.Contains(logs, fioResultMarker))
			cleanupRun()
			if errMsg != "" {
				job.fail(errMsg)
				return
			}
			job.complete(map[string]interface{}{
				"type":    "fio",
				"config":  req,
				"results": results,
			}, logs)
			return
		}
	}
}

// jobFailure returns the message of a Job's Failed condition, if it has one.
func jobFailure(j *batchv1.Job) (string, bool) {
	for _, cond := range j.Status.Conditions {
		if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
			return cond.Message, true
		}
	}
	return "", false
}

func cleanup(clientset kubernetes.Interface, namespace, jobName, pvcName string) {
	ctx := context.Background()
	propagation := metav1.DeletePropagationBackground
	_ = clientset.BatchV1().Jobs(namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
	})
	cleanupPVC(clientset, namespace, pvcName)
}

func cleanupPVC(clientset kubernetes.Interface, namespace, pvcName string) {
	ctx := context.Background()
	_ = clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, pvcName, metav1.DeleteOptions{})
}

// jobOutcomeError is the error for a benchmark Job that has finished, or "" when it
// succeeded and its output parsed. toolErr is the result parser's error, or the
// error reading the Job's output; reported says whether the tool printed a result
// section (so it ran and reported its own error). When the Job failed, its details
// (condition, pod log tail, container state) are added, so a pod that died part way
// keeps its reason.
func jobOutcomeError(clientset kubernetes.Interface, namespace, jobName string, k8sJob *batchv1.Job, toolErr error, reported bool) string {
	failMsg, failed := jobFailure(k8sJob)
	jobErr := func() string {
		return "job failed: " + collectJobErrorDetails(clientset, namespace, jobName, failMsg)
	}
	switch {
	case toolErr == nil && !failed:
		return ""
	case toolErr == nil || (failed && !reported):
		// The pod failed before the tool could report anything.
		return jobErr()
	case failed:
		return toolErr.Error() + "\n" + jobErr()
	default:
		return toolErr.Error()
	}
}

// fioResultMarker precedes each workload's JSON result in the Job's output.
const fioResultMarker = "=== FIO_RESULT "

// parseFioOutput parses FIO JSON output sections into structured results.
// It looks for "=== FIO_RESULT <workload> ===" markers that precede the
// JSON file contents (cat'd from /tmp/fio-<wl>.json).
//
// The error is non-nil when any workload failed: fio reported an error, completed
// no I/O, or wrote no result. It names each failed workload, with fio's error and
// the "fio: ..." lines it printed, so the run fails instead of showing numbers.
func parseFioOutput(output string, workloads []string, custom *FioCustomWorkload) ([]FioTestResult, error) {
	var results []FioTestResult
	var failures []string

	log.Printf("parseFioOutput: total output %d bytes, workloads=%v", len(output), workloads)

	for _, wl := range workloads {
		result := FioTestResult{
			WorkloadID: wl,
			Label:      fioLabel(wl, custom),
		}

		marker := fioResultMarker + wl + " ==="
		var err error
		if idx := strings.Index(output, marker); idx < 0 {
			err = errors.New("fio wrote no result")
		} else {
			jsonSection := output[idx+len(marker):]
			// Trim up to the next section marker (if any)
			if nextMarker := strings.Index(jsonSection, "=== FIO "); nextMarker >= 0 {
				jsonSection = jsonSection[:nextMarker]
			}
			err = parseFioJSON(jsonSection, &result)
		}
		if err != nil {
			msg := fmt.Sprintf("%s: %v", result.Label, err)
			for _, l := range fioMessages(output, wl) {
				msg += "\n  " + l
			}
			failures = append(failures, msg)
		}
		results = append(results, result)
	}
	log.Printf("parseFioOutput: parsed %d results from %d bytes, %d failed", len(results), len(output), len(failures))
	if len(failures) > 0 {
		return results, errors.New("fio failed:\n" + strings.Join(failures, "\n"))
	}
	return results, nil
}

// fioMessages returns the first few "fio: ..." lines (fio's error messages) that a
// workload printed before its result marker.
func fioMessages(output, wl string) []string {
	start := strings.Index(output, "=== FIO "+wl+" (")
	if start < 0 {
		return nil
	}
	section := output[start:]
	if end := strings.Index(section, fioResultMarker+wl+" ==="); end >= 0 {
		section = section[:end]
	}
	var msgs []string
	for _, l := range strings.Split(section, "\n") {
		if strings.HasPrefix(l, "fio: ") && len(msgs) < 3 {
			msgs = append(msgs, truncStr(l, 300))
		}
	}
	return msgs
}

// parseFioJSON extracts metrics from a FIO JSON output block. It returns an error
// when the block holds no usable result: no JSON, a non-zero fio error, or no
// completed I/O.
func parseFioJSON(section string, result *FioTestResult) error {
	start := strings.Index(section, "{")
	if start < 0 {
		return errors.New("fio wrote no result")
	}

	depth := 0
	end := -1
	for i := start; i < len(section); i++ {
		if section[i] == '{' {
			depth++
		} else if section[i] == '}' {
			depth--
			if depth == 0 {
				end = i + 1
				break
			}
		}
	}
	if end < 0 {
		return errors.New("fio's result is incomplete")
	}

	jsonStr := section[start:end]
	type fioDir struct {
		BW       float64 `json:"bw"`
		IOPS     float64 `json:"iops"`
		TotalIOs int64   `json:"total_ios"`
		LatNs    struct {
			Mean float64 `json:"mean"`
		} `json:"lat_ns"`
		ClatNs struct {
			Percentile map[string]float64 `json:"percentile"`
		} `json:"clat_ns"`
	}
	var fioOut struct {
		Jobs []struct {
			Error int    `json:"error"`
			Read  fioDir `json:"read"`
			Write fioDir `json:"write"`
		} `json:"jobs"`
	}

	if err := json.Unmarshal([]byte(jsonStr), &fioOut); err != nil {
		log.Printf("parseFioJSON: unmarshal error: %v (json length: %d, first 200 chars: %q)", err, len(jsonStr), truncStr(jsonStr, 200))
		return fmt.Errorf("fio's result is not valid JSON: %v", err)
	}

	if len(fioOut.Jobs) == 0 {
		return errors.New("fio's result has no jobs")
	}
	for _, j := range fioOut.Jobs {
		if j.Error != 0 {
			return fmt.Errorf("fio error %d (%s)", j.Error, syscall.Errno(j.Error))
		}
	}

	j := fioOut.Jobs[0]
	if j.Read.TotalIOs+j.Write.TotalIOs == 0 {
		return errors.New("fio completed no I/O")
	}
	totalBW := j.Read.BW + j.Write.BW
	totalIOPS := j.Read.IOPS + j.Write.IOPS

	result.ThroughputMBs = totalBW / 1024.0
	result.IOPS = totalIOPS

	// For mixed workloads, combine read+write latencies weighted by IOPS.
	// For read-only or write-only, use whichever has data.
	if j.Read.LatNs.Mean > 0 && j.Write.LatNs.Mean > 0 {
		// Mixed workload: weight latency by IOPS share
		totalOps := j.Read.IOPS + j.Write.IOPS
		if totalOps > 0 {
			result.AvgLatencyUs = (j.Read.LatNs.Mean*j.Read.IOPS + j.Write.LatNs.Mean*j.Write.IOPS) / (totalOps * 1000.0)
		}
		// Use read percentiles for mixed (read is typically the larger portion)
		result.P50LatencyUs = j.Read.ClatNs.Percentile["50.000000"] / 1000.0
		result.P95LatencyUs = j.Read.ClatNs.Percentile["95.000000"] / 1000.0
		result.P99LatencyUs = j.Read.ClatNs.Percentile["99.000000"] / 1000.0
	} else if j.Read.LatNs.Mean > 0 {
		result.AvgLatencyUs = j.Read.LatNs.Mean / 1000.0
		result.P50LatencyUs = j.Read.ClatNs.Percentile["50.000000"] / 1000.0
		result.P95LatencyUs = j.Read.ClatNs.Percentile["95.000000"] / 1000.0
		result.P99LatencyUs = j.Read.ClatNs.Percentile["99.000000"] / 1000.0
	} else if j.Write.LatNs.Mean > 0 {
		result.AvgLatencyUs = j.Write.LatNs.Mean / 1000.0
		result.P50LatencyUs = j.Write.ClatNs.Percentile["50.000000"] / 1000.0
		result.P95LatencyUs = j.Write.ClatNs.Percentile["95.000000"] / 1000.0
		result.P99LatencyUs = j.Write.ClatNs.Percentile["99.000000"] / 1000.0
	}

	log.Printf("parseFioJSON: bw=%.0f KB/s, iops=%.0f, avgLat=%.1f μs", totalBW, totalIOPS, result.AvgLatencyUs)
	return nil
}

func truncStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
