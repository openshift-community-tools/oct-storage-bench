package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const radosDuration = 30

// RadosBenchRequest is the JSON body for POST /api/v1/bench/rados.
type RadosBenchRequest struct {
	PoolName    string   `json:"poolName"`
	ObjectSize  string   `json:"objectSize"`
	Threads     int      `json:"threads"`
	Tests       []string `json:"tests"`
	KeepPool    bool     `json:"keepPool"`
	Description string   `json:"description,omitempty"`
}

// RadosTestResult holds parsed rados bench output for one test mode.
type RadosTestResult struct {
	Mode          string  `json:"mode"`
	ThroughputMBs float64 `json:"throughputMBs"`
	IOPS          float64 `json:"iops"`
	AvgLatencyMs  float64 `json:"avgLatencyMs"`
	// StddevLatencyMs is nil when rados doesn't print it (seq and rand don't).
	StddevLatencyMs *float64 `json:"stddevLatencyMs,omitempty"`
	MinLatencyMs    float64  `json:"minLatencyMs"`
	MaxLatencyMs    float64  `json:"maxLatencyMs"`
}

// toolboxImage is the Rook/Ceph toolbox image used for RADOS bench jobs.
var toolboxImage = envOrDefault("RADOS_TOOLBOX_IMAGE", "quay.io/ceph/ceph:v20")

// cephMultusAnnotation detects if Ceph uses Multus networking by checking
// rook-ceph-tools (simple NAD ref) then OSD pods (JSON array with public +
// cluster networks). Returns the annotation map for the bench pod template,
// or nil when Multus is not in use.
func cephMultusAnnotation(ctx context.Context, clientset kubernetes.Interface, cephNS string) map[string]string {
	// Prefer rook-ceph-tools: its annotation is a simple "ns/name" string
	// referencing only the public network.
	tools, err := clientset.CoreV1().Pods(cephNS).List(ctx, metav1.ListOptions{
		LabelSelector: "app=rook-ceph-tools",
		Limit:         1,
	})
	if err == nil && len(tools.Items) > 0 {
		if net, ok := tools.Items[0].Annotations["k8s.v1.cni.cncf.io/networks"]; ok && net != "" {
			log.Printf("Ceph tools pod uses Multus network %q — annotating bench pod", net)
			return map[string]string{"k8s.v1.cni.cncf.io/networks": net}
		}
	}

	// Fallback: OSD pods may have a JSON array with public + cluster networks.
	// We only need the public network (contains "public" in the name).
	osds, err := clientset.CoreV1().Pods(cephNS).List(ctx, metav1.ListOptions{
		LabelSelector: "app=rook-ceph-osd",
		Limit:         1,
	})
	if err != nil || len(osds.Items) == 0 {
		return nil
	}
	raw, ok := osds.Items[0].Annotations["k8s.v1.cni.cncf.io/networks"]
	if !ok || raw == "" {
		return nil
	}

	// Try parsing as JSON array [{"name":"...","namespace":"..."},...]
	var nadList []struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	if json.Unmarshal([]byte(raw), &nadList) == nil && len(nadList) > 0 {
		// Pick the public network (contains "public"); skip cluster-only nets.
		for _, nad := range nadList {
			if strings.Contains(nad.Name, "public") {
				ref := fmt.Sprintf("%s/%s", nad.Namespace, nad.Name)
				log.Printf("Ceph OSD Multus public network %q — annotating bench pod", ref)
				return map[string]string{"k8s.v1.cni.cncf.io/networks": ref}
			}
		}
		// No "public" keyword — use the first NAD as best guess.
		ref := fmt.Sprintf("%s/%s", nadList[0].Namespace, nadList[0].Name)
		log.Printf("Ceph OSD Multus network %q (first NAD) — annotating bench pod", ref)
		return map[string]string{"k8s.v1.cni.cncf.io/networks": ref}
	}

	// Plain string annotation on OSD — use as-is.
	log.Printf("Ceph OSD uses Multus network %q — annotating bench pod", raw)
	return map[string]string{"k8s.v1.cni.cncf.io/networks": raw}
}

func handleStartRadosBench(w http.ResponseWriter, r *http.Request) {
	var req RadosBenchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := validateRadosRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	cephNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")

	ctx, cancel := context.WithCancel(context.Background())
	id := fmt.Sprintf("rados-%d", time.Now().UnixMilli())
	job := &benchmarkJob{
		ID:            id,
		BenchmarkType: "rados",
		Status:        "pending",
		StartedAt:     time.Now(),
		Description:   req.Description,
		ctx:           ctx,
		cancelFunc:    cancel,
		jobName:       id,
		jobNamespace:  cephNS,
		poolName:      req.PoolName,
		keepPool:      req.KeepPool,
	}

	if bt, ok := startBenchmark(job); !ok {
		cancel()
		writeError(w, http.StatusConflict,
			fmt.Sprintf("A %s benchmark is already running. Wait for it to complete before starting another.", bt))
		return
	}

	go runRadosBench(job, req)

	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"id":     id,
		"status": "pending",
	})
}

func runRadosBench(job *benchmarkJob, req RadosBenchRequest) {
	defer job.release()
	if !job.begin() {
		return
	}
	job.setProgress("Initializing RADOS benchmark...")

	ctx := job.ctx
	clientset, _, err := kubeClients()
	if err != nil {
		job.fail(err.Error())
		return
	}

	cephNS := job.jobNamespace

	// Always run RADOS bench Jobs in the Ceph namespace (openshift-storage).
	// On Multus clusters the bench pod needs the same network annotation as
	// the OSDs so it can reach them on the Multus subnet.
	jobNS := cephNS
	multusAnn := cephMultusAnnotation(ctx, clientset, cephNS)

	// Step 1: Set up Ceph config (a Secret in cephNS alongside the Job). It holds the
	// admin keyring, so it is deleted whenever this run ends: success, failure,
	// timeout or cancel. Not cancellable, so a Secret that was created always gets
	// its deferred delete.
	job.setProgress("Setting up Ceph configuration...")
	secretUID, err := ensureCephConfig(context.Background(), clientset, cephNS)
	if err != nil {
		job.fail(fmt.Sprintf("Ceph config setup failed: %v. The rook-ceph-mon secret must exist in %s.", err, cephNS))
		return
	}
	defer deleteCephConfig(clientset, cephNS, secretUID)

	if job.isCancelled() {
		return
	}

	// From here on the run removes its Job and test pool (unless kept) however it
	// ends, also when cancelled (even during the pool's creation), and keeps the
	// one-benchmark lock until then. The Ceph config Secret goes after them.
	cleanedUp := false
	cleanupRun := func() {
		if cleanedUp {
			return
		}
		cleanedUp = true
		propagation := metav1.DeletePropagationBackground
		_ = clientset.BatchV1().Jobs(jobNS).Delete(context.Background(), job.ID, metav1.DeleteOptions{
			PropagationPolicy: &propagation,
		})
		if !req.KeepPool {
			cleanupTestPool(req.PoolName)
		}
	}
	defer cleanupRun()

	// Step 2: Create test pool
	job.setProgress(fmt.Sprintf("Creating test pool '%s'...", req.PoolName))
	if err := createTestPool(req.PoolName); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			job.fail(fmt.Sprintf("Failed to create test pool: %v", err))
			return
		}
		log.Printf("test pool %s already exists, reusing", req.PoolName)
	}

	if job.isCancelled() {
		return
	}

	// Step 3: Wait for PG distribution
	job.setProgress("Waiting for PG distribution...")
	if err := waitForPoolReady(ctx, req.PoolName, job); err != nil {
		if job.isCancelled() {
			return
		}
		log.Printf("pool ready check error (proceeding): %v", err)
	}

	if job.isCancelled() {
		return
	}

	// Step 4: Build and run the RADOS bench Job
	job.setProgress("Creating RADOS benchmark job...")

	backoff := int32(0)
	jobObj := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.ID,
			Namespace: jobNS,
			Labels: map[string]string{
				"app.kubernetes.io/part-of":  "oct-storage-bench",
				"oct-storage-bench/bench-id": job.ID,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: multusAnn,
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:    "rados-bench",
							Image:   toolboxImage,
							Command: radosCommand(req),
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "ceph-config",
									MountPath: "/etc/ceph",
									ReadOnly:  true,
								},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "ceph-config",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: cephConfigName,
									Items: []corev1.KeyToPath{
										{Key: "ceph.conf", Path: "ceph.conf"},
										{Key: "ceph.client.admin.keyring", Path: "ceph.client.admin.keyring"},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	_, err = clientset.BatchV1().Jobs(jobNS).Create(ctx, jobObj, metav1.CreateOptions{})
	if err != nil {
		job.fail(fmt.Sprintf("create job: %v", err))
		return
	}

	totalTests := len(req.Tests)
	job.setProgress(fmt.Sprintf("Running RADOS bench (0/%d tests)...", totalTests))

	// Step 5: Poll job completion
	timeout := benchTimeout(radosDuration*totalTests, totalTests)
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}

		if time.Now().After(deadline) {
			job.fail(collectJobErrorDetails(clientset, jobNS, job.ID, timeoutMessage(timeout, jobNS, job.ID)))
			return
		}

		elapsed := int(time.Since(job.StartedAt).Seconds())
		estTotal := radosDuration * totalTests
		pct := 0
		if estTotal > 0 {
			pct = min(95, (elapsed*100)/estTotal)
		}
		job.setProgress(fmt.Sprintf("Running RADOS bench... %d%% (%ds elapsed, ~%ds per test)", pct, elapsed, radosDuration))

		k8sJob, err := clientset.BatchV1().Jobs(jobNS).Get(ctx, job.ID, metav1.GetOptions{})
		if err != nil {
			job.fail(fmt.Sprintf("get job: %v", err))
			return
		}

		if _, failed := jobFailure(k8sJob); k8sJob.Status.Succeeded > 0 || failed {
			job.setProgress("Collecting results...")
			logs, logErr := collectJobLogs(clientset, jobNS, job.ID)
			var results []RadosTestResult
			var radosErr error
			if logErr != nil {
				radosErr = fmt.Errorf("could not read the Job's output: %v", logErr)
			} else {
				results, radosErr = parseRadosOutput(logs, req.Tests)
			}
			// Work out the error while the pod still exists.
			errMsg := jobOutcomeError(clientset, jobNS, job.ID, k8sJob, radosErr,
				logErr == nil && strings.Contains(logs, radosMarker))

			// Clean up before finishing: complete() and fail() clear the progress
			// text, so a finished run never shows "Cleaning up test pool...".
			if !req.KeepPool {
				job.setProgress("Cleaning up test pool...")
			}
			cleanupRun()
			if errMsg != "" {
				job.fail(errMsg)
				return
			}
			job.complete(map[string]interface{}{
				"type":    "rados",
				"config":  req,
				"results": results,
			}, logs)
			return
		}
	}
}

// collectJobLogs reads stdout from the first pod of a Job.
func collectJobLogs(clientset kubernetes.Interface, namespace, jobName string) (string, error) {
	ctx := context.Background()
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("job-name=%s", jobName),
	})
	if err != nil {
		return "", err
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no pod found for Job %s/%s", namespace, jobName)
	}
	logStream, err := clientset.CoreV1().Pods(namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer logStream.Close()
	logBuf, err := io.ReadAll(logStream)
	if err != nil {
		return "", err
	}
	// Normalize \r (FIO ETA progress) to \n so lines render correctly in
	// stored logs and live output.
	s := strings.ReplaceAll(string(logBuf), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), nil
}

// collectJobErrorDetails gathers error information from the Job's pod.
func collectJobErrorDetails(clientset kubernetes.Interface, namespace, jobName, condMsg string) string {
	ctx := context.Background()
	errMsg := condMsg
	pods, podErr := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("job-name=%s", jobName),
	})
	if podErr == nil && len(pods.Items) > 0 {
		podName := pods.Items[0].Name
		tailLines := int64(20)
		logReq := clientset.CoreV1().Pods(namespace).GetLogs(podName, &corev1.PodLogOptions{TailLines: &tailLines})
		logStream, logErr := logReq.Stream(ctx)
		if logErr == nil {
			var logBuf []byte
			buf := make([]byte, 4096)
			for {
				n, readErr := logStream.Read(buf)
				if n > 0 {
					logBuf = append(logBuf, buf[:n]...)
				}
				if readErr != nil {
					break
				}
			}
			logStream.Close()
			if len(logBuf) > 0 {
				errMsg = fmt.Sprintf("%s\nPod logs:\n%s", errMsg, string(logBuf))
			}
		}
		pod := pods.Items[0]
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Waiting != nil && cs.State.Waiting.Message != "" {
				errMsg = fmt.Sprintf("%s\nContainer %s: %s - %s", errMsg, cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
			}
			if cs.State.Terminated != nil && cs.State.Terminated.Message != "" {
				errMsg = fmt.Sprintf("%s\nContainer %s exited (%d): %s", errMsg, cs.Name, cs.State.Terminated.ExitCode, cs.State.Terminated.Message)
			}
		}
	}
	return errMsg
}

func int64Ptr(i int64) *int64 { return &i }

func sleepMs(ms int) {
	time.Sleep(time.Duration(ms) * time.Millisecond)
}

// radosMarker starts each test's section in the Job's output ("=== RADOS WRITE ===").
const radosMarker = "=== RADOS "

// parseRadosOutput parses rados bench stdout into structured results.
//
// The error is non-nil when any test failed: its section is missing, or it has no
// bandwidth summary or no I/O. It names each failed test with the last lines rados
// printed (its error message), so the run fails instead of showing missing numbers.
func parseRadosOutput(output string, tests []string) ([]RadosTestResult, error) {
	var results []RadosTestResult
	var failures []string
	sections := strings.Split(output, radosMarker)

	for _, t := range tests {
		result := RadosTestResult{Mode: t}
		section, found := findSection(sections, strings.ToUpper(t))
		switch {
		case !found:
			failures = append(failures, t+": rados printed no output for this test")
		case !throughputRe.MatchString(section):
			failures = append(failures, t+": rados bench failed"+radosMessages(section))
		default:
			parseRadosSection(section, &result)
			if result.ThroughputMBs == 0 && result.IOPS == 0 {
				failures = append(failures, t+": rados bench completed no I/O"+radosMessages(section))
			}
		}
		results = append(results, result)
	}

	log.Printf("rados output (%d bytes), parsed %d results, %d failed", len(output), len(results), len(failures))
	if len(failures) > 0 {
		return results, errors.New("rados bench failed:\n" + strings.Join(failures, "\n"))
	}
	return results, nil
}

// findSection returns the output of the test whose marker is "=== RADOS <name> ===".
func findSection(sections []string, name string) (string, bool) {
	for _, sec := range sections {
		if rest, ok := strings.CutPrefix(sec, name+" ==="); ok {
			return rest, true
		}
	}
	return "", false
}

// radosMessages is the last few lines a failed test printed (rados prints its error
// last), each on its own indented line.
func radosMessages(section string) string {
	var lines []string
	for _, l := range strings.Split(section, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, truncStr(l, 300))
		}
	}
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n  " + strings.Join(lines, "\n  ")
}

var (
	// radosNum is a number as rados prints it, also in exponent form for small
	// values ("Min latency(s): 9.1977e-05").
	radosNum     = `([0-9.]+(?:[eE][-+]?[0-9]+)?)`
	throughputRe = regexp.MustCompile(`Bandwidth\s*\(MB/se?c?\)\s*:\s*` + radosNum)
	iopsRe       = regexp.MustCompile(`Average IOPS\s*:\s*` + radosNum)
	avgLatRe     = regexp.MustCompile(`Average Latency\(s\)\s*:\s*` + radosNum)
	stddevLatRe  = regexp.MustCompile(`Stddev Latency\(s\)\s*:\s*` + radosNum)
	maxLatRe     = regexp.MustCompile(`Max latency\(s\)\s*:\s*` + radosNum)
	minLatRe     = regexp.MustCompile(`Min latency\(s\)\s*:\s*` + radosNum)
)

func parseRadosSection(section string, result *RadosTestResult) {
	if m := throughputRe.FindStringSubmatch(section); len(m) > 1 {
		result.ThroughputMBs, _ = strconv.ParseFloat(m[1], 64)
	}
	if m := iopsRe.FindStringSubmatch(section); len(m) > 1 {
		result.IOPS, _ = strconv.ParseFloat(m[1], 64)
	}
	if m := avgLatRe.FindStringSubmatch(section); len(m) > 1 {
		v, _ := strconv.ParseFloat(m[1], 64)
		result.AvgLatencyMs = v * 1000
	}
	if m := stddevLatRe.FindStringSubmatch(section); len(m) > 1 {
		v, _ := strconv.ParseFloat(m[1], 64)
		ms := v * 1000
		result.StddevLatencyMs = &ms
	}
	if m := maxLatRe.FindStringSubmatch(section); len(m) > 1 {
		v, _ := strconv.ParseFloat(m[1], 64)
		result.MaxLatencyMs = v * 1000
	}
	if m := minLatRe.FindStringSubmatch(section); len(m) > 1 {
		v, _ := strconv.ParseFloat(m[1], 64)
		result.MinLatencyMs = v * 1000
	}
}
