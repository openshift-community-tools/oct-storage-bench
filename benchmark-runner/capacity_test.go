package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// The Ceph mgr metrics of the cluster whose OSD a RADOS benchmark filled, a few
// minutes after it was recovered (trimmed): 11 OSDs nearfull and 4 backfillfull.
const nearfullMetrics = `# HELP ceph_health_status Cluster health status
# TYPE ceph_health_status untyped
ceph_health_status 1.0
ceph_osd_nearfull_ratio 0.75
ceph_osd_full_ratio 0.8500000238418579
ceph_cluster_total_bytes 24004819722240.0
ceph_health_detail{name="OSD_DOWN",severity="HEALTH_WARN",message=""} 0.0
ceph_health_detail{name="AUTH_INSECURE_KEYS_ALLOWED",severity="HEALTH_WARN",message="a \"quoted\", odd {message}"} 1.0
ceph_health_detail{name="OSD_NEARFULL",severity="HEALTH_WARN",message=""} 1.0
ceph_health_detail{name="POOL_NEARFULL",severity="HEALTH_WARN",message=""} 0.0
ceph_health_detail{name="OSD_BACKFILLFULL",severity="HEALTH_WARN",message=""} 1.0
ceph_health_detail{name="OSD_FULL",severity="HEALTH_ERR",message=""} 0.0
ceph_pool_metadata{pool_id="2",name="odf-storagecluster-cephblockpool",type="replicated",description="replica:3",compression_mode="none",application="Block"} 1.0
ceph_pool_metadata{pool_id="13",name="fast-pool",type="replicated",description="replica:2",compression_mode="none",application="Block"} 1.0
ceph_pool_metadata{pool_id="20",name="ec-pool",type="erasure",description="ec:2+1",compression_mode="none",application="Block"} 1.0
ceph_pool_avail_raw{pool_id="2"} 281675196995.0
ceph_pool_avail_raw{pool_id="13"} 281675196995.0
ceph_pool_avail_raw{pool_id="20"} 281675196995.0
ceph_pool_max_avail{pool_id="2"} 93891731456.0
`

// Ceph 19 (Squid) and 18 (Reef) export no ceph_osd_nearfull_ratio or
// ceph_osd_full_ratio (trimmed).
const squidMetrics = `ceph_health_status 0.0
ceph_cluster_total_bytes 30000000000000.0
ceph_health_detail{name="OSD_NEARFULL",severity="HEALTH_WARN"} 0.0
ceph_pool_metadata{pool_id="1",name=".mgr",type="replicated",description="replica:3",compression_mode="none"} 1.0
ceph_pool_metadata{pool_id="2",name="ocs-storagecluster-cephblockpool",type="replicated",description="replica:3",compression_mode="none"} 1.0
ceph_pool_avail_raw{pool_id="1"} 10000000000000.0
ceph_pool_avail_raw{pool_id="2"} 10000000000000.0
`

func TestParseCephMetrics(t *testing.T) {
	c, err := parseCephMetrics(strings.NewReader(nearfullMetrics))
	if err != nil {
		t.Fatal(err)
	}
	if c.Health != "HEALTH_WARN" || !c.RatiosKnown || c.NearfullRatio != 0.75 || c.FullRatio < 0.85 || c.FullRatio > 0.8501 || c.TotalBytes != 24004819722240 {
		t.Errorf("parsed %+v", c)
	}
	if strings.Join(c.FullChecks, ",") != "OSD_BACKFILLFULL,OSD_NEARFULL" {
		t.Errorf("full checks %v", c.FullChecks)
	}
	if p := c.Pools["fast-pool"]; p.RawPerByte != 2 || p.AvailRaw != 281675196995 {
		t.Errorf("fast-pool %+v", p)
	}
	if p := c.Pools["ec-pool"]; p.RawPerByte != 1.5 {
		t.Errorf("ec-pool %+v", p)
	}
	if _, err := parseCephMetrics(strings.NewReader("ceph_health_status 0.0\n")); err == nil {
		t.Error("metrics without free-space figures must be an error")
	}
}

// Ceph before 20 doesn't export its ratios: the check assumes the default margin
// (10% of the raw capacity) and says so, instead of refusing every run.
func TestRatiosMissingBeforeCeph20(t *testing.T) {
	c, err := parseCephMetrics(strings.NewReader(squidMetrics))
	if err != nil {
		t.Fatal(err)
	}
	if c.RatiosKnown || c.Health != "HEALTH_OK" {
		t.Fatalf("parsed %+v", c)
	}
	v := radosVerdict(c, "bench-test")
	// (10e12 - 0.10 × 30e12) / 3
	if !v.OK || v.SafeBytes != 2333333333333 || v.NearfullRatio != 0 || !strings.Contains(v.Note, "assumed the default margin") {
		t.Errorf("verdict %+v", v)
	}
	c.Pools[".mgr"] = cephPool{RawPerByte: 3, AvailRaw: 0.1*30e12 + 3*5e8}
	if v := radosVerdict(c, "bench-test"); v.OK || !strings.Contains(v.Reason, "reaches Ceph's nearfull ratio") {
		t.Errorf("too tight: %+v", v)
	}
}

func TestRadosVerdict(t *testing.T) {
	// Nearfull and backfillfull OSDs: refused.
	c, _ := parseCephMetrics(strings.NewReader(nearfullMetrics))
	v := radosVerdict(c, "bench-test")
	if v.OK || !strings.Contains(v.Reason, "OSD_BACKFILLFULL, OSD_NEARFULL") || !strings.Contains(v.Reason, "stops writes to every pool") {
		t.Errorf("nearfull cluster: %+v", v)
	}

	// The same numbers without the health checks (they lag): the fullest OSD is
	// already past nearfull, so nothing is safe to write.
	c.FullChecks = nil
	v = radosVerdict(c, "bench-test")
	if v.OK || v.SafeBytes != 0 || !strings.Contains(v.Reason, "can take only 0 MiB more") || !strings.Contains(v.Reason, "nearfull ratio (75%)") {
		t.Errorf("past nearfull: %+v", v)
	}

	// Plenty of room: the configured maximum.
	v = radosVerdict(healthyCeph(), "bench-test")
	// (10e12 raw - 0.1 × 30e12) / 3 replicas = 2.33e12 bytes safe.
	if !v.OK || v.WriteBytes != 10<<30 || v.SafeBytes != 2333333333333 || v.Note != "" {
		t.Errorf("healthy cluster: %+v", v)
	}

	// HEALTH_ERR: refused (Rook doesn't create or delete pools then).
	errCeph := healthyCeph()
	errCeph.Health = "HEALTH_ERR"
	if v := radosVerdict(errCeph, "bench-test"); v.OK || !strings.Contains(v.Reason, "HEALTH_ERR") {
		t.Errorf("HEALTH_ERR: %+v", v)
	}

	// Ratios the wrong way round: no negative margin.
	odd := healthyCeph()
	odd.NearfullRatio, odd.FullRatio = 0.9, 0.85
	if v := radosVerdict(odd, "bench-test"); v.SafeBytes != 3333333333333 {
		t.Errorf("misordered ratios: %+v", v)
	}

	// Less room than the maximum: the write limit shrinks to what is safe.
	tight := healthyCeph()
	tight.Pools["fast-pool"] = cephPool{RawPerByte: 2, AvailRaw: 0.1*30e12 + 3*4e9}
	v = radosVerdict(tight, "bench-test")
	if !v.OK || v.WriteBytes != 4e9 || v.SafeBytes != 4e9 {
		t.Errorf("tight cluster: %+v", v)
	}
	// Under 1 GiB safe: refused.
	tight.Pools["fast-pool"] = cephPool{RawPerByte: 2, AvailRaw: 0.1*30e12 + 3*5e8}
	if v = radosVerdict(tight, "bench-test"); v.OK || !strings.Contains(v.Reason, "needs at least 1.0 GiB") {
		t.Errorf("too tight: %+v", v)
	}
}

// Rook adopts an existing Ceph pool of the CephBlockPool's name and would set the
// test pool's PG count and quota on it: a name taken by a CephBlockPool that isn't
// Storage Bench's is refused (the page says so too), and nothing is created. A kept
// test pool is reused.
func TestRadosRefusesAnExistingCephPool(t *testing.T) {
	c := healthyCeph()
	c.Pools["bench-test"] = cephPool{RawPerByte: 3, AvailRaw: 10e12}
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	useCapacity(c, nil)
	addPool(t, fc, map[string]interface{}{"team": "storage"}, false)
	if w := call(t, handleCapacity, "GET", "/api/v1/capacity?type=rados&poolName=bench-test", ""); !strings.Contains(w.Body.String(), `"ok":false`) ||
		!strings.Contains(w.Body.String(), "isn't a Storage Bench test pool") {
		t.Errorf("capacity: %s", w.Body)
	}
	if w := call(t, handleStartRadosBench, "POST", "/api/v1/bench/rados", radosBody); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "already exists, and it isn't a Storage Bench test pool") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	noCreates(t, fc)

	// Our own kept pool is reused.
	fc = newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	useCapacity(c, nil)
	addPool(t, fc, map[string]interface{}{"oct-storage-bench/managed": "true"}, false)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("kept pool: status %s: %s", s, e)
	}

	// Pool names must start with bench-, so they can't be one of the cluster's pools.
	body := strings.Replace(radosBody, `"bench-test"`, `"ocs-storagecluster-cephfilesystem-data0"`, 1)
	if w := call(t, handleStartRadosBench, "POST", "/api/v1/bench/rados", body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "must start with bench-") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestFioVerdict(t *testing.T) {
	rbd := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "ceph-rbd"},
		Provisioner: "openshift-storage.rbd.csi.ceph.com", Parameters: map[string]string{"pool": "fast-pool"}}

	if v := fioVerdict(rbd, "openshift-storage", 10<<30, healthyCeph()); !v.OK || v.Pool != "fast-pool" || v.SafeBytes != 3500000000000 {
		// (10e12 - 0.1 × 30e12) / 2 replicas
		t.Errorf("healthy: %+v", v)
	}
	c, _ := parseCephMetrics(strings.NewReader(nearfullMetrics))
	if v := fioVerdict(rbd, "openshift-storage", 10<<30, c); v.OK || !strings.Contains(v.Reason, "OSD_NEARFULL") {
		t.Errorf("nearfull: %+v", v)
	}
	tight := healthyCeph()
	tight.Pools["fast-pool"] = cephPool{RawPerByte: 2, AvailRaw: 0.1*30e12 + 2*5e9}
	if v := fioVerdict(rbd, "openshift-storage", 10<<30, tight); v.OK || !strings.Contains(v.Reason, "PVC size (10.0 GiB)") || !strings.Contains(v.Reason, "only 4.7 GiB") {
		t.Errorf("PVC larger than the safe space: %+v", v)
	}

	// A pool the metrics don't list (another Ceph cluster) is refused, not checked
	// against some other pool.
	other := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"},
		Provisioner: "openshift-storage.rbd.csi.ceph.com", Parameters: map[string]string{"pool": "remote-pool", "clusterID": "other-ceph"}}
	if v := fioVerdict(other, "other-ceph", 1<<30, healthyCeph()); v.OK || !strings.Contains(v.Reason, "remote-pool, which the Ceph metrics in namespace other-ceph don't list") {
		t.Errorf("unknown pool: %+v", v)
	}

	// An erasure-coded data pool counts too: the smaller safe space of the two.
	ec := healthyCeph()
	ec.Pools["ec-data"] = cephPool{RawPerByte: 1.5, AvailRaw: 0.1*30e12 + 1.5*2e9}
	withData := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "ceph-ec"},
		Provisioner: "openshift-storage.rbd.csi.ceph.com", Parameters: map[string]string{"pool": "fast-pool", "dataPool": "ec-data"}}
	if v := fioVerdict(withData, "openshift-storage", 10<<30, ec); v.OK || v.SafeBytes != 2e9 || v.Pool != "fast-pool,ec-data" {
		t.Errorf("data pool: %+v", v)
	}

	cephfs := &storagev1.StorageClass{Provisioner: "openshift-storage.cephfs.csi.ceph.com", Parameters: map[string]string{"fsName": "myfs"}}
	if pools, ceph := cephPoolsOf(cephfs); !ceph || len(pools) != 1 || pools[0] != "myfs-data0" {
		t.Errorf("cephfs pools %q %v", pools, ceph)
	}
	if ns := cephNamespaceOf(other); ns != "other-ceph" {
		t.Errorf("namespace from clusterID: %q", ns)
	}
}

// addCephRBDClass adds a Ceph RBD StorageClass to the fake cluster.
func addCephRBDClass(t *testing.T, fc *fakeCluster) {
	t.Helper()
	if err := fc.cs.Tracker().Add(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "ceph-rbd"},
		Provisioner: "openshift-storage.rbd.csi.ceph.com", Parameters: map[string]string{"pool": "fast-pool"}}); err != nil {
		t.Fatal(err)
	}
}

func nearfullCeph() *cephCapacity {
	c := healthyCeph()
	c.Health, c.FullChecks = "HEALTH_WARN", []string{"OSD_NEARFULL"}
	return c
}

// noCreates fails the test if the runner created anything (its access reviews create
// nothing).
func noCreates(t *testing.T, fc *fakeCluster) {
	t.Helper()
	for _, a := range fc.actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource != "selfsubjectaccessreviews" {
			t.Errorf("a refused run created %s", a.GetResource().Resource)
		}
	}
	benchmarks.RLock()
	defer benchmarks.RUnlock()
	if len(benchmarks.m) != 0 {
		t.Error("a refused run was registered")
	}
}

// A RADOS run is refused before anything is created when Ceph is low on space, or
// when its free space can't be read.
func TestRadosRefusedWhenCephIsLowOnSpace(t *testing.T) {
	for _, c := range []struct {
		name string
		cap  *cephCapacity
		err  error
		want string
	}{
		{"nearfull", nearfullCeph(), nil, "OSD_NEARFULL"},
		{"metrics unreadable", nil, errors.New("dial tcp: connection refused"), "Could not check Ceph's free space"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeCluster(t, jobSucceeds)
			useCluster(t, fc)
			useCapacity(c.cap, c.err)
			w := call(t, handleStartRadosBench, "POST", "/api/v1/bench/rados", radosBody)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), c.want) {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			noCreates(t, fc)
		})
	}
}

// A FIO run on Ceph storage is refused before anything is created when Ceph is low
// on space; on other storage it runs.
func TestFioRefusedOnCephWhenCephIsLowOnSpace(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	addCephRBDClass(t, fc)
	useCapacity(nearfullCeph(), nil)
	body := strings.Replace(fioBody, `"storageClass":"fast"`, `"storageClass":"ceph-rbd"`, 1)
	w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", body)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "OSD_NEARFULL") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	noCreates(t, fc)

	// The StorageClass "fast" isn't Ceph: not checked.
	if w := call(t, handleStartFioBench, "POST", "/api/v1/bench/fio", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("FIO on storage that isn't Ceph: %d %s", w.Code, w.Body)
	}
	waitDone(t, onlyBenchmark(t))
}

func TestCapacityEndpoint(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	addCephRBDClass(t, fc)
	w := call(t, handleCapacity, "GET", "/api/v1/capacity?type=rados", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), `"writeBytes":10737418240`) {
		t.Errorf("rados: %d %s", w.Code, w.Body)
	}
	useCapacity(nearfullCeph(), nil)
	w = call(t, handleCapacity, "GET", "/api/v1/capacity?type=fio&storageClass=ceph-rbd&pvcSize=10Gi", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":false`) || !strings.Contains(w.Body.String(), "OSD_NEARFULL") {
		t.Errorf("fio on Ceph: %d %s", w.Code, w.Body)
	}
	w = call(t, handleCapacity, "GET", "/api/v1/capacity?type=fio", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), `"cephBacked":false`) {
		t.Errorf("fio on the default StorageClass: %d %s", w.Code, w.Body)
	}
	if w = call(t, handleCapacity, "GET", "/api/v1/capacity", ""); w.Code != http.StatusBadRequest {
		t.Errorf("no type: %d", w.Code)
	}
}

// benchCommand is the command of the bench Job the run created.
func benchCommand(t *testing.T, fc *fakeCluster) []string {
	t.Helper()
	for _, a := range fc.cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "jobs" {
			return a.(k8stesting.CreateAction).GetObject().(*batchv1.Job).Spec.Template.Spec.Containers[0].Command
		}
	}
	t.Fatal("no bench Job was created")
	return nil
}

// The runner's own temporary pool is deleted as a whole, so the script skips
// "rados cleanup". A kept pool, or a pool that already existed, still gets it.
func TestObjectCleanupOnlyWhenThePoolStays(t *testing.T) {
	for _, c := range []struct {
		name, body string
		existing   map[string]interface{} // labels of a pool that already exists
		cleanup    string
	}{
		{"own temporary pool", radosBody, nil, "0"},
		{"kept pool", strings.Replace(radosBody, `"keepPool":false`, `"keepPool":true`, 1), nil, "1"},
		{"someone else's pool", radosBody, map[string]interface{}{"team": "storage"}, "1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeCluster(t, jobSucceeds)
			useCluster(t, fc)
			if c.existing != nil {
				addPool(t, fc, c.existing, false)
			}
			job := startRados(t, fc, c.body)
			waitDone(t, job)
			if s, e := job.snapshot(); s != "completed" {
				t.Fatalf("status %s: %s", s, e)
			}
			cmd := benchCommand(t, fc)
			if cmd[8] != c.cleanup || cmd[9] != "2304" {
				t.Errorf("cleanup %q, max objects %q", cmd[8], cmd[9])
			}
			waitReleased(t)
			if c.existing != nil && !fc.exists(t, "pool", testCephNS, "bench-test") {
				t.Error("a pool the runner doesn't manage must not be deleted")
			}
			if strings.Contains(job.Logs, "CLEANUP") != (c.cleanup == "1") {
				t.Errorf("logs: %s", job.Logs)
			}
		})
	}
}

func addPool(t *testing.T, fc *fakeCluster, labels map[string]interface{}, deleting bool) {
	t.Helper()
	meta := map[string]interface{}{"name": "bench-test", "namespace": testCephNS, "labels": labels}
	if deleting {
		meta["deletionTimestamp"] = time.Now().UTC().Format(time.RFC3339)
		meta["finalizers"] = []interface{}{"cephblockpool.ceph.rook.io"}
	}
	pool := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "ceph.rook.io/v1", "kind": "CephBlockPool", "metadata": meta,
		"status": map[string]interface{}{"phase": "Ready"},
	}}
	if err := fc.dyn.Tracker().Add(pool); err != nil {
		t.Fatal(err)
	}
}

// A pool that is still being deleted (Rook stuck, for example on a HEALTH_ERR
// cluster) is not reused.
func TestPoolBeingDeletedIsNotReused(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	addPool(t, fc, map[string]interface{}{"oct-storage-bench/managed": "true"}, true)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "still being deleted") {
		t.Fatalf("status %s: %s", s, e)
	}
	waitReleased(t)
	for _, a := range fc.cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "jobs" {
			t.Error("no bench Job may be created")
		}
	}
	if fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("the Ceph config Secret must be removed")
	}
}

// The script's own check (right before writing) refused: the run fails with its
// explanation alone, and everything is cleaned up.
func TestScriptRefusalFailsTheRunWithItsReason(t *testing.T) {
	fc := newFakeCluster(t, jobRadosRefused)
	useCluster(t, fc)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitReleased(t)
	s, e := job.snapshot()
	if s != "failed" || !strings.HasPrefix(e, "The benchmark did not run. Ceph is low on free space.") ||
		!strings.Contains(e, "OSD_NEARFULL: 1 nearfull osd(s)") || strings.Contains(e, "job failed") {
		t.Fatalf("status %s: %s", s, e)
	}
	if fc.exists(t, "job", testCephNS, job.ID) || fc.exists(t, "pool", testCephNS, "bench-test") || fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("the Job, pool and Ceph config Secret must be removed")
	}
}

// When Rook doesn't remove the deleted test pool (it skips pools while Ceph is
// HEALTH_ERR), the run says so, with the command that removes it.
func TestPoolStuckDeletingIsReported(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	c := healthyCeph()
	c.Health = "HEALTH_ERR"
	fc.dyn.PrependReactor("delete", "cephblockpools", func(k8stesting.Action) (bool, runtime.Object, error) {
		// Accepted, but the finalizer keeps the pool.
		useCapacity(c, nil)
		return true, nil, nil
	})
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitReleased(t)
	w := call(t, handleBenchmarkStatus, "GET", "/api/v1/bench/status/"+job.ID, "", "id", job.ID)
	if !strings.Contains(w.Body.String(), `"warning":"The test pool openshift-storage/bench-test is still being deleted`) ||
		!strings.Contains(w.Body.String(), "HEALTH_ERR") ||
		!strings.Contains(w.Body.String(), "ceph osd pool rm bench-test bench-test --yes-i-really-really-mean-it") {
		t.Errorf("status: %s", w.Body)
	}
}

// Every path that ends a run cleans up first, so a warning about the pool is in the
// status as soon as the run is failed (the UI stops polling then).
func TestPoolWarningIsInTheFinalStatus(t *testing.T) {
	fc := newFakeCluster(t, jobHangs)
	useCluster(t, fc)
	useTimeout(20 * time.Millisecond)
	fc.dyn.PrependReactor("delete", "cephblockpools", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil // accepted, but the finalizer keeps the pool
	})
	job := startRados(t, fc, radosBody)
	waitFor(t, "the run to fail", func() bool { s, _ := job.snapshot(); return s == "failed" })
	job.mu.Lock()
	warning, errMsg := job.Warning, job.Error
	job.mu.Unlock()
	if !strings.Contains(errMsg, "timed out") || !strings.Contains(warning, "still being deleted") {
		t.Errorf("error %q, warning %q", errMsg, warning)
	}
	if fc.exists(t, "secret", testCephNS, cephConfigName) {
		t.Error("the Ceph config Secret must be gone before the run fails")
	}
}

// A delete call that fails is reported too.
func TestPoolDeleteErrorIsReported(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.dyn.PrependReactor("delete", "cephblockpools", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("admission webhook said no")
	})
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	job.mu.Lock()
	warning, status := job.Warning, job.Status
	job.mu.Unlock()
	if status != "completed" || !strings.Contains(warning, "Could not delete the test pool openshift-storage/bench-test: admission webhook said no") {
		t.Errorf("status %s, warning %q", status, warning)
	}
}

// A pool that never becomes Ready (Rook doesn't create pools while Ceph is
// HEALTH_ERR) fails the run instead of benchmarking a pool without its PG count and
// quota.
func TestPoolNotReadyFailsTheRun(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.dyn.PrependReactor("create", "cephblockpools", func(a k8stesting.Action) (bool, runtime.Object, error) {
		obj := a.(k8stesting.CreateAction).GetObject()
		return true, obj, fc.dyn.Tracker().Create(cephBlockPoolGVR, obj, testCephNS)
	})
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	waitReleased(t)
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "did not become Ready") {
		t.Fatalf("status %s: %s", s, e)
	}
	for _, a := range fc.cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "jobs" {
			t.Error("no bench Job may be created")
		}
	}
	if fc.exists(t, "pool", testCephNS, "bench-test") {
		t.Error("the pool must be removed")
	}
}

// A FIO run reads the metrics of the Ceph cluster its StorageClass uses (clusterID).
func TestFioChecksTheStorageClassesCephCluster(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	if err := fc.cs.Tracker().Add(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "other-rbd"},
		Provisioner: "other-ceph.rbd.csi.ceph.com", Parameters: map[string]string{"pool": "fast-pool", "clusterID": "other-ceph"}}); err != nil {
		t.Fatal(err)
	}
	w := call(t, handleCapacity, "GET", "/api/v1/capacity?type=fio&storageClass=other-rbd&pvcSize=1Gi", "")
	testEnv.Lock()
	ns := testEnv.capNS
	testEnv.Unlock()
	if ns != "other-ceph" || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Errorf("namespace %q: %s", ns, w.Body)
	}
}

// The capacity endpoint checks the pool name like the start request, so the UI
// disables Run and says why instead of the start failing with a 400.
func TestCapacityChecksThePoolName(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	w := call(t, handleCapacity, "GET", "/api/v1/capacity?type=rados&poolName=my-pool", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":false`) || !strings.Contains(w.Body.String(), "must start with bench-") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// clusterID isn't always a namespace: without a metrics Service there, FIO uses the
// runner's Ceph cluster (its pools must still be listed). Other errors refuse.
func TestFioFallsBackToTheRunnersCephNamespace(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	if err := fc.cs.Tracker().Add(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "hashed-rbd"},
		Provisioner: "openshift-storage.rbd.csi.ceph.com", Parameters: map[string]string{"pool": "fast-pool", "clusterID": "5f1c2a"}}); err != nil {
		t.Fatal(err)
	}
	testEnv.Lock()
	testEnv.capMissingNS = "5f1c2a"
	testEnv.Unlock()
	w := call(t, handleCapacity, "GET", "/api/v1/capacity?type=fio&storageClass=hashed-rbd&pvcSize=1Gi", "")
	testEnv.Lock()
	ns := testEnv.capNS
	testEnv.Unlock()
	if ns != testCephNS || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Errorf("namespace %q: %s", ns, w.Body)
	}

	useCapacity(nil, errors.New("connection refused"))
	w = call(t, handleCapacity, "GET", "/api/v1/capacity?type=fio&storageClass=hashed-rbd&pvcSize=1Gi", "")
	if !strings.Contains(w.Body.String(), `"ok":false`) || !strings.Contains(w.Body.String(), "connection refused") {
		t.Errorf("unreadable metrics: %s", w.Body)
	}
}

// The result records the thread count the write test actually ran with.
func TestResultRecordsTheEffectiveThreadCount(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	job := startRados(t, fc, `{"poolName":"bench-test","objectSize":"64M","threads":256,"tests":["write"]}`)
	waitDone(t, job)
	job.mu.Lock()
	config, _ := job.Result["config"].(RadosBenchRequest)
	job.mu.Unlock()
	// 90% of 10Gi in 64M objects: 144.
	if config.Threads != 144 || benchCommand(t, fc)[5] != "144" {
		t.Errorf("config %+v", config)
	}
}
