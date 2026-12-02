package main

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/kubeclient"
)

// ssarAPI answers SelfSubjectAccessReviews like the API server would for these users:
//   - "admin" may do anything;
//   - "viewer" may only list StorageClasses (any console user);
//   - "fio-user" may also create PVCs and Jobs and delete Jobs in oct-storage-bench;
//   - "rados-user" may create CephBlockPools and Jobs in openshift-storage;
//   - any other token is rejected (401).
//
// It records every review it was asked.
type ssarAPI struct {
	mu      sync.Mutex
	reviews []kubeclient.ResourceAttributes
}

func (s *ssarAPI) allowed(tok string, ra kubeclient.ResourceAttributes) bool {
	switch tok {
	case "admin":
		return true
	case "viewer":
		return ra.Verb == "list" && ra.Resource == "storageclasses"
	case "fio-user":
		return ra.Verb == "list" && ra.Resource == "storageclasses" ||
			ra.Namespace == testBenchNS && (ra.Verb == "create" && (ra.Resource == "persistentvolumeclaims" || ra.Resource == "jobs") ||
				ra.Verb == "delete" && ra.Resource == "jobs")
	case "rados-user":
		return ra.Namespace == testCephNS && ra.Verb == "create" && (ra.Resource == "cephblockpools" || ra.Resource == "jobs")
	}
	return false
}

func newSSARAPI(t *testing.T) (*ssarAPI, *kubeclient.Client) {
	t.Helper()
	api := &ssarAPI{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !map[string]bool{"admin": true, "viewer": true, "fio-user": true, "rados-user": true}[tok] {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Spec struct {
				ResourceAttributes kubeclient.ResourceAttributes `json:"resourceAttributes"`
			} `json:"spec"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ra := req.Spec.ResourceAttributes
		api.mu.Lock()
		api.reviews = append(api.reviews, ra)
		api.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"allowed": api.allowed(tok, ra)}})
	}))
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("sa"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := kubeclient.New(srv.URL, ca, tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	return api, c
}

func serve(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func enforcingHandler(t *testing.T) (*ssarAPI, http.Handler) {
	t.Helper()
	api, client := newSSARAPI(t)
	authz, err := auth.New(auth.Options{Extension: extension, Mode: auth.Enforce, Client: client}, apiRoutes())
	if err != nil {
		t.Fatalf("permission table: %v", err)
	}
	return api, authz.Handler()
}

func TestPermissionTable(t *testing.T) {
	_, h := enforcingHandler(t)
	cases := []struct {
		name, method, path, token, body string
		want                            int
	}{
		{"no token", "GET", "/api/v1/storageclasses", "", "", 401},
		{"unknown token", "GET", "/api/v1/storageclasses", "forged", "", 401},
		{"health needs no user", "GET", "/healthz", "", "", 200},
		{"unmapped route", "GET", "/api/v1/anything", "admin", "", 403},

		{"viewer reads StorageClasses", "GET", "/api/v1/storageclasses", "viewer", "", 200},
		{"viewer reads ODF status", "GET", "/api/v1/odf-status", "viewer", "", 200},
		{"viewer reads the active benchmark", "GET", "/api/v1/bench/active", "viewer", "", 200},
		{"viewer reads results", "GET", "/api/v1/results", "viewer", "", 200},
		{"viewer polls a status", "GET", "/api/v1/bench/status/fio-1", "viewer", "", 404},
		{"viewer reads logs", "GET", "/api/v1/bench/logs/fio-1", "viewer", "", 404},

		{"viewer can't start FIO", "POST", "/api/v1/bench/fio", "viewer", fioBody, 403},
		{"viewer can't start RADOS", "POST", "/api/v1/bench/rados", "viewer", radosBody, 403},
		{"viewer can't cancel", "DELETE", "/api/v1/bench/fio-1", "viewer", "", 403},
		{"viewer can't delete results", "DELETE", "/api/v1/results/fio-1", "viewer", "", 403},

		// Creating Jobs and PVCs in oct-storage-bench is not enough for RADOS, and the
		// other way round.
		{"FIO user can't start RADOS", "POST", "/api/v1/bench/rados", "fio-user", radosBody, 403},
		{"RADOS user can't start FIO", "POST", "/api/v1/bench/fio", "rados-user", fioBody, 403},
		{"FIO user can't cancel a RADOS run", "DELETE", "/api/v1/bench/rados-1", "fio-user", "", 403},
		{"FIO user may cancel a FIO run", "DELETE", "/api/v1/bench/fio-1", "fio-user", "", 404},
		{"FIO user can't delete results", "DELETE", "/api/v1/results/fio-1", "fio-user", "", 403},

		// Allowed callers still get a 400 for bad input, and nothing starts.
		{"injection in objectSize", "POST", "/api/v1/bench/rados", "admin", `{"objectSize":"4M; id","tests":["write"]}`, 400},
		{"injection in poolName", "POST", "/api/v1/bench/rados", "admin", `{"poolName":"x$(id)","tests":["write"]}`, 400},
		{"injection in a test name", "POST", "/api/v1/bench/rados", "admin", `{"tests":["write; id"]}`, 400},
		{"injection in bs", "POST", "/api/v1/bench/fio", "admin",
			`{"workloads":["custom"],"customWorkload":{"bs":"4k\nid","pattern":"random","operation":"read"}}`, 400},
		{"injection in a workload name", "POST", "/api/v1/bench/fio", "admin", `{"workloads":["rand-read;id"]}`, 400},
		{"injection in storageClass", "POST", "/api/v1/bench/fio", "admin", `{"storageClass":"a b","workloads":["rand-read"]}`, 400},
		{"PVC size typo", "POST", "/api/v1/bench/fio", "admin", `{"pvcSize":"10Gix","workloads":["rand-read"]}`, 400},
		{"wrong JSON type", "POST", "/api/v1/bench/fio", "admin", `{"ioDepth":"32","workloads":["rand-read"]}`, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useCluster(t, newFakeCluster(t, jobSucceeds))
			if w := serve(h, c.method, c.path, c.token, c.body); w.Code != c.want {
				t.Errorf("got %d want %d: %s", w.Code, c.want, w.Body)
			}
			if running, _, _ := isAnyBenchmarkRunning(); running {
				t.Error("a benchmark was started")
			}
		})
	}
}

// Allowed users start the benchmarks the UI sends, and the checks ask for exactly the
// permissions the table promises.
func TestAllowedUsersStartBenchmarks(t *testing.T) {
	api, h := enforcingHandler(t)
	for _, c := range []struct{ token, path, body string }{
		{"fio-user", "/api/v1/bench/fio", fioBody},
		{"rados-user", "/api/v1/bench/rados", radosBody},
	} {
		t.Run(c.token, func(t *testing.T) {
			fc := newFakeCluster(t, jobSucceeds)
			useCluster(t, fc)
			if w := serve(h, "POST", c.path, c.token, c.body); w.Code != http.StatusAccepted {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
			job := onlyBenchmark(t)
			waitDone(t, job)
			if s, e := job.snapshot(); s != "completed" {
				t.Fatalf("status %s: %s", s, e)
			}
			waitFor(t, "the result to be saved", func() bool { return fc.exists(t, "configmap", testBenchNS, resultsConfigMapName) })
			waitFor(t, "cleanup", func() bool {
				return !fc.exists(t, "secret", testCephNS, cephConfigName) && !fc.exists(t, "job", job.jobNamespace, job.ID)
			})
		})
	}
	want := map[string]bool{
		"create persistentvolumeclaims  " + testBenchNS:    false,
		"create jobs batch " + testBenchNS:                 false,
		"create cephblockpools ceph.rook.io " + testCephNS: false,
		"create jobs batch " + testCephNS:                  false,
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	for _, ra := range api.reviews {
		k := ra.Verb + " " + ra.Resource + " " + ra.Group + " " + ra.Namespace
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected access review: %+v", ra)
		}
		want[k] = true
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("missing access review: %s", k)
		}
	}
}
