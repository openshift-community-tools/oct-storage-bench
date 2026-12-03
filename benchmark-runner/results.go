package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const resultsConfigMapName = "sb-bench-results"

// benchmarkJob tracks a single benchmark execution.
type benchmarkJob struct {
	mu            sync.Mutex
	ID            string                 `json:"id"`
	BenchmarkType string                 `json:"benchmarkType"`
	Status        string                 `json:"status"`
	StartedAt     time.Time              `json:"startedAt"`
	Progress      string                 `json:"progress,omitempty"`
	Result        map[string]interface{} `json:"result,omitempty"`
	Error         string                 `json:"error,omitempty"`
	// Warning is a problem found while cleaning up (the test pool could not be
	// deleted). Unlike Progress it stays after the run ends, also after a cancel.
	Warning      string `json:"warning,omitempty"`
	Logs         string `json:"-"`
	Description  string `json:"description,omitempty"`
	ctx          context.Context
	cancelFunc   context.CancelFunc
	jobName      string
	jobNamespace string
	pvcName      string
	poolName     string
	keepPool     bool
	// active is true from registration until the run's goroutine has returned and
	// cleaned up, also after a cancel. It holds the one-benchmark-at-a-time lock.
	active bool
}

// benchmarks tracks all in-flight benchmark jobs (rados + fio).
var benchmarks = struct {
	sync.RWMutex
	m map[string]*benchmarkJob
}{m: make(map[string]*benchmarkJob)}

// startBenchmark registers job unless another benchmark is still active (running,
// or still cleaning up after it ended or was cancelled). The check and the insert
// happen under one lock, so two requests at the same moment can't both start. It
// returns the active benchmark's type when it refuses.
func startBenchmark(job *benchmarkJob) (runningType string, ok bool) {
	benchmarks.Lock()
	defer benchmarks.Unlock()
	for _, other := range benchmarks.m {
		other.mu.Lock()
		active, bt := other.active, other.BenchmarkType
		other.mu.Unlock()
		if active {
			return bt, false
		}
	}
	job.active = true
	benchmarks.m[job.ID] = job
	return "", true
}

// begin moves a run from pending to running. It returns false when the run was
// cancelled before its goroutine started, which then returns at once.
func (j *benchmarkJob) begin() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Status != "pending" {
		return false
	}
	j.Status = "running"
	return true
}

// release ends the run's hold on the one-benchmark lock. The run goroutine defers
// it first, so it runs after all of the run's cleanup.
func (j *benchmarkJob) release() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.active = false
}

// finished reports whether the run already ended (completed, failed or cancelled).
// A run's end state is final: a poll that was under way when the user cancelled
// must not turn "cancelled" into "failed" or "completed". Callers hold j.mu.
func (j *benchmarkJob) finished() bool {
	return j.Status != "pending" && j.Status != "running"
}

func (j *benchmarkJob) fail(msg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.finished() {
		log.Printf("benchmark %s already %s; ignoring failure: %s", j.ID, j.Status, msg)
		return
	}
	j.Status = "failed"
	j.Error = msg
	j.Progress = ""
	log.Printf("benchmark %s failed: %s", j.ID, msg)
}

// setProgress sets the progress text of a run that is still going; a finished run
// (including a cancelled one whose goroutine hasn't noticed yet) keeps none.
func (j *benchmarkJob) setProgress(msg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.finished() {
		return
	}
	j.Progress = msg
}

// setWarning records a cleanup problem; it is kept after the run ends.
func (j *benchmarkJob) setWarning(msg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.Warning = msg
}

func (j *benchmarkJob) complete(result map[string]interface{}, logs string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.finished() {
		log.Printf("benchmark %s already %s; not saving its result", j.ID, j.Status)
		return
	}
	j.Status = "completed"
	j.Result = result
	j.Logs = logs
	j.Progress = ""
	log.Printf("benchmark %s completed", j.ID)

	go storeResult(j.ID, j.BenchmarkType, j.Description, result, logs)
}

func (j *benchmarkJob) isCancelled() bool {
	select {
	case <-j.ctx.Done():
		return true
	default:
		return false
	}
}

// filterLiveLogLines removes FIO JSON result sections (after === FIO_RESULT markers)
// from live log output so users see only human-readable progress.
func filterLiveLogLines(lines []string) []string {
	var filtered []string
	inJSON := false
	for _, line := range lines {
		if strings.HasPrefix(line, "=== FIO_RESULT ") {
			inJSON = true
			continue
		}
		if inJSON {
			if strings.HasPrefix(line, "=== FIO ") {
				inJSON = false
				filtered = append(filtered, line)
			}
			continue
		}
		filtered = append(filtered, line)
	}
	return filtered
}

// storeResult persists a benchmark result to the sb-bench-results ConfigMap.
func storeResult(id, benchType, description string, result map[string]interface{}, logs string) {
	ctx := context.Background()
	clientset, _, err := kubeClients()
	if err != nil {
		log.Printf("storeResult: %v", err)
		return
	}

	namespace := envOrDefault("NAMESPACE", "oct-storage-bench")

	entry := map[string]interface{}{
		"id":            id,
		"benchmarkType": benchType,
		"description":   description,
		"timestamp":     time.Now().UTC().Format(time.RFC3339),
		"status":        "completed",
		"result":        result,
		"logs":          logs,
	}
	entryJSON, err := json.Marshal(entry)
	if err != nil {
		log.Printf("storeResult: marshal: %v", err)
		return
	}

	cm, err := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, resultsConfigMapName, metav1.GetOptions{})
	if err != nil {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      resultsConfigMapName,
				Namespace: namespace,
				Labels: map[string]string{
					"app.kubernetes.io/part-of": "oct-storage-bench",
				},
			},
			Data: map[string]string{
				id: string(entryJSON),
			},
		}
		_, err = clientset.CoreV1().ConfigMaps(namespace).Create(ctx, cm, metav1.CreateOptions{})
		if err != nil {
			log.Printf("storeResult: create configmap: %v", err)
		}
		return
	}

	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[id] = string(entryJSON)
	_, err = clientset.CoreV1().ConfigMaps(namespace).Update(ctx, cm, metav1.UpdateOptions{})
	if err != nil {
		log.Printf("storeResult: update configmap: %v", err)
	}
}

// handleBenchmarkStatus returns the status of a running or completed benchmark.
func handleBenchmarkStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing benchmark id")
		return
	}

	benchmarks.RLock()
	job, ok := benchmarks.m[id]
	benchmarks.RUnlock()

	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("benchmark %s not found", id))
		return
	}

	job.mu.Lock()
	elapsed := time.Since(job.StartedAt).Seconds()
	resp := map[string]interface{}{
		"id":       job.ID,
		"status":   job.Status,
		"elapsed":  int(elapsed),
		"progress": job.Progress,
	}
	if job.Result != nil {
		resp["result"] = job.Result
	}
	if job.Error != "" {
		resp["error"] = job.Error
	}
	if job.Warning != "" {
		resp["warning"] = job.Warning
	}
	if job.Logs != "" {
		resp["logs"] = job.Logs
	}
	job.mu.Unlock()

	writeJSON(w, http.StatusOK, resp)
}

// handleBenchmarkLogs returns the latest pod logs for a running benchmark.
func handleBenchmarkLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing benchmark id")
		return
	}

	benchmarks.RLock()
	job, ok := benchmarks.m[id]
	benchmarks.RUnlock()

	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("benchmark %s not found", id))
		return
	}

	job.mu.Lock()
	status := job.Status
	job.mu.Unlock()

	if status == "pending" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"lines": []string{}})
		return
	}

	ctx := context.Background()
	clientset, _, err := kubeClients()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "kubernetes client error")
		return
	}

	// Use the namespace where the Job was actually created:
	// RADOS jobs run in openshift-storage, FIO jobs in oct-storage-bench.
	job.mu.Lock()
	namespace := job.jobNamespace
	job.mu.Unlock()
	if namespace == "" {
		namespace = envOrDefault("NAMESPACE", "oct-storage-bench")
	}

	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("job-name=%s", id),
	})
	if err != nil || len(pods.Items) == 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{"lines": []string{}})
		return
	}

	tailLines := int64(100)
	logReq := clientset.CoreV1().Pods(namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{
		TailLines: &tailLines,
	})
	logStream, err := logReq.Stream(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"lines": []string{}})
		return
	}
	defer logStream.Close()

	logBytes, err := io.ReadAll(logStream)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"lines": []string{}})
		return
	}

	// FIO --eta-newline=5 emits \r for ETA progress; normalize to \n so each
	// update appears on its own line instead of concatenating.
	logStr := strings.ReplaceAll(string(logBytes), "\r\n", "\n")
	logStr = strings.ReplaceAll(logStr, "\r", "\n")

	lines := splitLines(logStr, 100)
	lines = filterLiveLogLines(lines)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"lines": lines,
	})
}

func splitLines(s string, maxLines int) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines
}

// handleCancelBenchmark cancels a running benchmark.
func handleCancelBenchmark(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing benchmark id")
		return
	}

	benchmarks.RLock()
	job, ok := benchmarks.m[id]
	benchmarks.RUnlock()

	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("benchmark %s not found", id))
		return
	}

	job.mu.Lock()
	if job.Status != "running" && job.Status != "pending" {
		job.mu.Unlock()
		writeError(w, http.StatusConflict, "benchmark is not running")
		return
	}
	job.Status = "cancelled"
	job.Error = "Cancelled by user"
	job.Progress = ""
	job.mu.Unlock()

	// The run's goroutine sees the cancelled context, removes what it created and
	// only then releases the one-benchmark lock.
	if job.cancelFunc != nil {
		job.cancelFunc()
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

// handleListResults returns all stored benchmark results from the ConfigMap.
func handleListResults(w http.ResponseWriter, _ *http.Request) {
	ctx := context.Background()
	clientset, _, err := kubeClients()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "kubernetes client error")
		return
	}

	namespace := envOrDefault("NAMESPACE", "oct-storage-bench")
	cm, err := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, resultsConfigMapName, metav1.GetOptions{})
	if err != nil {
		writeJSON(w, http.StatusOK, []interface{}{})
		return
	}

	var results []json.RawMessage
	for _, v := range cm.Data {
		results = append(results, json.RawMessage(v))
	}

	writeJSON(w, http.StatusOK, results)
}

// handleDeleteResult removes a single result from the ConfigMap.
func handleDeleteResult(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing result id")
		return
	}

	ctx := context.Background()
	clientset, _, err := kubeClients()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "kubernetes client error")
		return
	}

	namespace := envOrDefault("NAMESPACE", "oct-storage-bench")
	cm, err := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, resultsConfigMapName, metav1.GetOptions{})
	if err != nil {
		writeError(w, http.StatusNotFound, "results not found")
		return
	}

	if _, exists := cm.Data[id]; !exists {
		writeError(w, http.StatusNotFound, fmt.Sprintf("result %s not found", id))
		return
	}

	delete(cm.Data, id)
	_, err = clientset.CoreV1().ConfigMaps(namespace).Update(ctx, cm, metav1.UpdateOptions{})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("update configmap: %v", err))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
