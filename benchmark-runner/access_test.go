package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	k8stesting "k8s.io/client-go/testing"
)

// The runner's RADOS rules in openshift-storage come from a RoleBinding the first RADOS
// run creates with the caller's token (access.go). These tests drive the real handlers
// through the permission checks, so the handler gets the caller's token.

// accessReviews are the runner's own SelfSubjectAccessReviews, in order.
func accessReviews(fc *fakeCluster) []authorizationv1.ResourceAttributes {
	var out []authorizationv1.ResourceAttributes
	for _, a := range fc.cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "selfsubjectaccessreviews" {
			out = append(out, *a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).Spec.ResourceAttributes)
		}
	}
	return out
}

func binding(t *testing.T, fc *fakeCluster) *rbacv1.RoleBinding {
	t.Helper()
	o, err := fc.cs.Tracker().Get(roleBindingsGVR, testCephNS, radosBindingName)
	if err != nil {
		return nil
	}
	return o.(*rbacv1.RoleBinding)
}

func odfStatusOf(t *testing.T) odfStatusResponse {
	t.Helper()
	w := call(t, handleOdfStatus, "GET", "/api/v1/odf-status", "")
	var s odfStatusResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &s) != nil {
		t.Fatalf("odf-status: %d %s", w.Code, w.Body)
	}
	return s
}

// startRadosAs starts a RADOS run through the permission checks as the user with this
// token, and waits for it to finish when it was accepted. It returns the HTTP status
// and the error message, if any.
func startRadosAs(t *testing.T, h http.Handler, token string) (int, string) {
	t.Helper()
	w := serve(h, "POST", "/api/v1/bench/rados", token, radosBody)
	if w.Code == http.StatusAccepted {
		job := onlyBenchmark(t)
		waitDone(t, job)
		if s, e := job.snapshot(); s != "completed" {
			t.Fatalf("status %s: %s", s, e)
		}
		waitReleased(t)
		resetBenchmarks()
		return w.Code, ""
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body, err)
	}
	return w.Code, body.Error
}

// On a fresh install the runner has no access to openshift-storage. The page still
// offers RADOS (a Ceph StorageClass shows ODF is there) and says the first run grants
// access. A cluster admin's first run checks the runner's access (each rule of the
// ClusterRole), creates the RoleBinding with the admin's token, then runs; later runs
// grant nothing.
func TestFirstRadosRunGrantsAccess(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	addCephRBDClass(t, fc)
	fc.removeRadosAccess(t)

	if s := odfStatusOf(t); !s.Available || s.AccessGranted || !strings.Contains(s.Message, grantCommand(testCephNS)) {
		t.Errorf("odf-status before the first run: %+v", s)
	}
	// It can't read CephBlockPools yet, so a listed pool's owner is unknown.
	listed := healthyCeph()
	listed.Pools["bench-test"] = cephPool{RawPerByte: 3, AvailRaw: 1e12}
	if got, err := poolStatusOf(context.Background(), listed, "bench-test"); got != poolUnknown || !apierrors.IsForbidden(err) {
		t.Errorf("pool status before the first run: %v %v", got, err)
	}

	if code, body := startRadosAs(t, h, "admin"); code != http.StatusAccepted {
		t.Fatalf("first run: %d %s", code, body)
	}
	rb := binding(t, fc)
	if rb == nil {
		t.Fatal("no RoleBinding created")
	}
	if rb.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: radosRoleName}) ||
		len(rb.Subjects) != 1 || rb.Subjects[0] != (rbacv1.Subject{Kind: "ServiceAccount", Name: runnerSA, Namespace: testBenchNS}) ||
		rb.Labels["app.kubernetes.io/managed-by"] != "oct-storage-bench" {
		t.Errorf("RoleBinding: %+v", rb)
	}
	// Owned by the runner's Namespace, so it goes with that namespace (and nobody who
	// recreates it inherits the access); no blockOwnerDeletion.
	if want := []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: testBenchNS, UID: testBenchNSUID}}; !reflect.DeepEqual(rb.OwnerReferences, want) {
		t.Errorf("owner references: %+v", rb.OwnerReferences)
	}
	if got := fc.calls(); !slices.Equal(got, []string{"admin get namespaces", "admin create rolebindings"}) {
		t.Errorf("calls with the caller's token: %v", got)
	}

	// Every rule was checked in openshift-storage, before anything was created there.
	reviews := accessReviews(fc)
	asked := map[authorizationv1.ResourceAttributes]bool{}
	for _, ra := range reviews {
		if ra.Namespace != testCephNS {
			t.Errorf("access review outside the Ceph namespace: %+v", ra)
		}
		ra.Namespace = ""
		asked[ra] = true
	}
	for _, ra := range radosAccess {
		if !asked[ra] {
			t.Errorf("not checked: %s", describeAccess(ra))
		}
	}
	lastReview, firstCreate := -1, -1
	for i, a := range fc.actions() {
		switch {
		case a.GetResource().Resource == "selfsubjectaccessreviews":
			lastReview = i
		case a.GetVerb() == "create" && firstCreate < 0:
			firstCreate = i
		}
	}
	if firstCreate < lastReview {
		t.Errorf("created something (action %d) before the access check ended (action %d)", firstCreate, lastReview)
	}

	if s := odfStatusOf(t); !s.Available || !s.AccessGranted {
		t.Errorf("odf-status after the first run: %+v", s)
	}
	// The next run, by a user who may run RADOS but not grant, needs no grant.
	if code, body := startRadosAs(t, h, "rados-user"); code != http.StatusAccepted {
		t.Fatalf("second run: %d %s", code, body)
	}
	if got := fc.calls(); len(got) != 2 {
		t.Errorf("the second run made calls with the caller's token: %v", got)
	}
}

// A run that the free-space check refuses grants nothing.
func TestRefusedRunGrantsNothing(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	useCapacity(nearfullCeph(), nil)
	if code, body := startRadosAs(t, h, "admin"); code != http.StatusConflict || !strings.Contains(body, "OSD_NEARFULL") {
		t.Fatalf("got %d %s", code, body)
	}
	if binding(t, fc) != nil || len(fc.calls()) != 0 || len(accessReviews(fc)) != 0 {
		t.Errorf("a refused run checked or granted access: %v", fc.calls())
	}
	noCreates(t, fc)
}

// A user who may run RADOS but not grant access gets an answer that says what to do,
// and nothing is created; nobody gains access through the runner. Once an admin has
// granted it, the same user can run.
func TestRadosWithoutAccessExplainsTheGrant(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	var buf syncBuffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	code, body := startRadosAs(t, h, "rados-user")
	if code != http.StatusConflict || !strings.Contains(body, "no access to namespace "+testCephNS+" yet") ||
		!strings.Contains(body, "may not create cephblockpools (ceph.rook.io)") ||
		!strings.Contains(body, `User "rados-user" cannot create resource "rolebindings"`) ||
		!strings.Contains(body, "oc create rolebinding oct-storage-bench-rados -n openshift-storage --clusterrole=oct-storage-bench-rados --serviceaccount=oct-storage-bench:benchmark-runner") {
		t.Fatalf("got %d %s", code, body)
	}
	if binding(t, fc) != nil {
		t.Fatal("a user who may not grant created the RoleBinding")
	}
	if strings.Contains(buf.String(), "has no owner") {
		t.Errorf("logged a missing owner for a binding that wasn't created: %s", buf.String())
	}
	if got := fc.calls(); !slices.Equal(got, []string{"rados-user get namespaces", "rados-user create rolebindings"}) {
		t.Errorf("calls with the caller's token: %v", got)
	}
	noCreates(t, fc)

	// What the admin's command does.
	if err := fc.cs.Tracker().Add(radosGranted()); err != nil {
		t.Fatal(err)
	}
	if code, body := startRadosAs(t, h, "rados-user"); code != http.StatusAccepted {
		t.Fatalf("after the grant: %d %s", code, body)
	}
}

// A RoleBinding of that name that grants another role, or to another subject, does
// not count as the grant: the answer says how to replace it.
func TestExistingBindingThatGrantsSomethingElse(t *testing.T) {
	sa := rbacv1.Subject{Kind: "ServiceAccount", Name: runnerSA, Namespace: testBenchNS}
	for name, rb := range map[string]*rbacv1.RoleBinding{
		"other role": {RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "view"}, Subjects: []rbacv1.Subject{sa}},
		"other subject": {RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: radosRoleName},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "other", Namespace: "team-a"}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, h := enforcingHandler(t)
			fc := newFakeCluster(t, jobSucceeds)
			useCluster(t, fc)
			fc.removeRadosAccess(t)
			rb.ObjectMeta = metav1.ObjectMeta{Name: radosBindingName, Namespace: testCephNS}
			if err := fc.cs.Tracker().Add(rb); err != nil {
				t.Fatal(err)
			}
			code, body := startRadosAs(t, h, "admin")
			fix := "oc delete rolebinding oct-storage-bench-rados -n openshift-storage && oc create rolebinding oct-storage-bench-rados -n openshift-storage --clusterrole=oct-storage-bench-rados"
			if code != http.StatusConflict || !strings.Contains(body, "does not grant ClusterRole "+radosRoleName) || !strings.Contains(body, fix) {
				t.Fatalf("got %d %s", code, body)
			}
			noCreates(t, fc)
		})
	}
}

// The right RoleBinding while the runner still lacks a rule (its ClusterRole is older
// than the runner): the answer says so at once, without waiting for an RBAC change.
// An admin's grant reads the binding, so the answer names the ClusterRole; a user who
// may not grant gets told the role behind the binding lacks rules, not the grant
// command.
func TestExistingBindingWithAnOutdatedClusterRole(t *testing.T) {
	for token, want := range map[string]string{
		"admin":      "Storage Bench has the RoleBinding " + radosBindingName + " in namespace " + testCephNS + ", but it still may not list storageclusters (ocs.openshift.io) there: ClusterRole " + radosRoleName + " is missing or out of date",
		"rados-user": "may create CephBlockPools in namespace " + testCephNS + ", but it may not list storageclusters (ocs.openshift.io) there: the role its RoleBinding there refers to is missing rules",
	} {
		t.Run(token, func(t *testing.T) {
			_, h := enforcingHandler(t)
			fc := newFakeCluster(t, jobSucceeds)
			useCluster(t, fc)
			o, err := fc.cs.Tracker().Get(clusterRolesGVR, "", radosRoleName)
			if err != nil {
				t.Fatal(err)
			}
			older := o.(*rbacv1.ClusterRole).DeepCopy()
			older.Rules = slices.DeleteFunc(older.Rules, func(r rbacv1.PolicyRule) bool { return r.Resources[0] == "storageclusters" })
			if err := fc.cs.Tracker().Update(clusterRolesGVR, older, ""); err != nil {
				t.Fatal(err)
			}
			code, body := startRadosAs(t, h, token)
			if code != http.StatusConflict || !strings.Contains(body, want) || strings.Contains(body, "oc create rolebinding") {
				t.Fatalf("got %d %s", code, body)
			}
			if n := len(accessReviews(fc)); n != len(radosAccess) {
				t.Errorf("%d access reviews: it waited for an RBAC change although the binding was already there", n)
			}
			noCreates(t, fc)
		})
	}
}

// After creating the RoleBinding, the run waits for the API server to apply it; when it
// never grants the rules (the ClusterRole is gone), the answer says so.
func TestNewBindingIsWaitedFor(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	if err := fc.cs.Tracker().Delete(clusterRolesGVR, "", radosRoleName); err != nil {
		t.Fatal(err)
	}
	code, body := startRadosAs(t, h, "admin")
	if code != http.StatusConflict || !strings.Contains(body, "ClusterRole "+radosRoleName+" is missing or out of date") {
		t.Fatalf("got %d %s", code, body)
	}
	if binding(t, fc) == nil {
		t.Fatal("no RoleBinding created")
	}
	if n := len(accessReviews(fc)); n != 1+grantPolls {
		t.Errorf("%d access reviews, want one before the grant and %d after it", n, grantPolls)
	}
}

// Two first runs at once create the RoleBinding once: check and grant are one step.
// The first create is held until another start has checked the runner's access too
// (which it can only do without the lock), or for 300 ms.
func TestConcurrentFirstRunsGrantOnce(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobHangs)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	var reviews atomic.Int32
	fc.cs.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		reviews.Add(1)
		return false, nil, nil
	})
	fc.mu.Lock()
	fc.beforeCallerCall = func(verb, _ string) error {
		if verb != "create" {
			return nil
		}
		seen := reviews.Load()
		for deadline := time.Now().Add(300 * time.Millisecond); reviews.Load() == seen && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return nil
	}
	fc.mu.Unlock()
	const n = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			serve(h, "POST", "/api/v1/bench/rados", "admin", radosBody)
		}()
	}
	close(start)
	wg.Wait()
	creates := 0
	for _, c := range fc.calls() {
		if c == "admin create rolebindings" {
			creates++
		}
	}
	if creates != 1 {
		t.Errorf("%d RoleBinding creates: %v", creates, fc.calls())
	}
	job := onlyBenchmark(t)
	call(t, handleCancelBenchmark, "DELETE", "/api/v1/bench/"+job.ID, "", "id", job.ID)
	waitReleased(t)
}

// A cluster upgraded from 0.2.1 still has its Role and RoleBinding
// oct-storage-bench-rados in openshift-storage. They grant the same rules, so RADOS
// works without a grant. If the old Role goes but its binding stays, the answer says
// how to remove both; after that the next admin run grants access the new way.
func TestOldRoleFromEarlierVersions(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.useOldRole(t)

	if s := odfStatusOf(t); !s.Available || !s.AccessGranted {
		t.Errorf("odf-status with the old Role: %+v", s)
	}
	if code, body := startRadosAs(t, h, "rados-user"); code != http.StatusAccepted {
		t.Fatalf("run with the old Role: %d %s", code, body)
	}
	if got := fc.calls(); len(got) != 0 {
		t.Errorf("the old Role grants everything, yet the run made calls with the caller's token: %v", got)
	}

	if err := fc.cs.Tracker().Delete(rolesGVR, testCephNS, radosRoleName); err != nil {
		t.Fatal(err)
	}
	code, body := startRadosAs(t, h, "admin")
	if code != http.StatusConflict || !strings.Contains(body, "0.2.1 and earlier") ||
		!strings.Contains(body, "oc delete rolebinding,role oct-storage-bench-rados -n openshift-storage --ignore-not-found") {
		t.Fatalf("old binding without its Role: %d %s", code, body)
	}

	// The cleanup command, then the next admin run.
	if err := fc.cs.Tracker().Delete(roleBindingsGVR, testCephNS, radosBindingName); err != nil {
		t.Fatal(err)
	}
	if code, body := startRadosAs(t, h, "admin"); code != http.StatusAccepted {
		t.Fatalf("after the cleanup: %d %s", code, body)
	}
	if rb := binding(t, fc); rb == nil || rb.RoleRef.Kind != "ClusterRole" {
		t.Errorf("RoleBinding after the cleanup: %+v", rb)
	}
}

// Without ODF (no openshift-storage, no Ceph metrics, no Ceph StorageClass) the
// page loads without errors, RADOS is shown as unavailable, and FIO runs on any
// StorageClass. A RADOS start is refused by the free-space check, before any grant.
func TestFioWithoutODF(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeODF(t)

	if s := odfStatusOf(t); s.Available || !strings.Contains(s.Message, "not detected") {
		t.Errorf("odf-status: %+v", s)
	}
	for path, want := range map[string]string{
		"/api/v1/storageclasses":                         `"fast"`,
		"/api/v1/capacity?type=fio&storageClass=fast":    `"cephBacked":false`,
		"/api/v1/capacity?type=fio":                      `"ok":true`,
		"/api/v1/capacity?type=rados&poolName=bench-x":   `"cephBacked":false,"ok":false,"reason":"ODF is not detected on this cluster; RADOS needs ODF."`,
		"/api/v1/bench/active":                           `"running":false`,
		"/api/v1/results":                                "[]",
		"/api/v1/odf-status":                             `"available":false`,
		"/api/v1/capacity?type=fio&storageClass=missing": `"ok":true`,
	} {
		if w := serve(h, "GET", path, "viewer", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Errorf("GET %s: %d %s", path, w.Code, w.Body)
		}
	}

	if w := serve(h, "POST", "/api/v1/bench/fio", "fio-user", fioBody); w.Code != http.StatusAccepted {
		t.Fatalf("start fio: %d %s", w.Code, w.Body)
	}
	job := onlyBenchmark(t)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("fio: status %s: %s", s, e)
	}
	waitReleased(t)
	if fc.exists(t, "pvc", testBenchNS, job.pvcName) || fc.exists(t, "job", testBenchNS, job.ID) {
		t.Error("the FIO Job and PVC must be removed")
	}
	resetBenchmarks()

	if code, body := startRadosAs(t, h, "admin"); code != http.StatusConflict || body != noODF {
		t.Fatalf("rados without ODF: %d %s", code, body)
	}
	if binding(t, fc) != nil || len(fc.calls()) != 0 || len(accessReviews(fc)) != 0 {
		t.Errorf("RADOS without ODF checked or granted access: %v", fc.calls())
	}
	for _, a := range fc.actions() {
		if a.GetNamespace() == testCephNS && a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Errorf("the runner tried to %s %s in %s", a.GetVerb(), a.GetResource().Resource, testCephNS)
		}
	}
}

// Without access to openshift-storage (no ODF, or before the first RADOS run) the
// startup cleanup logs one line, not an error per object.
func TestStartupCleanupWithoutAccess(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeODF(t)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	deleteLeftoverCephConfig(context.Background(), fc.cs, testCephNS)
	log.SetOutput(prev)
	if lines := strings.Split(strings.TrimSpace(buf.String()), "\n"); len(lines) != 1 ||
		!strings.Contains(lines[0], "ODF not detected") || !strings.Contains(lines[0], "RADOS is unavailable") || strings.Contains(lines[0], "first RADOS run") {
		t.Errorf("startup log without ODF: %q", buf.String())
	}

	// With ODF, before the first RADOS run.
	fc = newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	buf.Reset()
	log.SetOutput(&buf)
	deleteLeftoverCephConfig(context.Background(), fc.cs, testCephNS)
	log.SetOutput(prev)
	if lines := strings.Split(strings.TrimSpace(buf.String()), "\n"); len(lines) != 1 ||
		!strings.Contains(lines[0], "no access to namespace "+testCephNS+" yet (the first RADOS run grants it)") {
		t.Errorf("startup log before the first RADOS run: %q", buf.String())
	}
}

// Without ODF a RADOS start, and the free-space verdict the page shows, say ODF is
// missing, before anything else: also when the Ceph metrics could be read, and without
// reading them.
func TestRadosNeedsODF(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeODF(t)
	testEnv.Lock()
	testEnv.capMissingNS, testEnv.capNS = "", ""
	testEnv.Unlock()

	if code, body := startRadosAs(t, h, "admin"); code != http.StatusConflict || body != noODF {
		t.Fatalf("start: %d %s", code, body)
	}
	w := serve(h, "GET", "/api/v1/capacity?type=rados&poolName=bench-test", "viewer", "")
	var v capacityVerdict
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.OK || v.CephBacked || v.Reason != noODF {
		t.Errorf("capacity: %d %s", w.Code, w.Body)
	}
	testEnv.Lock()
	read := testEnv.capNS
	testEnv.Unlock()
	if read != "" {
		t.Errorf("read the Ceph metrics of %s without ODF", read)
	}
	if binding(t, fc) != nil || len(fc.calls()) != 0 || len(accessReviews(fc)) != 0 {
		t.Errorf("checked or granted access without ODF: %v", fc.calls())
	}
	noCreates(t, fc)

	// With ODF the same request is checked as before.
	fc = newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	if code, body := startRadosAs(t, h, "admin"); code != http.StatusAccepted {
		t.Fatalf("start with ODF: %d %s", code, body)
	}
}

// A caller who may create RoleBindings but not read Namespaces still grants; the
// binding then has no owner (and the runner logs that).
func TestGrantWithoutReadingTheNamespace(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	var buf syncBuffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	// "binder" may grant, but the permission checks know only admin and the users of
	// ssarAPI: call the handler directly, with the binder's token in the grant.
	if err := ensureRadosAccess(context.Background(), testCephNS, "binder"); err != nil {
		t.Fatal(err)
	}
	log.SetOutput(prev)
	if rb := binding(t, fc); rb == nil || len(rb.OwnerReferences) != 0 {
		t.Fatalf("RoleBinding: %+v", rb)
	}
	if !strings.Contains(buf.String(), "has no owner, so it won't be deleted with namespace "+testBenchNS) {
		t.Errorf("log: %s", buf.String())
	}
	if code, body := startRadosAs(t, h, "rados-user"); code != http.StatusAccepted {
		t.Fatalf("run after the grant: %d %s", code, body)
	}
}

// syncBuffer is a bytes.Buffer for log output that goroutines may write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// Someone else (another runner pod, a cluster admin) creates the right RoleBinding
// just before the runner does: the runner's create finds it, checks it, and waits for
// it to apply like its own, instead of calling the ClusterRole out of date.
func TestBindingCreatedByOthersMeanwhileIsWaitedFor(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	fc.mu.Lock()
	fc.beforeCallerCall = func(verb, _ string) error {
		if verb == "create" {
			_ = fc.cs.Tracker().Add(radosGranted())
		}
		return nil
	}
	fc.mu.Unlock()
	if code, body := startRadosAs(t, h, "admin"); code != http.StatusAccepted {
		t.Fatalf("got %d %s", code, body)
	}
	if got := fc.calls(); !slices.Equal(got, []string{"admin get namespaces", "admin create rolebindings", "admin get rolebindings"}) {
		t.Errorf("calls with the caller's token: %v", got)
	}
}

// When an access review itself fails, the run gets a 502 (not a hint to grant), and
// nothing is granted or created.
func TestAccessReviewFails(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	fc.cs.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("the API server is shutting down")
	})
	code, body := startRadosAs(t, h, "admin")
	if code != http.StatusBadGateway || !strings.Contains(body, "could not check Storage Bench's access in namespace "+testCephNS) ||
		strings.Contains(body, "oc create rolebinding") {
		t.Fatalf("got %d %s", code, body)
	}
	if binding(t, fc) != nil || len(fc.calls()) != 0 {
		t.Errorf("granted after a failed review: %v", fc.calls())
	}
	noCreates(t, fc)
}

// A create that fails for another reason than the caller's permissions is a 502 with
// the API server's error, not a permission problem.
func TestBindingCreateFails(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	fc.mu.Lock()
	fc.beforeCallerCall = func(verb, _ string) error {
		if verb == "create" {
			return apierrors.NewInternalError(errors.New("etcdserver: request timed out"))
		}
		return nil
	}
	fc.mu.Unlock()
	code, body := startRadosAs(t, h, "admin")
	if code != http.StatusBadGateway || !strings.Contains(body, "could not create RoleBinding "+radosBindingName) ||
		!strings.Contains(body, "etcdserver: request timed out") || strings.Contains(body, "your permissions") {
		t.Fatalf("got %d %s", code, body)
	}
	noCreates(t, fc)
}

// A correct binding that also grants the ClusterRole to someone else works, with a
// warning in the log.
func TestExistingBindingWithExtraSubjects(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	rb := radosGranted()
	rb.Subjects = append(rb.Subjects, rbacv1.Subject{Kind: "User", Name: "someone"})
	var buf syncBuffer
	prev := log.Writer()
	log.SetOutput(&buf)
	err := checkExistingBinding(context.Background(), fakeCallerWith(t, fc, rb), testCephNS)
	log.SetOutput(prev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "also grants ClusterRole "+radosRoleName+" (the Ceph admin keyring) to User someone") {
		t.Errorf("log: %s", buf.String())
	}
}

// fakeCallerWith replaces the fake's RoleBinding with rb and returns an admin's client.
func fakeCallerWith(t *testing.T, fc *fakeCluster, rb *rbacv1.RoleBinding) kubernetes.Interface {
	t.Helper()
	if err := fc.cs.Tracker().Update(roleBindingsGVR, rb, testCephNS); err != nil {
		t.Fatal(err)
	}
	return fc.callerClient("admin")
}

// Before the first RADOS run, ODF shows through a Ceph StorageClass of the Ceph
// namespace: its clusterID is the namespace, or (the clusterID can be a hash) its
// provisioner is that cluster's CSI driver. Another Ceph cluster's StorageClass, or
// storage that isn't Ceph, doesn't count.
func TestOdfDetectionFromStorageClasses(t *testing.T) {
	for _, c := range []struct {
		name        string
		provisioner string
		params      map[string]string
		want        bool
	}{
		{"clusterID is the namespace", "openshift-storage.rbd.csi.ceph.com", map[string]string{"clusterID": testCephNS, "pool": "p"}, true},
		{"hashed clusterID, the namespace's driver", "openshift-storage.rbd.csi.ceph.com", map[string]string{"clusterID": "5f1c2a9e", "pool": "p"}, true},
		{"CephFS, hashed clusterID", "openshift-storage.cephfs.csi.ceph.com", map[string]string{"clusterID": "5f1c2a9e", "fsName": "fs"}, true},
		{"another Ceph cluster", "other-ceph.rbd.csi.ceph.com", map[string]string{"clusterID": "other-ceph", "pool": "p"}, false},
		{"another cluster, hashed clusterID", "other-ceph.rbd.csi.ceph.com", map[string]string{"clusterID": "5f1c2a9e", "pool": "p"}, false},
		{"not Ceph", "openshift-storage.example.com", map[string]string{"clusterID": testCephNS}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeCluster(t, jobSucceeds)
			useCluster(t, fc)
			fc.removeRadosAccess(t)
			fc.removeCephStorageClass(t)
			if err := fc.cs.Tracker().Add(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "sc"},
				Provisioner: c.provisioner, Parameters: c.params}); err != nil {
				t.Fatal(err)
			}
			if s := odfStatusOf(t); s.Available != c.want || s.AccessGranted {
				t.Errorf("odf-status: %+v", s)
			}
		})
	}
}

// Reading the runner's Namespace (the binding's owner) fails for another reason than
// permissions: the grant stops with a 502 instead of creating a binding without its
// owner, which would outlive the install.
func TestNamespaceReadFails(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	fc.mu.Lock()
	fc.beforeCallerCall = func(verb, resource string) error {
		if verb == "get" && resource == "namespaces" {
			return apierrors.NewTimeoutError("request timed out", 1)
		}
		return nil
	}
	fc.mu.Unlock()
	code, body := startRadosAs(t, h, "admin")
	if code != http.StatusBadGateway || !strings.Contains(body, "could not read namespace "+testBenchNS+", the owner of RoleBinding "+radosBindingName) {
		t.Fatalf("got %d %s", code, body)
	}
	if binding(t, fc) != nil {
		t.Fatal("created the RoleBinding without its owner")
	}
	if got := fc.calls(); !slices.Equal(got, []string{"admin get namespaces"}) {
		t.Errorf("calls with the caller's token: %v", got)
	}
	noCreates(t, fc)
}

// staleCeph makes the Ceph metrics list the pool bench-test for the first n reads (the
// pool of a run that just ended: Ceph's figures show it for a while after Rook deleted
// it), then no more; with n < 0 it never goes. seen records the progress of the only
// benchmark at each read. It returns the number of reads so far.
func staleCeph(n int, seen *[]string) func() int {
	reads := 0
	testEnv.Lock()
	testEnv.capHook = func(string) (*cephCapacity, error) {
		reads++
		if seen != nil {
			benchmarks.RLock()
			for _, j := range benchmarks.m {
				j.mu.Lock()
				*seen = append(*seen, j.Progress)
				j.mu.Unlock()
			}
			benchmarks.RUnlock()
		}
		c := healthyCeph()
		if n < 0 || reads <= n {
			c.Pools["bench-test"] = cephPool{RawPerByte: 3, AvailRaw: 10e12}
		}
		return c, nil
	}
	testEnv.Unlock()
	return func() int {
		testEnv.Lock()
		defer testEnv.Unlock()
		return reads
	}
}

// A run right after another one: Ceph still lists the deleted pool bench-test, and
// there is no CephBlockPool of that name. The page notes it, and the run waits for the
// pool to go ("Waiting for the previous test pool to finish deleting..."), then runs.
func TestBackToBackRunWaitsForTheDeletedPool(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	var seen []string
	reads := staleCeph(4, &seen)
	w := call(t, handleCapacity, "GET", "/api/v1/capacity?type=rados&poolName=bench-test", "")
	if !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), "Ceph still lists a pool named bench-test") {
		t.Errorf("capacity: %s", w.Body)
	}
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "completed" {
		t.Fatalf("status %s: %s", s, e)
	}
	if n := reads(); n < 5 {
		t.Errorf("%d metrics reads: the run didn't wait for the pool to go", n)
	}
	if !slices.Contains(seen, "Waiting for the previous test pool to finish deleting...") {
		t.Errorf("progress while waiting: %q", seen)
	}
}

// A pool of that name that never goes, with no CephBlockPool: after the wait the run
// fails as for a pool that isn't Storage Bench's, and nothing was created.
func TestPoolThatStaysIsRefused(t *testing.T) {
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	staleCeph(-1, nil)
	job := startRados(t, fc, radosBody)
	waitDone(t, job)
	if s, e := job.snapshot(); s != "failed" || !strings.Contains(e, "A Ceph pool named bench-test is still there after") ||
		!strings.Contains(e, "isn't a Storage Bench test pool") {
		t.Fatalf("status %s: %s", s, e)
	}
	waitReleased(t)
	for _, a := range fc.actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource != "selfsubjectaccessreviews" {
			t.Errorf("created %s", a.GetResource().Resource)
		}
	}
}

// The first run after an upgrade, right after a run through the old Role: no access
// yet, and Ceph still lists the deleted pool. The page can't tell whose pool it is and
// says so without refusing; the run grants access first, then sees there is no
// CephBlockPool of that name, waits for the pool to go and runs.
func TestFirstRunWithAStalePoolGrantsThenRuns(t *testing.T) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	staleCeph(4, nil)
	w := serve(h, "GET", "/api/v1/capacity?type=rados&poolName=bench-test", "viewer", "")
	if !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), "can't tell yet whether it is one of its kept test pools") ||
		strings.Contains(w.Body.String(), "isn't a Storage Bench test pool") {
		t.Errorf("capacity before the grant: %s", w.Body)
	}
	if code, body := startRadosAs(t, h, "admin"); code != http.StatusAccepted {
		t.Fatalf("first run: %d %s", code, body)
	}
	if binding(t, fc) == nil {
		t.Error("no RoleBinding created")
	}
}

// A wrong binding (roleRef ClusterRole view, which may read CephBlockPools) while Ceph
// still lists the deleted pool, or while a CephBlockPool of that name isn't ours: the
// access check comes before the pool name, so the answer is the wrong-binding one with
// its fix.
func TestWrongBindingWithAStalePool(t *testing.T) {
	for _, foreignCR := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted pool still listed", true: "foreign CephBlockPool"}[foreignCR], func(t *testing.T) {
			testWrongBindingWithAStalePool(t, foreignCR)
		})
	}
}

func testWrongBindingWithAStalePool(t *testing.T, foreignCR bool) {
	_, h := enforcingHandler(t)
	fc := newFakeCluster(t, jobSucceeds)
	useCluster(t, fc)
	fc.removeRadosAccess(t)
	if foreignCR {
		addPool(t, fc, map[string]interface{}{"team": "storage"}, false)
	}
	for _, o := range []runtime.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "view"},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{"ceph.rook.io"}, Resources: []string{"cephblockpools"}, Verbs: []string{"get", "list"}}}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: radosBindingName, Namespace: testCephNS},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: runnerSA, Namespace: testBenchNS}}},
	} {
		if err := fc.cs.Tracker().Add(o); err != nil {
			t.Fatal(err)
		}
	}
	staleCeph(-1, nil)
	code, body := startRadosAs(t, h, "admin")
	if code != http.StatusConflict || !strings.Contains(body, "does not grant ClusterRole "+radosRoleName) || strings.Contains(body, "Ceph pool") {
		t.Fatalf("got %d %s", code, body)
	}
	noCreates(t, fc)
}
