package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
)

// apiRoutes is the permission table: what the caller must be allowed to do for each
// route (checked with the caller's own token by backend-security-kit), and the
// handler that runs after the check. The rule is "what you would need to do the same
// with oc":
//   - reading status, StorageClasses, Ceph free space, logs and saved results needs list on
//     StorageClasses, which any user who picks storage in the console has;
//   - a FIO run creates a PVC and a Job in the runner's namespace;
//   - a RADOS run creates a CephBlockPool and a Job in the Ceph namespace (the Job
//     mounts the Ceph admin keyring, which creating Jobs there already allows); the
//     first one also grants the runner its RADOS rules there, with the caller's token,
//     so the API server decides whether the caller may (access.go);
//   - cancelling deletes the run's Job, in the namespace it runs in;
//   - deleting a saved result updates the results ConfigMap.
func apiRoutes() []auth.Route {
	benchNS := envOrDefault("NAMESPACE", "oct-storage-bench")
	cephNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")
	read := []auth.Check{{Verb: "list", Group: "storage.k8s.io", Resource: "storageclasses"}}
	jobs := func(verb string, ns auth.Extractor) auth.Check {
		return auth.Check{Verb: verb, Group: "batch", Resource: "jobs", Namespace: ns}
	}
	return []auth.Route{
		{Pattern: "GET /api/v1/odf-status", Handler: http.HandlerFunc(handleOdfStatus), Checks: read},
		{Pattern: "GET /api/v1/storageclasses", Handler: http.HandlerFunc(handleListStorageClasses), Checks: read},
		{Pattern: "GET /api/v1/bench/active", Handler: http.HandlerFunc(handleActiveBenchmark), Checks: read},
		{Pattern: "GET /api/v1/bench/status/{id}", Handler: http.HandlerFunc(handleBenchmarkStatus), Checks: read},
		{Pattern: "GET /api/v1/bench/logs/{id}", Handler: http.HandlerFunc(handleBenchmarkLogs), Checks: read},
		{Pattern: "GET /api/v1/results", Handler: http.HandlerFunc(handleListResults), Checks: read},
		{Pattern: "GET /api/v1/capacity", Handler: http.HandlerFunc(handleCapacity), Checks: read},

		{Pattern: "POST /api/v1/bench/fio", Handler: http.HandlerFunc(handleStartFioBench), Checks: []auth.Check{
			{Verb: "create", Resource: "persistentvolumeclaims", Namespace: auth.Fixed(benchNS)},
			jobs("create", auth.Fixed(benchNS)),
		}},
		{Pattern: "POST /api/v1/bench/rados", Handler: http.HandlerFunc(handleStartRadosBench), Checks: []auth.Check{
			{Verb: "create", Group: "ceph.rook.io", Resource: "cephblockpools", Namespace: auth.Fixed(cephNS)},
			jobs("create", auth.Fixed(cephNS)),
		}},
		{Pattern: "DELETE /api/v1/bench/{id}", Handler: http.HandlerFunc(handleCancelBenchmark), Checks: []auth.Check{
			jobs("delete", benchNamespace(benchNS, cephNS)),
		}},
		{Pattern: "DELETE /api/v1/results/{id}", Handler: http.HandlerFunc(handleDeleteResult), Checks: []auth.Check{
			{Verb: "update", Resource: "configmaps", Namespace: auth.Fixed(benchNS), Name: auth.Fixed(resultsConfigMapName)},
		}},

		{Pattern: "GET /healthz", Public: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})},
	}
}

// benchNamespace is where a benchmark's Job runs, from its id: RADOS runs in the Ceph
// namespace, FIO in the runner's own.
func benchNamespace(benchNS, cephNS string) auth.Extractor {
	return func(r *http.Request) string {
		if strings.HasPrefix(r.PathValue("id"), "rados-") {
			return cephNS
		}
		return benchNS
	}
}

// writeJSON sends a JSON response.
func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON: %v", err)
	}
}

// writeError sends a JSON error response.
func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// isAnyBenchmarkRunning checks if any benchmark is currently active (running, or
// still cleaning up).
func isAnyBenchmarkRunning() (bool, string, string) {
	benchmarks.RLock()
	defer benchmarks.RUnlock()
	for _, job := range benchmarks.m {
		job.mu.Lock()
		active := job.active
		bt := job.BenchmarkType
		id := job.ID
		job.mu.Unlock()
		if active {
			return true, bt, id
		}
	}
	return false, "", ""
}

// handleActiveBenchmark returns the currently running benchmark, if any.
func handleActiveBenchmark(w http.ResponseWriter, _ *http.Request) {
	running, benchType, id := isAnyBenchmarkRunning()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"running":       running,
		"benchmarkType": benchType,
		"id":            id,
	})
}
