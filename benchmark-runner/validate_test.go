package main

import (
	"strings"
	"testing"
)

// Shell and option payloads every free-text field must refuse.
var injectionPayloads = []string{
	"4M; touch /tmp/pwned",
	"$(id)",
	"`id`",
	"4M && id",
	"4M | id",
	"4M\nid",
	"4M'",
	"4M\"",
	"-o /etc/passwd",
	"../../etc",
	" 4M",
	"4M ",
}

func validRados() RadosBenchRequest {
	return RadosBenchRequest{PoolName: "bench-test", ObjectSize: "4M", Threads: 16, Tests: []string{"write", "seq", "rand"}}
}

// RADOS objects under 4K (the UI's smallest) take more raw space per byte than the
// write limit assumes, and test pool names start with bench-.
func TestRadosObjectSizeAndPoolName(t *testing.T) {
	for _, c := range []struct {
		size, pool string
		ok         bool
	}{
		{"4K", "bench-test", true},
		{"4096", "bench-x.y", true},
		{"2K", "bench-test", false},
		{"512", "bench-test", false},
		{"4M", "my-pool", false},
		{"4M", "bench-", false},
	} {
		r := validRados()
		r.ObjectSize, r.PoolName = c.size, c.pool
		if err := validateRadosRequest(&r); (err == nil) != c.ok {
			t.Errorf("%s %s: %v", c.size, c.pool, err)
		}
	}
}

func validFio() FioBenchRequest {
	return FioBenchRequest{StorageClass: "ocs-storagecluster-ceph-rbd", PvcSize: "10Gi", Workloads: []string{"rand-read"}, IODepth: 32, NumJobs: 4}
}

// Every value the UI offers (src/utils/benchmark-types.ts) must stay valid.
func TestValidateAcceptsEverythingTheUIOffers(t *testing.T) {
	for _, size := range []string{"4K", "64K", "256K", "1M", "4M", "16M"} {
		for _, threads := range []int{1, 4, 8, 16, 32, 64} {
			req := validRados()
			req.ObjectSize, req.Threads = size, threads
			if err := validateRadosRequest(&req); err != nil {
				t.Errorf("rados size=%s threads=%d: %v", size, threads, err)
			}
		}
	}
	// The UI only offers seq and rand together with write.
	for _, tests := range [][]string{{"write"}, {"write", "seq"}, {"write", "rand"}, {"write", "seq", "rand"}} {
		req := validRados()
		req.Tests = tests
		req.KeepPool = true
		req.Description = "nightly run on new nodes ✓"
		if err := validateRadosRequest(&req); err != nil {
			t.Errorf("rados tests=%v: %v", tests, err)
		}
	}

	for _, pvc := range []string{"1Gi", "5Gi", "10Gi", "50Gi", "100Gi"} {
		for _, depth := range []int{1, 4, 8, 16, 32, 64, 128} {
			for _, jobs := range []int{1, 2, 4, 8, 16} {
				req := validFio()
				req.PvcSize, req.IODepth, req.NumJobs = pvc, depth, jobs
				req.Workloads = []string{"rand-read", "rand-write", "rand-mixed", "seq-read", "seq-write", "seq-mixed"}
				if err := validateFioRequest(&req); err != nil {
					t.Errorf("fio pvc=%s depth=%d jobs=%d: %v", pvc, depth, jobs, err)
				}
			}
		}
	}
	for _, bs := range []string{"512", "1k", "2k", "4k", "8k", "16k", "32k", "64k", "128k", "256k", "512k", "1M", "4M"} {
		for _, pattern := range []string{"random", "sequential"} {
			for _, op := range []string{"read", "write", "mixed"} {
				req := validFio()
				// The smallest per-job test file the UI can ask for: 1Gi with 16 jobs.
				req.PvcSize, req.NumJobs = "1Gi", 16
				req.Workloads = []string{"seq-read", "custom"}
				// The UI always sends rwmixread, also for read and write.
				req.CustomWorkload = &FioCustomWorkload{BS: bs, Pattern: pattern, Operation: op, RWMixRead: 70, Duration: 30}
				if err := validateFioRequest(&req); err != nil {
					t.Errorf("fio custom bs=%s %s %s: %v", bs, pattern, op, err)
				}
			}
		}
	}
	for _, d := range []int{5, 3600} {
		req := validFio()
		req.Workloads = []string{"custom"}
		req.CustomWorkload = &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: "mixed", RWMixRead: 1, Duration: d}
		if err := validateFioRequest(&req); err != nil {
			t.Errorf("fio custom duration=%d: %v", d, err)
		}
	}
	// The StorageClass list may fail to load in the UI; then it sends "" (the default class).
	req := validFio()
	req.StorageClass = ""
	if err := validateFioRequest(&req); err != nil {
		t.Errorf("fio default StorageClass: %v", err)
	}
}

func TestValidateFillsDefaults(t *testing.T) {
	r := RadosBenchRequest{Tests: []string{"write"}}
	if err := validateRadosRequest(&r); err != nil {
		t.Fatal(err)
	}
	if r.PoolName != "bench-test" || r.ObjectSize != "4M" || r.Threads != 16 {
		t.Errorf("rados defaults: %+v", r)
	}
	f := FioBenchRequest{Workloads: []string{"seq-read"}}
	if err := validateFioRequest(&f); err != nil {
		t.Fatal(err)
	}
	if f.PvcSize != "10Gi" || f.IODepth != 32 || f.NumJobs != 4 || f.Duration != 30 {
		t.Errorf("fio defaults: %+v", f)
	}
}

func TestValidateRejectsInjectionInEveryStringField(t *testing.T) {
	for _, p := range injectionPayloads {
		cases := map[string]func() error{
			"rados objectSize": func() error { r := validRados(); r.ObjectSize = p; return validateRadosRequest(&r) },
			"rados poolName":   func() error { r := validRados(); r.PoolName = p; return validateRadosRequest(&r) },
			"rados tests":      func() error { r := validRados(); r.Tests = []string{p}; return validateRadosRequest(&r) },
			"fio storageClass": func() error { f := validFio(); f.StorageClass = p; return validateFioRequest(&f) },
			"fio pvcSize":      func() error { f := validFio(); f.PvcSize = p; return validateFioRequest(&f) },
			"fio workloads":    func() error { f := validFio(); f.Workloads = []string{p}; return validateFioRequest(&f) },
			"fio custom bs": func() error {
				f := validFio()
				f.Workloads = []string{"custom"}
				f.CustomWorkload = &FioCustomWorkload{BS: p, Pattern: "random", Operation: "read"}
				return validateFioRequest(&f)
			},
			"fio custom pattern": func() error {
				f := validFio()
				f.Workloads = []string{"custom"}
				f.CustomWorkload = &FioCustomWorkload{BS: "4k", Pattern: p, Operation: "read"}
				return validateFioRequest(&f)
			},
			"fio custom operation": func() error {
				f := validFio()
				f.Workloads = []string{"custom"}
				f.CustomWorkload = &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: p}
				return validateFioRequest(&f)
			},
		}
		for field, run := range cases {
			if err := run(); err == nil {
				t.Errorf("%s accepted %q", field, p)
			}
		}
	}
}

func TestValidateRejectsOutOfRange(t *testing.T) {
	rados := map[string]func(*RadosBenchRequest){
		"negative threads":     func(r *RadosBenchRequest) { r.Threads = -1 },
		"too many threads":     func(r *RadosBenchRequest) { r.Threads = 257 },
		"object too small":     func(r *RadosBenchRequest) { r.ObjectSize = "1" },
		"object too large":     func(r *RadosBenchRequest) { r.ObjectSize = "128M" },
		"lower-case suffix":    func(r *RadosBenchRequest) { r.ObjectSize = "4m" }, // rados only takes K/M
		"gigabyte objects":     func(r *RadosBenchRequest) { r.ObjectSize = "1G" },
		"no tests":             func(r *RadosBenchRequest) { r.Tests = nil },
		"seq without write":    func(r *RadosBenchRequest) { r.Tests = []string{"seq"} },
		"reads without write":  func(r *RadosBenchRequest) { r.Tests = []string{"rand", "seq"} },
		"too many tests":       func(r *RadosBenchRequest) { r.Tests = []string{"write", "seq", "rand", "write"} },
		"upper-case pool":      func(r *RadosBenchRequest) { r.PoolName = "Bench" },
		"pool with underscore": func(r *RadosBenchRequest) { r.PoolName = "device_health_metrics" },
		"hidden pool":          func(r *RadosBenchRequest) { r.PoolName = ".mgr" },
		"long description":     func(r *RadosBenchRequest) { r.Description = strings.Repeat("x", maxDescription+1) },
	}
	for name, mutate := range rados {
		r := validRados()
		mutate(&r)
		if err := validateRadosRequest(&r); err == nil {
			t.Errorf("rados %s: accepted %+v", name, r)
		}
	}

	fio := map[string]func(*FioBenchRequest){
		"no workloads": func(f *FioBenchRequest) { f.Workloads = nil },
		"too many workloads": func(f *FioBenchRequest) {
			f.Workloads = strings.Split("rand-read,rand-read,rand-read,rand-read,rand-read,rand-read,rand-read,rand-read", ",")
		},
		"custom without spec": func(f *FioBenchRequest) { f.Workloads = []string{"custom"} },
		"negative ioDepth":    func(f *FioBenchRequest) { f.IODepth = -1 },
		"huge ioDepth":        func(f *FioBenchRequest) { f.IODepth = 4096 },
		"huge numJobs":        func(f *FioBenchRequest) { f.NumJobs = 1000 },
		"negative duration":   func(f *FioBenchRequest) { f.Duration = -30 },
		"long duration":       func(f *FioBenchRequest) { f.Duration = 3601 },
		"pvc typo":            func(f *FioBenchRequest) { f.PvcSize = "10Gix" },
		"pvc word":            func(f *FioBenchRequest) { f.PvcSize = "ten" },
		"pvc zero":            func(f *FioBenchRequest) { f.PvcSize = "0" },
		"pvc negative":        func(f *FioBenchRequest) { f.PvcSize = "-1Gi" },
		"pvc too large":       func(f *FioBenchRequest) { f.PvcSize = "1Pi" },
		// 12Mi per job: the test files can't fit.
		"pvc too small for numJobs": func(f *FioBenchRequest) { f.PvcSize, f.NumJobs = "1Gi", 64 },
		"tiny pvc":                  func(f *FioBenchRequest) { f.PvcSize, f.NumJobs = "16Mi", 1 },
		"upper-case SC":             func(f *FioBenchRequest) { f.StorageClass = "Fast" },
		"long description":          func(f *FioBenchRequest) { f.Description = strings.Repeat("é", maxDescription+1) },
		"custom bs too small": func(f *FioBenchRequest) {
			f.CustomWorkload = &FioCustomWorkload{BS: "256", Pattern: "random", Operation: "read"}
		},
		"custom bs too large": func(f *FioBenchRequest) {
			f.CustomWorkload = &FioCustomWorkload{BS: "128M", Pattern: "random", Operation: "read"}
		},
		// 51Mi per job's test file: a 64M block doesn't fit.
		"custom bs larger than the test file": func(f *FioBenchRequest) {
			f.PvcSize, f.NumJobs = "1Gi", 16
			f.CustomWorkload = &FioCustomWorkload{BS: "64M", Pattern: "random", Operation: "read"}
		},
		"custom bs empty": func(f *FioBenchRequest) {
			f.CustomWorkload = &FioCustomWorkload{BS: "", Pattern: "random", Operation: "read"}
		},
		"custom rwmixread 101": func(f *FioBenchRequest) {
			f.CustomWorkload = &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: "mixed", RWMixRead: 101}
		},
		"custom rwmixread -1": func(f *FioBenchRequest) {
			f.CustomWorkload = &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: "mixed", RWMixRead: -1}
		},
		"custom duration": func(f *FioBenchRequest) {
			f.CustomWorkload = &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: "read", Duration: 7200}
		},
	}
	for name, mutate := range fio {
		f := validFio()
		mutate(&f)
		if err := validateFioRequest(&f); err == nil {
			t.Errorf("fio %s: accepted %+v", name, f)
		}
	}
}

// seq and rand read the objects write leaves in the same run, and the script runs the
// tests in the order given, so they are put in that order once each.
func TestRadosTestsRunInOrderOnce(t *testing.T) {
	for _, c := range []struct{ in, want []string }{
		{[]string{"rand", "write", "seq"}, []string{"write", "seq", "rand"}},
		{[]string{"rand", "write", "rand"}, []string{"write", "rand"}},
		{[]string{"write", "write"}, []string{"write"}},
	} {
		r := validRados()
		r.Tests = c.in
		if err := validateRadosRequest(&r); err != nil || strings.Join(r.Tests, ",") != strings.Join(c.want, ",") {
			t.Errorf("%v: got %v, %v; want %v", c.in, r.Tests, err, c.want)
		}
	}
}

func TestTooSmallPVCMessage(t *testing.T) {
	for jobs, want := range map[int]string{1: "too small for 1 job:", 64: "too small for 64 jobs:"} {
		f := validFio()
		f.PvcSize, f.NumJobs = "16Mi", jobs
		if err := validateFioRequest(&f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("numJobs %d: %v", jobs, err)
		}
	}
}
