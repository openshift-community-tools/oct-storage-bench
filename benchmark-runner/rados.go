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

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"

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
	// writeLimit is the most the write test may write (bytes), from the free-space
	// check: the object limit and the test pool's quota.
	writeLimit int64
	// waitUnlisted: Ceph still lists a pool of this name that has no CephBlockPool
	// (poolLingering), so the run first waits for it to go.
	waitUnlisted bool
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

	// No ODF, no RADOS: say so, rather than fail on the Ceph metrics.
	if v, unavailable := radosUnavailable(r.Context()); unavailable {
		log.Printf("RADOS run refused: %s", v.Reason)
		writeError(w, http.StatusConflict, v.Reason)
		return
	}
	// Check Ceph's free space before creating anything.
	if running, bt, _ := isAnyBenchmarkRunning(); running {
		writeError(w, http.StatusConflict,
			fmt.Sprintf("A %s benchmark is already running. Wait for it to complete before starting another.", bt))
		return
	}
	verdict, ceph := checkRadosFreeSpace(r.Context(), req.PoolName)
	if !verdict.OK {
		log.Printf("RADOS run refused by the free-space check: %s", verdict.Reason)
		writeError(w, http.StatusConflict, verdict.Reason)
		return
	}
	req.writeLimit = verdict.WriteBytes
	log.Printf("RADOS pre-flight: %s can be written safely; write limit %s", humanBytes(verdict.SafeBytes), humanBytes(req.writeLimit))

	// The runner needs its RADOS rules in the Ceph namespace; the first run grants them
	// with the caller's permissions (access.go). After the free-space check, so a run
	// that would be refused grants nothing, and before anything is created.
	if err := ensureRadosAccess(r.Context(), cephNS, auth.UserToken(r.Context())); err != nil {
		writeAccessError(w, err)
		return
	}
	// The pool name, now that the runner may read the CephBlockPools. Ceph's metrics
	// list a pool for a while after Rook deleted it, so a listed pool without a
	// CephBlockPool is waited for by the run, not refused.
	switch status, err := poolStatusOf(r.Context(), ceph, req.PoolName); status {
	case poolForeign:
		writeError(w, http.StatusConflict, foreignPool(req.PoolName))
		return
	case poolUnknown:
		writeError(w, http.StatusConflict, unknownPool(req.PoolName, err))
		return
	case poolLingering:
		req.waitUnlisted = true
	}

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

	// A pool of this name that Ceph still lists after it was deleted (the previous
	// run's): wait for it to go before anything is created.
	if req.waitUnlisted {
		job.setProgress("Waiting for the previous test pool to finish deleting...")
		if err := waitPoolUnlisted(ctx, req.PoolName); err != nil {
			if !job.isCancelled() {
				job.fail(err.Error())
			}
			return
		}
	}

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

	// From here on the run removes its Job, the Ceph config Secret and the test pool
	// (unless kept) however it ends, also when cancelled (even during the pool's
	// creation), and keeps the one-benchmark lock until then. Every path that ends the
	// run with a status of its own (fail, complete) cleans up first, so a warning
	// about the pool is in the status when the UI reads the final state. A cancel is
	// final at once; the UI waits for the lock to be released and reads it then.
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
		// The Secret holds the admin keyring: remove it before waiting for the pool.
		deleteCephConfig(clientset, cephNS, secretUID)
		if req.KeepPool {
			return
		}
		job.setProgress("Cleaning up test pool...")
		deleted, err := cleanupTestPool(req.PoolName)
		if err != nil {
			job.setWarning(fmt.Sprintf("Could not delete the test pool %s/%s: %v. Delete the CephBlockPool yourself.", cephNS, req.PoolName, err))
		} else if deleted {
			if warning := waitPoolGone(req.PoolName); warning != "" {
				job.setWarning(warning)
			}
		}
	}
	defer cleanupRun()
	// failRun cleans up, then fails the run.
	failRun := func(msg string) {
		cleanupRun()
		job.fail(msg)
	}

	// Step 2: Create test pool. A pool this run creates is deleted as a whole at the
	// end (unless kept), so the script doesn't remove the benchmark objects one by
	// one. A pool that already exists is reused as it is; then the script removes
	// the objects, because the pool may stay (it is kept, or not ours to delete).
	job.setProgress(fmt.Sprintf("Creating test pool '%s'...", req.PoolName))
	createdPool := false
	if err := createTestPool(req.PoolName, req.writeLimit); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			failRun(fmt.Sprintf("Failed to create test pool: %v", err))
			return
		}
		if poolBeingDeleted(req.PoolName) {
			failRun(fmt.Sprintf("The test pool %s is still being deleted, from an earlier run. Wait until it is gone, or use another pool name. "+
				"If it stays, Ceph may be HEALTH_ERR (for example an OSD is full); Rook doesn't delete pools then.", req.PoolName))
			return
		}
		log.Printf("test pool %s already exists, reusing", req.PoolName)
	} else {
		createdPool = true
	}
	objectCleanup := !createdPool || req.KeepPool

	if job.isCancelled() {
		return
	}

	// Step 3: Wait for the pool (with its PG count and quota) to be Ready.
	job.setProgress("Waiting for the test pool...")
	if err := waitForPoolReady(ctx, req.PoolName, job); err != nil {
		if job.isCancelled() {
			return
		}
		failRun(err.Error())
		return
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
							Command: radosCommand(req, objectCleanup, req.writeLimit),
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
		failRun(fmt.Sprintf("create job: %v", err))
		return
	}

	totalTests := len(req.Tests)
	job.setProgress("Starting the benchmark pod...")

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
			failRun(collectJobErrorDetails(clientset, jobNS, job.ID, timeoutMessage(timeout, jobNS, job.ID)))
			return
		}

		// The phase comes from the markers the script prints.
		if logs, err := collectJobLogs(clientset, jobNS, job.ID); err == nil {
			job.setProgress(radosProgress(logs, req.Tests))
		}

		k8sJob, err := clientset.BatchV1().Jobs(jobNS).Get(ctx, job.ID, metav1.GetOptions{})
		if err != nil {
			failRun(fmt.Sprintf("get job: %v", err))
			return
		}

		if _, failed := jobFailure(k8sJob); k8sJob.Status.Succeeded > 0 || failed {
			job.setProgress("Collecting results...")
			logs, logErr := collectJobLogs(clientset, jobNS, job.ID)
			var results []RadosTestResult
			var radosErr error
			var errMsg string
			if refusal, refused := radosRefusal(logs); logErr == nil && refused {
				// The script's own free-space check stopped the run before any test.
				errMsg = refusal
			} else {
				if logErr != nil {
					radosErr = fmt.Errorf("could not read the Job's output: %v", logErr)
				} else {
					results, radosErr = parseRadosOutput(logs, req.Tests)
				}
				// Work out the error while the pod still exists.
				errMsg = jobOutcomeError(clientset, jobNS, job.ID, k8sJob, radosErr,
					logErr == nil && strings.Contains(logs, radosMarker))
			}

			// Clean up before finishing: complete() and fail() clear the progress
			// text, so a finished run never shows "Cleaning up test pool...".
			cleanupRun()
			if errMsg != "" {
				job.fail(errMsg)
				return
			}
			// The config as run: the thread count the write test actually used.
			config := req
			config.Threads = radosThreads(req, req.writeLimit)
			job.complete(map[string]interface{}{
				"type":            "rados",
				"config":          config,
				"results":         results,
				"writeLimitBytes": req.writeLimit,
			}, logs)
			return
		}
	}
}

// radosPhases are the script's markers, and the progress text for each.
var radosPhases = map[string]string{
	"CHECK":   "Checking Ceph free space...",
	"REFUSED": "Ceph is low on free space; stopping...",
	"CLEANUP": "Cleaning up benchmark objects...",
}

// radosTestNames are the test names shown in the progress text.
var radosTestNames = map[string]string{"write": "write", "seq": "sequential read", "rand": "random read"}

// radosProgress is the progress text for a running RADOS Job, from the last marker
// in its output: "Running write (1/3)...", "Cleaning up benchmark objects...".
func radosProgress(logs string, tests []string) string {
	i := strings.LastIndex(logs, radosMarker)
	if i < 0 {
		return "Starting the benchmark pod..."
	}
	name, _, _ := strings.Cut(logs[i+len(radosMarker):], " ===")
	if text, ok := radosPhases[name]; ok {
		return text
	}
	for n, t := range tests {
		if strings.ToUpper(t) == name {
			return fmt.Sprintf("Running %s (%d/%d)...", radosTestNames[t], n+1, len(tests))
		}
	}
	return "Running RADOS bench..."
}

// radosRefusedMarker starts the script's explanation when its free-space check
// refuses to run.
const radosRefusedMarker = "=== RADOS REFUSED ==="

// radosRefusal is the error for a run the script refused to start, and whether it
// did.
func radosRefusal(logs string) (string, bool) {
	_, after, found := strings.Cut(logs, radosRefusedMarker)
	if !found {
		return "", false
	}
	return "The benchmark did not run. " + strings.TrimSpace(after), true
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
