package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// The scenarios drive the real handlers and benchmark goroutines against a fake
// cluster. Each one also feeds the RBAC check in rbac_test.go.

func call(t *testing.T, h http.HandlerFunc, method, path, body string, pathValues ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(pathValues); i += 2 {
		r.SetPathValue(pathValues[i], pathValues[i+1])
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

const radosBody = `{"poolName":"bench-test","objectSize":"4M","threads":16,"tests":["write","seq","rand"],"keepPool":false}`
const fioBody = `{"storageClass":"fast","pvcSize":"10Gi","workloads":["rand-read","custom"],"ioDepth":32,"numJobs":4,` +
	`"customWorkload":{"bs":"64k","pattern":"random","operation":"mixed","rwmixread":70,"duration":30}}`

// startRados starts a RADOS run and waits until the goroutine has finished and
// cleaned up (the Ceph config Secret is gone).
func startRados(t *testing.T, fc *fakeCluster, body string) *benchmarkJob {
	t.Helper()
	if w := call(t, handleStartRadosBench, "POST", "/api/v1/bench/rados", body); w.Code != http.StatusAccepted {
		t.Fatalf("start rados: %d %s", w.Code, w.Body)
	}
	return onlyBenchmark(t)
}

func waitDone(t *testing.T, job *benchmarkJob) {
	t.Helper()
	waitFor(t, "benchmark to finish", func() bool {
		s, _ := job.snapshot()
		return s == "completed" || s == "failed" || s == "cancelled"
	})
}

func scenarioRadosSucceeds(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitFor(t, "the Ceph config Secret to be deleted", func() bool { return !fc.exists(t, "secret", testCephNS, cephConfigName) })
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("status %s: %s", s, e)
	}
	// The run has ended (its deferred Secret delete ran): no stale progress text
	// such as "Cleaning up test pool...".
	job.mu.Lock()
	progress := job.Progress
	job.mu.Unlock()
	if progress != "" {
		t.Errorf("a finished run shows progress %q", progress)
	}
	job.mu.Lock()
	results, _ := job.Result["results"].([]RadosTestResult)
	job.mu.Unlock()
	if len(results) != 3 || results[1].Mode != "seq" || results[1].ThroughputMBs != 164.39 {
		t.Errorf("results: %+v", results)
	}
	waitFor(t, "the result to be saved", func() bool { return fc.exists(t, "configmap", testBenchNS, resultsConfigMapName) })
	if fc.exists(t, "job", testCephNS, job.ID) || fc.exists(t, "pool", testCephNS, "bench-test") {
		t.Error("the Job and the test pool must be removed")
	}
	if fc.exists(t, "configmap", testCephNS, cephConfigName) {
		t.Error("the keyring must never be written to a ConfigMap")
	}
	// The run created the keyring Secret (and nothing else in openshift-storage
	// besides its Job and pool) and mounted it into the bench pod.
	created := map[string]bool{}
	for _, a := range fc.actions() {
		if a.GetVerb() == "create" && a.GetNamespace() == testCephNS {
			created[a.GetResource().Resource] = true
		}
	}
	if !created["secrets"] || created["configmaps"] || len(created) != 3 {
		t.Errorf("created in %s: %v", testCephNS, created)
	}
}

func TestRadosSecretHoldsTheKeyringAndIsMounted(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	uid, err := ensureCephConfig(context.Background(), fc.cs, testCephNS)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := fc.cs.Tracker().Get(kindGVR["secret"], testCephNS, cephConfigName)
	if err != nil {
		t.Fatal(err)
	}
	s := obj.(*corev1.Secret)
	if !strings.Contains(string(s.Data["ceph.client.admin.keyring"]), "TESTKEY") ||
		!strings.Contains(string(s.Data["ceph.conf"]), "mon_host = mon-a:3300,mon-b:3300") {
		t.Errorf("secret data: %q", s.Data)
	}
	deleteCephConfig(fc.cs, testCephNS, uid)
	if fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("deleteCephConfig left the Secret")
	}

	// The bench pod mounts the Secret, and runs the fixed script.
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	var benchJob *batchv1.Job
	for _, a := range fc.cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "jobs" {
			benchJob = a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		}
	}
	if benchJob == nil {
		t.Fatal("no bench Job was created")
	}
	pod := benchJob.Spec.Template.Spec
	if v := pod.Volumes[0].VolumeSource; v.Secret == nil || v.Secret.SecretName != cephConfigName || v.ConfigMap != nil {
		t.Errorf("ceph-config volume: %+v", v)
	}
	if cmd := pod.Containers[0].Command; cmd[2] != radosScript || cmd[4] != "bench-test" {
		t.Errorf("command: %q", cmd)
	}
	if pod.Containers[0].Image != toolboxImage || benchJob.Spec.Template.Annotations["k8s.v1.cni.cncf.io/networks"] != "openshift-storage/public-net" {
		t.Errorf("image or Multus annotation changed: %s %v", pod.Containers[0].Image, benchJob.Spec.Template.Annotations)
	}
}

// Clusters without rook-ceph-admin-keyring use the key from rook-ceph-client.admin.
func scenarioRadosClientAdminKey(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if err := fc.cs.Tracker().Delete(kindGVR["secret"], testCephNS, "rook-ceph-admin-keyring"); err != nil {
		t.Fatal(err)
	}
	if err := fc.cs.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-client.admin", Namespace: testCephNS},
		Data: map[string][]byte{"key": []byte("FALLBACKKEY")}}); err != nil {
		t.Fatal(err)
	}
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitFor(t, "the Ceph config Secret to be deleted", func() bool { return !fc.exists(t, "secret", testCephNS, cephConfigName) })
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("status %s: %s", s, e)
	}
	var keyring string
	for _, a := range fc.cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "secrets" {
			keyring = string(a.(k8stesting.CreateAction).GetObject().(*corev1.Secret).Data["ceph.client.admin.keyring"])
		}
	}
	if keyring != "[client.admin]\n\tkey = FALLBACKKEY\n" {
		t.Errorf("keyring: %q", keyring)
	}
}

func scenarioRadosFails(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitFor(t, "the Ceph config Secret to be deleted", func() bool { return !fc.exists(t, "secret", testCephNS, cephConfigName) })
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "BackoffLimitExceeded") {
		t.Fatalf("status %s: %s", s, e)
	}
	if fc.exists(t, "pool", testCephNS, "bench-test") {
		t.Error("the test pool must be removed")
	}
}

// A failed rados test fails the run with rados's error (it used to complete with
// that test's results missing), and everything is still cleaned up.
func scenarioRadosTestFails(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitFor(t, "the Ceph config Secret to be deleted", func() bool { return !fc.exists(t, "secret", testCephNS, cephConfigName) })
	s, e := job.snapshot()
	if s != "failed" || !strings.Contains(e, "seq: rados bench failed") ||
		!strings.Contains(e, "error during benchmark: (2) No such file or directory") || strings.Contains(e, "write:") {
		t.Fatalf("status %s: %s", s, e)
	}
	if fc.exists(t, "job", testCephNS, job.ID) || fc.exists(t, "pool", testCephNS, "bench-test") {
		t.Error("the Job and the test pool must be removed")
	}
	job.mu.Lock()
	progress := job.Progress
	job.mu.Unlock()
	if progress != "" {
		t.Errorf("a finished run shows progress %q", progress)
	}
	if fc.exists(t, "configmap", testBenchNS, resultsConfigMapName) {
		t.Error("a failed run must not be saved as a result")
	}
}

// The pod died after fio's first workload: the error keeps the Job's reason, not
// just "fio wrote no result" for the second workload.
func scenarioFioPodDies(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitDone(t, job)
	s, e := job.snapshot()
	if s != "failed" || !strings.Contains(e, "fio wrote no result") || !strings.Contains(e, "job failed: BackoffLimitExceeded") ||
		strings.Contains(e, "Random Read:") {
		t.Fatalf("status %s: %s", s, e)
	}
	waitReleased(t)
	if fc.exists(t, "job", testBenchNS, job.ID) || fc.exists(t, "pvc", testBenchNS, job.pvcName) {
		t.Error("the Job and PVC must be removed")
	}
}

// The Job finished but its output couldn't be read: say so, instead of blaming fio.
func scenarioFioOutputUnreadable(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "could not read the Job's output") || strings.Contains(e, "fio wrote no result") {
		t.Fatalf("status %s: %s", s, e)
	}
}

func scenarioRadosTimesOut(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	useTimeout(20 * time.Millisecond)
	job := startRados(t, fc, `{"poolName":"bench-keep-me","tests":["write"],"keepPool":true}`)
	waitDone(t, job)
	waitFor(t, "the Ceph config Secret to be deleted", func() bool { return !fc.exists(t, "secret", testCephNS, cephConfigName) })
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "timed out") {
		t.Fatalf("status %s: %s", s, e)
	}
	if fc.exists(t, "job", testCephNS, job.ID) {
		t.Error("the stuck Job must be deleted")
	}
	if !fc.exists(t, "pool", testCephNS, "bench-keep-me") {
		t.Error("keepPool must be honoured on timeout")
	}
	// The lock is free again.
	waitReleased(t)
}

func scenarioRadosCancelled(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	job := startRados(t, fc, radosBody)
	waitFor(t, "the bench Job", func() bool { return fc.exists(t, "job", testCephNS, job.ID) })
	if w := call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+job.ID, "", "id", job.ID); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	waitFor(t, "the Ceph config Secret to be deleted", func() bool { return !fc.exists(t, "secret", testCephNS, cephConfigName) })
	waitFor(t, "the Job and pool to be deleted", func() bool {
		return !fc.exists(t, "job", testCephNS, job.ID) && !fc.exists(t, "pool", testCephNS, "bench-test")
	})
	// A poll already under way when the user cancelled may still find the Job gone;
	// the run stays cancelled, and shows no stale progress text.
	waitReleased(t)
	if s, _ := job.snapshot(); s != "cancelled" {
		t.Errorf("status %s, want cancelled", s)
	}
	if w := call(t, handleBenchmarkStatus, "GET", "/api/v1/bench/status/"+job.ID, "", "id", job.ID); !strings.Contains(w.Body.String(), `"progress":""`) {
		t.Errorf("status of a cancelled run: %s", w.Body)
	}
}

func scenarioFioSucceeds(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitDone(t, job)
	waitFor(t, "the PVC to be deleted", func() bool { return !fc.exists(t, "pvc", testBenchNS, job.pvcName) })
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("status %s: %s", s, e)
	}
	job.mu.Lock()
	results, _ := job.Result["results"].([]FioTestResult)
	job.mu.Unlock()
	if len(results) != 2 || results[0].IOPS != 25600 || results[1].Label != "Custom (64k random mixed)" {
		t.Errorf("results: %+v", results)
	}
	waitFor(t, "the result to be saved", func() bool { return fc.exists(t, "configmap", testBenchNS, resultsConfigMapName) })
	// Live logs, saved results and deleting a result, as the UI does after a run.
	if w := call(t, handleBenchmarkLogs, "GET", "/api/v1/bench/logs/"+job.ID, "", "id", job.ID); w.Code != http.StatusOK {
		t.Errorf("logs: %d", w.Code)
	}
	if w := call(t, handleListResults, "GET", "/api/v1/results", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), job.ID) {
		t.Errorf("results: %d %s", w.Code, w.Body)
	}
	if w := call(t, handleDeleteResult, "DELETE", "/api/v1/results/"+job.ID, "", "id", job.ID); w.Code != http.StatusNoContent {
		t.Errorf("delete result: %d %s", w.Code, w.Body)
	}
}

// fio ran out of space: the run fails with fio's error instead of completing with
// made-up numbers, nothing is saved, and the PVC is removed.
func scenarioFioNoSpace(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitDone(t, job)
	s, e := job.snapshot()
	if s != "failed" || !strings.Contains(e, "Random Read: fio error 28 (no space left on device)") ||
		!strings.Contains(e, "fio: io_u error on file /data/rand-read.0.0: No space left on device") {
		t.Fatalf("status %s: %s", s, e)
	}
	waitFor(t, "the Job and PVC to be deleted", func() bool {
		return !fc.exists(t, "job", testBenchNS, job.ID) && !fc.exists(t, "pvc", testBenchNS, job.pvcName)
	})
	if fc.exists(t, "configmap", testBenchNS, resultsConfigMapName) {
		t.Error("a failed run must not be saved as a result")
	}
}

func scenarioFioTimesOut(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	useTimeout(20 * time.Millisecond)
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "timed out") {
		t.Fatalf("status %s: %s", s, e)
	}
	waitFor(t, "the Job and PVC to be deleted", func() bool {
		return !fc.exists(t, "job", testBenchNS, job.ID) && !fc.exists(t, "pvc", testBenchNS, job.pvcName)
	})
}

func scenarioFioCancelled(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitFor(t, "the bench Job", func() bool { return fc.exists(t, "job", testBenchNS, job.ID) })
	if w := call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+job.ID, "", "id", job.ID); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	waitFor(t, "the Job and PVC to be deleted", func() bool {
		return !fc.exists(t, "job", testBenchNS, job.ID) && !fc.exists(t, "pvc", testBenchNS, job.pvcName)
	})
	waitReleased(t)
	if s, _ := job.snapshot(); s != "cancelled" {
		t.Errorf("status %s, want cancelled", s)
	}
	if w := call(t, handleBenchmarkStatus, "GET", "/api/v1/bench/status/"+job.ID, "", "id", job.ID); !strings.Contains(w.Body.String(), `"progress":""`) {
		t.Errorf("status of a cancelled run: %s", w.Body)
	}
}

func scenarioStatusAndStorageClasses(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	if w := call(t, handleOdfStatus, "GET", "/api/v1/odf-status", ""); !strings.Contains(w.Body.String(), `"available":true`) {
		t.Errorf("odf-status: %s", w.Body)
	}
	// Without the mon secret the runner falls back to looking for a StorageCluster.
	if err := fc.cs.Tracker().Delete(kindGVR["secret"], testCephNS, "rook-ceph-mon"); err != nil {
		t.Fatal(err)
	}
	if w := call(t, handleOdfStatus, "GET", "/api/v1/odf-status", ""); !strings.Contains(w.Body.String(), `"available":false`) {
		t.Errorf("odf-status without ODF: %s", w.Body)
	}
	if w := call(t, handleListStorageClasses, "GET", "/api/v1/storageclasses", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"fast"`) {
		t.Errorf("storageclasses: %d %s", w.Code, w.Body)
	}
	if w := call(t, handleActiveBenchmark, "GET", "/api/v1/bench/active", ""); w.Code != http.StatusOK {
		t.Errorf("active: %d", w.Code)
	}
}

func scenarioStartupCleanup(t *testing.T, fc *fakeCluster) {
	useCluster(t, fc)
	ctx := context.Background()
	for _, name := range []string{cephConfigName, "ceph-bench-config-other"} {
		_ = fc.cs.Tracker().Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testCephNS}})
		_ = fc.cs.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testCephNS}})
	}
	deleteLeftoverCephConfig(ctx, fc.cs, testCephNS)
	if fc.exists(t, "configmap", testCephNS, cephConfigName) || fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("the leftover ceph-bench-config ConfigMap and Secret must be deleted")
	}
	for _, kind := range []string{"configmap", "secret"} {
		if !fc.exists(t, kind, testCephNS, "ceph-bench-config-other") {
			t.Errorf("startup cleanup touched a %s it does not own", kind)
		}
	}
	if !fc.exists(t, "secret", testCephNS, "rook-ceph-mon") {
		t.Error("startup cleanup touched a Rook secret")
	}
	// Running it again (nothing left) is quiet.
	deleteLeftoverCephConfig(ctx, fc.cs, testCephNS)
}

var scenarios = []struct {
	name    string
	outcome jobOutcome
	run     func(*testing.T, *fakeCluster)
}{
	{"rados succeeds", jobSucceeds, scenarioRadosSucceeds},
	{"rados with the client.admin key", jobSucceeds, scenarioRadosClientAdminKey},
	{"rados job fails", jobFails, scenarioRadosFails},
	{"rados test fails", jobRadosSeqFails, scenarioRadosTestFails},
	{"rados times out", jobHangs, scenarioRadosTimesOut},
	{"rados cancelled", jobHangs, scenarioRadosCancelled},
	{"fio succeeds", jobSucceeds, scenarioFioSucceeds},
	{"fio runs out of space", jobFioNoSpace, scenarioFioNoSpace},
	{"fio pod dies part way", jobFioPodDies, scenarioFioPodDies},
	{"fio output unreadable", jobSucceedsNoPod, scenarioFioOutputUnreadable},
	{"fio times out", jobHangs, scenarioFioTimesOut},
	{"fio cancelled", jobHangs, scenarioFioCancelled},
	{"status and storageclasses", jobSucceeds, scenarioStatusAndStorageClasses},
	{"startup cleanup", jobSucceeds, scenarioStartupCleanup},
}

func TestScenarios(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) { sc.run(t, newFakeCluster(t, sc.outcome)) })
	}
}

// A typo in the PVC size used to panic in the benchmark goroutine and kill the runner.
func TestBadPvcSizeIsABadRequest(t *testing.T) {
	useCluster(t, newFakeCluster(t, jobSucceeds))
	w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", `{"pvcSize":"10Gix","workloads":["rand-read"]}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "pvcSize") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if running, _, _ := isAnyBenchmarkRunning(); running {
		t.Fatal("a rejected request must not start a benchmark")
	}
}

// A poll that was already running when the user cancelled could still Get the Job
// that cancel had just deleted, and its failure replaced "cancelled" with "failed".
func TestCancelledRunStaysCancelled(t *testing.T) {
	for _, end := range []func(*benchmarkJob){
		func(j *benchmarkJob) { j.fail("get job: jobs.batch \"x\" not found") },
		func(j *benchmarkJob) { j.complete(map[string]interface{}{"type": "fio"}, "logs") },
	} {
		job := &benchmarkJob{ID: "fio-1", Status: "cancelled", Error: "Cancelled by user"}
		end(job)
		if s, e := job.snapshot(); s != "cancelled" || e != "Cancelled by user" || job.Result != nil {
			t.Errorf("status %s, error %q, result %v", s, e, job.Result)
		}
	}
}

// Two start requests at the same moment both passed the "is anything running?"
// check before either registered its run.
func TestOnlyOneBenchmarkStartsAtOnce(t *testing.T) {
	fc := newFakeCluster(t, jobHangs)
	useCluster(t, fc)
	const n = 20
	codes := make(chan int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				codes <- call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody).Code
			} else {
				codes <- call(t, handleStartRadosBench, "POST", "/api/v1/bench/rados", radosBody).Code
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(codes)
	accepted := 0
	for c := range codes {
		switch c {
		case http.StatusAccepted:
			accepted++
		case http.StatusConflict:
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d benchmarks started, want 1", accepted)
	}
	// Stop the one that started, so it doesn't outlive the test.
	job := onlyBenchmark(t)
	call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+job.ID, "", "id", job.ID)
	waitFor(t, "cleanup", func() bool { return !fc.exists(t, "job", job.jobNamespace, job.ID) })
}

// pgCount was validated but never reached the pool, so it is no longer part of the
// API. Older UIs still send it: the request works, and the pool gets the runner's PG
// count. The test pool has a quota of the write limit from the free-space check.
func TestPgCountFromOlderUIsIsIgnored(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	job := startRados(t, fc, `{"poolName":"bench-test","pgCount":256,"objectSize":"4M","threads":16,"tests":["write"],"keepPool":true}`)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("status %s: %s", s, e)
	}
	obj, err := fc.dyn.Tracker().Get(cephBlockPoolGVR, testCephNS, "bench-test")
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(obj.(*unstructured.Unstructured).Object, "spec")
	want := map[string]interface{}{
		"failureDomain": "host",
		"replicated":    map[string]interface{}{"size": int64(3)},
		"parameters":    map[string]interface{}{"pg_autoscale_mode": "off", "pg_num": "32"},
		"quotas":        map[string]interface{}{"maxSize": "10Gi"},
	}
	if !reflect.DeepEqual(spec, want) {
		t.Errorf("pool spec: %v", spec)
	}
}

// waitReleased waits until no benchmark holds the one-at-a-time lock.
func waitReleased(t *testing.T) {
	t.Helper()
	waitFor(t, "the benchmark lock to be released", func() bool {
		running, _, _ := isAnyBenchmarkRunning()
		return !running
	})
}

// receive waits up to 10 seconds for a signal from a blocked fake API call.
func receive(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Cancel used to release the one-benchmark lock at once and clean up in the
// background, so a new run could start while the old pool was being deleted.
func TestCancelKeepsTheLockUntilCleanupIsDone(t *testing.T) {
	fc := newFakeCluster(t, jobHangs)
	useCluster(t, fc)
	deleting, unblock := make(chan struct{}, 1), make(chan struct{})
	fc.dyn.PrependReactor("delete", "cephblockpools", func(k8stesting.Action) (bool, runtime.Object, error) {
		deleting <- struct{}{}
		<-unblock
		return false, nil, nil
	})
	job := startRados(t, fc, radosBody)
	waitFor(t, "the bench Job", func() bool { return fc.exists(t, "job", testCephNS, job.ID) })
	if w := call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+job.ID, "", "id", job.ID); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	receive(t, "the pool delete", deleting)

	// Cancelled, but still deleting its pool: no new run may start yet.
	if s, _ := job.snapshot(); s != "cancelled" {
		t.Errorf("status %s, want cancelled", s)
	}
	if w := call(t, handleStartRadosBench, "POST", "/api/v1/bench/rados", radosBody); w.Code != http.StatusConflict {
		t.Fatalf("start during cleanup: %d %s", w.Code, w.Body)
	}

	close(unblock)
	waitReleased(t)
	if fc.exists(t, "job", testCephNS, job.ID) || fc.exists(t, "pool", testCephNS, "bench-test") || fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("the Job, pool and Ceph config Secret must be removed")
	}
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start after cleanup: %d %s", w.Code, w.Body)
	}
	// Stop it again so it doesn't outlive the test.
	_, _, id := isAnyBenchmarkRunning()
	call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+id, "", "id", id)
	waitReleased(t)
}

// A cancel while the test pool was being created could leave the pool behind.
func TestCancelDuringPoolCreationRemovesThePool(t *testing.T) {
	fc := newFakeCluster(t, jobHangs)
	useCluster(t, fc)
	creating, unblock := make(chan struct{}, 1), make(chan struct{})
	fc.dyn.PrependReactor("create", "cephblockpools", func(k8stesting.Action) (bool, runtime.Object, error) {
		creating <- struct{}{}
		<-unblock
		return false, nil, nil
	})
	job := startRados(t, fc, radosBody)
	receive(t, "the pool create", creating)
	if w := call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+job.ID, "", "id", job.ID); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	close(unblock)
	waitReleased(t)
	if fc.exists(t, "pool", testCephNS, "bench-test") || fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("the pool and Ceph config Secret must be removed")
	}
	if fc.exists(t, "job", testCephNS, job.ID) {
		t.Error("no bench Job may be created after a cancel")
	}
	if s, _ := job.snapshot(); s != "cancelled" {
		t.Errorf("status %s, want cancelled", s)
	}
}

// A run cancelled while still pending stays cancelled: its goroutine used to set it
// to running anyway, and then ran the benchmark.
func TestRunCancelledWhilePendingDoesNothing(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	ctx, cancel := context.WithCancel(context.Background())
	job := &benchmarkJob{ID: "fio-1", BenchmarkType: "fio", Status: "pending", ctx: ctx, cancelFunc: cancel,
		jobName: "fio-1", jobNamespace: testBenchNS, pvcName: "fio-bench-fio-1"}
	if _, ok := startBenchmark(job); !ok {
		t.Fatal("could not register the run")
	}
	if w := call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/fio-1", "", "id", "fio-1"); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	runFioBench(job, FioBenchRequest{PvcSize: "10Gi", Workloads: []string{"rand-read"}, IODepth: 1, NumJobs: 1, Duration: 1})
	if s, _ := job.snapshot(); s != "cancelled" {
		t.Errorf("status %s, want cancelled", s)
	}
	if running, _, _ := isAnyBenchmarkRunning(); running {
		t.Error("the cancelled run still holds the lock")
	}
	for _, a := range fc.actions() {
		if a.GetVerb() == "create" {
			t.Errorf("a cancelled run created %s", a.GetResource().Resource)
		}
	}
}
