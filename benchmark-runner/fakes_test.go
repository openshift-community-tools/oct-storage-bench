package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testBenchNS = "oct-storage-bench"
	testCephNS  = "openshift-storage"
	testCephSC  = "ocs-storagecluster-ceph-rbd"
)

// jobOutcome is what the fake cluster does with a benchmark Job.
type jobOutcome int

const (
	jobSucceeds jobOutcome = iota
	jobFails
	jobHangs // stays Pending, like a pod that can't be scheduled
	// fio runs out of space after 2 I/Os: its JSON has "error": 28 and the script
	// exits non-zero, so the Job fails (what a 1Gi PVC with 2G files did).
	jobFioNoSpace
	// rados seq fails (the other tests pass) and the script exits non-zero, so the
	// Job fails.
	jobRadosSeqFails
	// The pod is killed after fio's first workload: the Job fails and the output
	// stops part way.
	jobFioPodDies
	// The Job succeeds but its pod is gone, so its output can't be read.
	jobSucceedsNoPod
	// The script's own free-space check refuses to run (Ceph turned nearfull after
	// the runner's check): it prints the refusal and exits 3, so the Job fails.
	jobRadosRefused
)

// fakeCluster is an ODF cluster as the runner sees it: the Rook secrets and
// ConfigMaps in openshift-storage, a StorageClass, and Jobs that finish as told.
//
// Its RBAC in openshift-storage is like the API server's: the runner's calls there
// (and its SelfSubjectAccessReviews) are allowed only by a RoleBinding there that
// grants them to its ServiceAccount. It starts with ClusterRole
// oct-storage-bench-rados from deploy/rbac.yaml and the RoleBinding the first RADOS
// run creates (radosGranted); removeRadosAccess, useOldRole and removeODF change that.
type fakeCluster struct {
	cs  *fake.Clientset
	dyn *dynamicfake.FakeDynamicClient

	mu   sync.Mutex
	logs map[string]string // pod name -> its log
	// callerCalls are the calls made with a caller's token ("<token> <verb> <resource>").
	callerCalls []string
	// beforeCallerCall, when set, runs before each call made with a caller's token;
	// an error it returns is the API server's answer.
	beforeCallerCall func(verb, resource string) error
}

// testBenchNSUID is the UID of the runner's Namespace in the fake.
const testBenchNSUID = "uid-of-namespace-oct-storage-bench"

func newFakeCluster(t *testing.T, outcome jobOutcome) *fakeCluster {
	t.Helper()
	fc := &fakeCluster{logs: map[string]string{}}
	cs := fake.NewSimpleClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon", Namespace: testCephNS},
			Data: map[string][]byte{"fsid": []byte("test-fsid")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-admin-keyring", Namespace: testCephNS},
			Data: map[string][]byte{"keyring": []byte("[client.admin]\n\tkey = TESTKEY")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-config", Namespace: testCephNS},
			Data: map[string][]byte{"mon_host": []byte("[v2:mon-a:3300],[v2:mon-b:3300]")}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon-endpoints", Namespace: testCephNS},
			Data: map[string]string{"data": "a=mon-a:6789,b=mon-b:6789"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-tools", Namespace: testCephNS,
			Labels:      map[string]string{"app": "rook-ceph-tools"},
			Annotations: map[string]string{"k8s.v1.cni.cncf.io/networks": "openshift-storage/public-net"}}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fast",
			Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}}, Provisioner: "example.com/csi"},
		// ODF's RBD StorageClass: how ODF shows before the first RADOS run.
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: testCephSC}, Provisioner: "openshift-storage.rbd.csi.ceph.com",
			Parameters: map[string]string{"clusterID": testCephNS, "pool": "odf-storagecluster-cephblockpool"}},
	)
	cs.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		job := a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		switch outcome {
		case jobSucceeds, jobSucceedsNoPod:
			job.Status.Succeeded = 1
		case jobFails, jobFioNoSpace, jobRadosSeqFails, jobFioPodDies, jobRadosRefused:
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}}
		}
		// The Job controller's pod, so the runner can find it and read its logs.
		pod := job.Name + "-pod"
		if outcome == jobSucceedsNoPod {
			return false, nil, nil
		}
		_ = cs.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod, Namespace: job.Namespace,
			Labels: map[string]string{"job-name": job.Name}}})
		c := job.Spec.Template.Spec.Containers[0]
		if outcome != jobFails && outcome != jobHangs {
			fc.mu.Lock()
			if c.Name == "fio-bench" {
				fc.logs[pod] = fakeFioLogs(c.Command, outcome)
			} else {
				fc.logs[pod] = fakeRadosLogs(c.Command, outcome)
			}
			fc.mu.Unlock()
		}
		return false, nil, nil
	})

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		cephBlockPoolGVR:  "CephBlockPoolList",
		storageClusterGVR: "StorageClusterList",
	})
	dyn.PrependReactor("create", "cephblockpools", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pool := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		_ = unstructured.SetNestedField(pool.Object, "Ready", "status", "phase")
		return false, nil, nil
	})
	fc.cs, fc.dyn = cs, dyn

	rados := loadRBAC(t).clusterRoles[radosRoleName]
	if len(rados) == 0 {
		t.Fatalf("deploy/rbac.yaml has no ClusterRole %s", radosRoleName)
	}
	for _, o := range []runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testBenchNS, UID: testBenchNSUID}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: radosRoleName}, Rules: rados},
		radosGranted(),
	} {
		if err := cs.Tracker().Add(o); err != nil {
			t.Fatal(err)
		}
	}
	// The API server refuses the runner's calls in openshift-storage that its RBAC
	// there doesn't allow.
	enforce := func(a k8stesting.Action) (bool, runtime.Object, error) {
		verb, group, resource, ns, name := describe(a)
		if ns != testCephNS || fc.runnerMay(verb, group, resource, ns, name) {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), name,
			fmt.Errorf("User \"system:serviceaccount:%s:%s\" cannot %s resource %q in the namespace %q", testBenchNS, runnerSA, verb, resource, ns))
	}
	cs.PrependReactor("*", "*", enforce)
	dyn.PrependReactor("*", "*", enforce)
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		ra := review.Spec.ResourceAttributes
		resource := ra.Resource
		if ra.Subresource != "" {
			resource += "/" + ra.Subresource
		}
		review.Status.Allowed = fc.runnerMay(ra.Verb, ra.Group, resource, ra.Namespace, ra.Name)
		return true, review, nil
	})
	return fc
}

// radosGranted is the RoleBinding the first RADOS run creates.
func radosGranted() *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: radosBindingName, Namespace: testCephNS},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: radosRoleName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: runnerSA, Namespace: testBenchNS}},
	}
}

var (
	rolesGVR        = rbacv1.SchemeGroupVersion.WithResource("roles")
	clusterRolesGVR = rbacv1.SchemeGroupVersion.WithResource("clusterroles")
	roleBindingsGVR = rbacv1.SchemeGroupVersion.WithResource("rolebindings")
)

// runnerMay answers for the fake API server whether the runner's ServiceAccount may
// make a call, from the RoleBindings and roles in the store. Only openshift-storage is
// checked here; rbac_test.go checks every call against deploy/rbac.yaml.
func (fc *fakeCluster) runnerMay(verb, group, resource, ns, name string) bool {
	if ns != testCephNS {
		return true
	}
	tracker := fc.cs.Tracker()
	list, err := tracker.List(roleBindingsGVR, rbacv1.SchemeGroupVersion.WithKind("RoleBinding"), ns)
	if err != nil {
		return false
	}
	for _, rb := range list.(*rbacv1.RoleBindingList).Items {
		if !bindsRunner(rb.Subjects) {
			continue
		}
		var rules []rbacv1.PolicyRule
		switch rb.RoleRef.Kind {
		case "ClusterRole":
			if o, err := tracker.Get(clusterRolesGVR, "", rb.RoleRef.Name); err == nil {
				rules = o.(*rbacv1.ClusterRole).Rules
			}
		case "Role":
			if o, err := tracker.Get(rolesGVR, ns, rb.RoleRef.Name); err == nil {
				rules = o.(*rbacv1.Role).Rules
			}
		}
		if rulesAllow(rules, verb, group, resource, name) {
			return true
		}
	}
	return false
}

// removeRadosAccess makes a fresh install: the ClusterRole is there, not bound.
func (fc *fakeCluster) removeRadosAccess(t *testing.T) {
	t.Helper()
	if err := fc.cs.Tracker().Delete(roleBindingsGVR, testCephNS, radosBindingName); err != nil {
		t.Fatal(err)
	}
}

// useOldRole makes a cluster upgraded from 0.2.1: its Role and RoleBinding
// oct-storage-bench-rados in openshift-storage stay behind (the storefront never
// deletes objects a new bundle drops), and nothing else grants the RADOS rules.
func (fc *fakeCluster) useOldRole(t *testing.T) {
	t.Helper()
	fc.removeRadosAccess(t)
	o, err := fc.cs.Tracker().Get(clusterRolesGVR, "", radosRoleName)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range []runtime.Object{
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: radosRoleName, Namespace: testCephNS}, Rules: o.(*rbacv1.ClusterRole).Rules},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: radosBindingName, Namespace: testCephNS},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: radosRoleName},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: runnerSA, Namespace: testBenchNS}},
		},
	} {
		if err := fc.cs.Tracker().Add(obj); err != nil {
			t.Fatal(err)
		}
	}
}

// removeODF makes a cluster without ODF: no openshift-storage namespace (nothing in
// it, so nothing grants the runner anything there), no Ceph mgr metrics Service, and
// only StorageClasses that aren't Ceph. Call it after useCluster.
func (fc *fakeCluster) removeODF(t *testing.T) {
	t.Helper()
	tracker := fc.cs.Tracker()
	fc.removeCephStorageClass(t)
	for gvr, kind := range map[schema.GroupVersionResource]string{
		kindGVR["secret"]:    "Secret",
		kindGVR["configmap"]: "ConfigMap",
		roleBindingsGVR:      "RoleBinding",
		corev1.SchemeGroupVersion.WithResource("pods"): "Pod",
	} {
		list, err := tracker.List(gvr, gvr.GroupVersion().WithKind(kind), testCephNS)
		if err != nil {
			t.Fatal(err)
		}
		objs, err := meta.ExtractList(list)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			if err := tracker.Delete(gvr, testCephNS, o.(metav1.Object).GetName()); err != nil {
				t.Fatal(err)
			}
		}
	}
	testEnv.Lock()
	testEnv.capMissingNS = testCephNS
	testEnv.Unlock()
}

// removeCephStorageClass removes ODF's StorageClass.
func (fc *fakeCluster) removeCephStorageClass(t *testing.T) {
	t.Helper()
	if err := fc.cs.Tracker().Delete(storagev1.SchemeGroupVersion.WithResource("storageclasses"), "", testCephSC); err != nil {
		t.Fatal(err)
	}
}

// callerClient is the client the runner gets for a caller's token: the same store,
// with the API server's answers for that user. "admin" may do anything (a cluster
// admin may create any RoleBinding); "binder" may create and read RoleBindings but not
// read Namespaces; anyone else may do neither.
func (fc *fakeCluster) callerClient(token string) kubernetes.Interface {
	c := &fake.Clientset{}
	c.AddReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		fc.mu.Lock()
		fc.callerCalls = append(fc.callerCalls, token+" "+a.GetVerb()+" "+a.GetResource().Resource)
		before := fc.beforeCallerCall
		fc.mu.Unlock()
		if before != nil {
			if err := before(a.GetVerb(), a.GetResource().Resource); err != nil {
				return true, nil, err
			}
		}
		if token != "admin" && (token != "binder" || a.GetResource().Resource != "rolebindings") {
			return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "",
				fmt.Errorf("User %q cannot %s resource %q in the namespace %q", token, a.GetVerb(), a.GetResource().Resource, a.GetNamespace()))
		}
		return false, nil, nil
	})
	c.AddReactor("*", "*", k8stesting.ObjectReaction(fc.cs.Tracker()))
	return c
}

// calls returns the calls made with a caller's token.
func (fc *fakeCluster) calls() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return slices.Clone(fc.callerCalls)
}

// fakeFioLogs is what fioScript prints for the workloads in its command (arguments
// after "fio-bench": iodepth numjobs size, then five per workload).
func fakeFioLogs(cmd []string, outcome jobOutcome) string {
	args := cmd[7:]
	var b strings.Builder
	for i := 0; i+5 <= len(args); i += 5 {
		name := args[i]
		fmt.Fprintf(&b, "=== FIO %s (%d/%d) ===\n", name, i/5+1, len(args)/5)
		if outcome == jobFioPodDies && i > 0 {
			break
		}
		if outcome == jobFioNoSpace {
			fmt.Fprintf(&b, "fio: io_u error on file /data/%s.0.0: No space left on device: write offset=1589760000, buflen=4096\n", name)
			fmt.Fprintf(&b, "=== FIO_RESULT %s ===\n%s\n", name, fioNoSpaceJSON)
			continue
		}
		fmt.Fprintf(&b, "Jobs: 4 (f=4): [r(4)][50.0%%][r=100MiB/s][r=25.6k IOPS][eta 00m:15s]\n")
		fmt.Fprintf(&b, "=== FIO_RESULT %s ===\n%s\n", name, fioGoodJSON)
	}
	return b.String()
}

// fakeRadosLogs is what radosScript prints for the tests in its command (arguments
// after "rados-bench": pool threads size duration cleanup max-objects write-bytes,
// then the tests).
func fakeRadosLogs(cmd []string, outcome jobOutcome) string {
	var b strings.Builder
	b.WriteString("=== RADOS CHECK ===\n")
	if outcome == jobRadosRefused {
		b.WriteString("=== RADOS REFUSED ===\nCeph is low on free space. A benchmark could fill an OSD, and a full OSD stops writes to every pool on the cluster. Free up space or add capacity first.\n" +
			"[WRN] OSD_NEARFULL: 1 nearfull osd(s)\n")
		return b.String()
	}
	for _, test := range cmd[11:] {
		fmt.Fprintf(&b, "=== RADOS %s ===\n", strings.ToUpper(test))
		if test == "seq" && outcome == jobRadosSeqFails {
			b.WriteString("hints = 1\nbenchmark_data_bench-pod_1_object0 is not correct!\n" +
				"read got -2\nerror during benchmark: (2) No such file or directory\n" +
				"error 2: (2) No such file or directory\n")
			continue
		}
		b.WriteString(radosGoodOutput)
	}
	if cmd[8] == "1" {
		b.WriteString("=== RADOS CLEANUP ===\nRemoved 1234 objects\n")
	}
	return b.String()
}

const radosGoodOutput = `hints = 1
  sec Cur ops   started  finished  avg MB/s  cur MB/s last lat(s)  avg lat(s)
    0       0         0         0         0         0           -           0
Total time run:         30.0253
Total writes made:      1234
Bandwidth (MB/sec):     164.39
Average IOPS:           41
Stddev IOPS:            2.5
Average Latency(s):     0.389
Stddev Latency(s):      0.05
Max latency(s):         0.9
Min latency(s):         0.1
`

const fioGoodJSON = `{"fio version":"fio-3.27","jobs":[{"jobname":"x","error":0,
  "read":{"bw":102400,"iops":25600,"total_ios":768000,"lat_ns":{"mean":1250000},
    "clat_ns":{"percentile":{"50.000000":1000000,"95.000000":2000000,"99.000000":3000000}}},
  "write":{"bw":0,"iops":0,"total_ios":0,"lat_ns":{"mean":0},"clat_ns":{}}}]}`

// From the failed end-to-end run: 2 I/Os, then ENOSPC. Its numbers used to be
// reported as 125 IOPS.
const fioNoSpaceJSON = `{"fio version":"fio-3.27","jobs":[{"jobname":"x","error":28,
  "read":{"bw":0,"iops":0,"total_ios":0,"lat_ns":{"mean":0},"clat_ns":{}},
  "write":{"bw":250,"iops":125,"total_ios":2,"lat_ns":{"mean":15668300},
    "clat_ns":{"percentile":{"50.000000":3883008,"95.000000":3883008,"99.000000":3883008}}}}]}`

// logsClientset is the fake clientset, except that pod logs come from fc.logs (the
// plain fake always returns "fake logs"). The log request is still recorded as an
// action, so the RBAC test sees it.
type logsClientset struct {
	*fake.Clientset
	fc *fakeCluster
}

func (c logsClientset) CoreV1() corev1client.CoreV1Interface {
	return logsCoreV1{c.Clientset.CoreV1(), c.fc}
}

type logsCoreV1 struct {
	corev1client.CoreV1Interface
	fc *fakeCluster
}

func (c logsCoreV1) Pods(namespace string) corev1client.PodInterface {
	return logsPods{c.CoreV1Interface.Pods(namespace), c.fc}
}

type logsPods struct {
	corev1client.PodInterface
	fc *fakeCluster
}

func (p logsPods) GetLogs(name string, opts *corev1.PodLogOptions) *rest.Request {
	_ = p.PodInterface.GetLogs(name, opts)
	p.fc.mu.Lock()
	body := p.fc.logs[name]
	p.fc.mu.Unlock()
	client := &fakerest.RESTClient{
		Client: fakerest.CreateHTTPClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		GroupVersion:         corev1.SchemeGroupVersion,
		VersionedAPIPath:     "/api/v1/namespaces/x/pods/" + name + "/log",
	}
	return client.Request()
}

// actions are every API call the runner made with its ServiceAccount.
func (fc *fakeCluster) actions() []k8stesting.Action {
	return append(fc.cs.Actions(), fc.dyn.Actions()...)
}

var kindGVR = map[string]schema.GroupVersionResource{
	"secret":    corev1.SchemeGroupVersion.WithResource("secrets"),
	"configmap": corev1.SchemeGroupVersion.WithResource("configmaps"),
	"job":       batchv1.SchemeGroupVersion.WithResource("jobs"),
	"pvc":       corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"),
	"pool":      cephBlockPoolGVR,
}

// exists looks in the fake's store directly, so the check is not recorded as one of
// the runner's API calls.
func (fc *fakeCluster) exists(t *testing.T, kind, namespace, name string) bool {
	t.Helper()
	gvr, ok := kindGVR[kind]
	if !ok {
		t.Fatalf("unknown kind %s", kind)
	}
	tracker := fc.cs.Tracker()
	if kind == "pool" {
		tracker = fc.dyn.Tracker()
	}
	_, err := tracker.Get(gvr, namespace, name)
	return err == nil
}

// The runner's test seams are set once in TestMain and never written again, because
// a benchmark goroutine from an earlier test may still be reading them. Each test
// picks its fake cluster and timeout here.
var testEnv struct {
	sync.Mutex
	fc      *fakeCluster
	timeout time.Duration // benchTimeout override; 0 means the real one
	// capacity is what the Ceph mgr metrics say (healthyCeph unless a test sets
	// it), or capErr when they can't be read.
	capacity *cephCapacity
	capErr   error
	capNS    string // the Ceph namespace of the last metrics read
	// capMissingNS has no metrics Service: reading its metrics is "no such host".
	capMissingNS string
	// capHook, when set, answers the metrics reads instead (called with testEnv held).
	capHook func(namespace string) (*cephCapacity, error)
}

// healthyCeph is a cluster with plenty of room: 30 TB raw, 10 TB of it free for
// every pool, no nearfull OSDs.
func healthyCeph() *cephCapacity {
	return &cephCapacity{Health: "HEALTH_OK", RatiosKnown: true, NearfullRatio: 0.75, FullRatio: 0.85, TotalBytes: 30e12,
		Pools: map[string]cephPool{
			"odf-storagecluster-cephblockpool": {RawPerByte: 3, AvailRaw: 10e12},
			"fast-pool":                        {RawPerByte: 2, AvailRaw: 10e12},
		}}
}

// useCapacity makes the Ceph mgr metrics return c, or fail with err.
func useCapacity(c *cephCapacity, err error) {
	testEnv.Lock()
	testEnv.capacity, testEnv.capErr = c, err
	testEnv.Unlock()
}

func TestMain(m *testing.M) {
	pollInterval = time.Millisecond
	realTimeout := benchTimeout
	kubeClients = func() (kubernetes.Interface, dynamic.Interface, error) {
		testEnv.Lock()
		defer testEnv.Unlock()
		if testEnv.fc == nil {
			return nil, nil, errors.New("no fake cluster")
		}
		return logsClientset{testEnv.fc.cs, testEnv.fc}, testEnv.fc.dyn, nil
	}
	benchTimeout = func(runSeconds, tests int) time.Duration {
		testEnv.Lock()
		defer testEnv.Unlock()
		if testEnv.timeout > 0 {
			return testEnv.timeout
		}
		return realTimeout(runSeconds, tests)
	}
	fetchCephCapacity = func(_ context.Context, namespace string) (*cephCapacity, error) {
		testEnv.Lock()
		defer testEnv.Unlock()
		testEnv.capNS = namespace
		if testEnv.capHook != nil {
			return testEnv.capHook(namespace)
		}
		if namespace == testEnv.capMissingNS {
			return nil, &net.DNSError{Err: "no such host", Name: "rook-ceph-mgr." + namespace + ".svc", IsNotFound: true}
		}
		return testEnv.capacity, testEnv.capErr
	}
	poolDeleteWait = 20 * time.Millisecond
	poolUnlistWait = 50 * time.Millisecond
	grantPoll = time.Millisecond
	callerClients = func(token string) (kubernetes.Interface, error) {
		testEnv.Lock()
		defer testEnv.Unlock()
		if testEnv.fc == nil {
			return nil, errors.New("no fake cluster")
		}
		return testEnv.fc.callerClient(token), nil
	}
	os.Setenv("NAMESPACE", testBenchNS)
	os.Setenv("CEPH_NAMESPACE", testCephNS)
	os.Exit(m.Run())
}

// useCluster points the runner at fc and starts with no benchmarks.
func useCluster(t *testing.T, fc *fakeCluster) {
	t.Helper()
	testEnv.Lock()
	testEnv.fc, testEnv.timeout = fc, 0
	testEnv.capacity, testEnv.capErr, testEnv.capMissingNS, testEnv.capHook = healthyCeph(), nil, "", nil
	testEnv.Unlock()
	resetBenchmarks()
	// A run's goroutine cleans up before it releases the lock; let it finish here
	// so it never cleans up in the next test's cluster.
	t.Cleanup(func() {
		waitReleased(t)
		resetBenchmarks()
	})
}

// useTimeout makes benchmark Jobs time out after d.
func useTimeout(d time.Duration) {
	testEnv.Lock()
	testEnv.timeout = d
	testEnv.Unlock()
}

func resetBenchmarks() {
	benchmarks.Lock()
	benchmarks.m = make(map[string]*benchmarkJob)
	benchmarks.Unlock()
}

// waitFor polls cond for up to 10 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func onlyBenchmark(t *testing.T) *benchmarkJob {
	t.Helper()
	benchmarks.RLock()
	defer benchmarks.RUnlock()
	if len(benchmarks.m) != 1 {
		t.Fatalf("want 1 benchmark, have %d", len(benchmarks.m))
	}
	for _, j := range benchmarks.m {
		return j
	}
	return nil
}

func (j *benchmarkJob) snapshot() (status, errMsg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.Status, j.Error
}
