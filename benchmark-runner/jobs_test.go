package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// stubTools puts fake rados, fio and ceph on PATH. rados and fio print their
// arguments as "tool [arg] [arg] ...", so a test sees exactly what the real tool
// would receive. They exit with $STUB_CODE (default 1) when one of their arguments
// equals $STUB_FAIL. ceph answers "ceph health detail" with $STUB_HEALTH (default
// HEALTH_OK), and "ceph osd df/dump -f json" with two up and in OSDs with plenty of
// room and one down OSD ($STUB_OSD_DF replaces the osd df file).
func stubTools(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	stub := `#!/bin/sh
printf '%s' "$(basename "$0")"
for a in "$@"; do printf ' [%s]' "$a"; done
printf '\n'
for a in "$@"; do [ -n "$STUB_FAIL" ] && [ "$a" = "$STUB_FAIL" ] && exit "${STUB_CODE:-1}"; done
exit 0
`
	ceph := `#!/bin/sh
d=$(dirname "$0")
[ -n "$STUB_CEPH_WARN" ] && echo "$STUB_CEPH_WARN" >&2
case "$*" in
  "health detail") printf '%s\n' "${STUB_HEALTH:-HEALTH_OK}" ;;
  "osd df -f json") cat "${STUB_OSD_DF:-$d/osd-df.json}" ;;
  "osd dump -f json") cat "${STUB_OSD_DUMP:-$d/osd-dump.json}" ;;
  *) exit 1 ;;
esac
`
	files := map[string]string{"ceph": ceph, "osd-df.json": roomyOSDs, "osd-dump.json": osdDump}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"rados", "fio"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
}

// ceph osd dump -f json (trimmed): osd.0 and osd.1 up and in, osd.2 down and out.
const osdDump = `{"full_ratio":0.85,"backfillfull_ratio":0.8,"nearfull_ratio":0.75,
  "osds":[{"osd":0,"up":1,"in":1},{"osd":1,"up":1,"in":1},{"osd":2,"up":0,"in":0}]}`

// ceph osd df -f json (trimmed): 1 TiB OSDs, 10% used; the down OSD reports 0.
const roomyOSDs = `{"nodes":[
  {"id":0,"kb":1073741824,"kb_used":107374182,"utilization":10.0},
  {"id":1,"kb":1073741824,"kb_used":107374182,"utilization":10.0},
  {"id":2,"kb":0,"kb_used":0,"utilization":0}]}`

// osd.1 is a 100 GiB OSD at 66.8%: 8.2 GiB left before nearfull (75%), less than
// the 9 GiB write (2304 objects of 4M) that could land on it.
const smallOSD = `{"nodes":[
  {"id":0,"kb":1073741824,"kb_used":107374182,"utilization":10.0},
  {"id":1,"kb":104857600,"kb_used":70000000,"utilization":66.76},
  {"id":2,"kb":0,"kb_used":0,"utilization":0}]}`

// runCommand runs a container command locally the way the container runtime would
// (exec, no shell around it) and returns its output lines. The exit status is not
// checked here (see TestFioScriptExitsWithFiosStatus).
func runCommand(t *testing.T, cmd []string, env ...string) []string {
	t.Helper()
	if _, err := os.Stat(cmd[0]); err != nil {
		t.Skipf("%s not available: %v", cmd[0], err)
	}
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Env = append(stubTools(t), env...)
	out, err := c.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("command did not run: %v\n%s", err, out)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		// Ignore anything cat finds in a real /tmp/fio-*.json on this machine.
		if strings.HasPrefix(l, "rados ") || strings.HasPrefix(l, "fio ") || strings.HasPrefix(l, "===") {
			lines = append(lines, l)
		}
	}
	return lines
}

func bracket(tool string, args ...string) string {
	return tool + " [" + strings.Join(args, "] [") + "]"
}

func TestRadosCommandRunsTheSameBenchmarksAsBefore(t *testing.T) {
	req := RadosBenchRequest{PoolName: "bench-test", ObjectSize: "4M", Threads: 16, Tests: []string{"write", "seq", "rand"}}
	// A kept or reused pool: the objects are removed at the end.
	cmd := radosCommand(req, true, 10<<30)
	if cmd[2] != radosScript {
		t.Fatal("the script must be the fixed radosScript")
	}
	got := runCommand(t, cmd)
	// What the 0.1.x shell string ran, one tool invocation per line, plus the
	// free-space check and the object limit (10Gi limit, 90% of it in 4M objects).
	if cmd[10] != "9663676416" {
		t.Errorf("write bytes %s, want 2304 × 4 MiB", cmd[10])
	}
	want := []string{
		"=== RADOS CHECK ===",
		"=== RADOS WRITE ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "write", "--no-cleanup", "--max-objects", "2304", "-t", "16", "-b", "4M"),
		"=== RADOS SEQ ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "seq", "-t", "16"),
		"=== RADOS RAND ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "rand", "-t", "16"),
		"=== RADOS CLEANUP ===",
		bracket("rados", "-p", "bench-test", "cleanup"),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A failed test used to end the run with exit 0, so the run reported completed
	// with missing results. Now the later tests and the cleanup still run (every
	// marker and output is printed), and the script exits non-zero.
	got = runCommand(t, cmd, "STUB_FAIL=seq")
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("after a failed seq test got:\n%s", strings.Join(got, "\n"))
	}
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Env = append(stubTools(t), "STUB_FAIL=seq")
	if err := c.Run(); err == nil {
		t.Error("a failed test must fail the Job")
	}
	c = exec.Command(cmd[0], cmd[1:]...)
	c.Env = stubTools(t)
	if err := c.Run(); err != nil {
		t.Errorf("all tests passed, but the script failed: %v", err)
	}
}

// The runner deletes its own temporary pool, so the script doesn't remove the
// objects one by one first (on a large write that took minutes, with the progress
// stuck at 95%).
func TestRadosScriptSkipsObjectCleanupForTheRunnersOwnPool(t *testing.T) {
	cmd := radosCommand(RadosBenchRequest{PoolName: "bench-test", ObjectSize: "4M", Threads: 16, Tests: []string{"write"}}, false, 10<<30)
	got := strings.Join(runCommand(t, cmd), "\n")
	want := strings.Join([]string{
		"=== RADOS CHECK ===",
		"=== RADOS WRITE ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "write", "--no-cleanup", "--max-objects", "2304", "-t", "16", "-b", "4M"),
	}, "\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The script checks Ceph's health right before writing, and doesn't run any test
// while an OSD or pool is nearfull, backfillfull or full. Muted checks don't count.
func TestRadosScriptRefusesWhenCephIsLowOnSpace(t *testing.T) {
	cmd := radosCommand(RadosBenchRequest{PoolName: "bench-test", ObjectSize: "4M", Threads: 16, Tests: []string{"write"}}, true, 10<<30)
	if _, err := os.Stat(cmd[0]); err != nil {
		t.Skipf("%s not available", cmd[0])
	}
	run := func(health string) (string, int) {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Env = append(stubTools(t), "STUB_HEALTH="+health)
		out, err := c.CombinedOutput()
		code := 0
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
		return string(out), code
	}
	for _, health := range []string{
		"HEALTH_WARN 11 nearfull osd(s)\n[WRN] OSD_NEARFULL: 11 nearfull osd(s)\n    osd.0 is near full",
		"HEALTH_WARN 3 backfillfull osd(s)\n[WRN] OSD_BACKFILLFULL: 3 backfillfull osd(s)",
		"HEALTH_ERR 1 full osd(s)\n[ERR] OSD_FULL: 1 full osd(s)\n[WRN] POOL_FULL: 15 pool(s) full",
		// A muted check counts too, as in the runner's own check.
		"HEALTH_OK (muted: OSD_NEARFULL)\n(MUTED, STICKY) [WRN] OSD_NEARFULL: 1 nearfull osd(s)",
	} {
		out, code := run(health)
		if code != 3 || strings.Contains(out, "rados ") || !strings.Contains(out, "=== RADOS REFUSED ===") {
			t.Errorf("health %q: exit %d, output:\n%s", health, code, out)
		}
		refusal, refused := radosRefusal(out)
		if !refused || !strings.Contains(refusal, "FULL:") ||
			!(strings.Contains(refusal, "low on free space") || strings.Contains(refusal, "HEALTH_ERR")) {
			t.Errorf("refusal %q", refusal)
		}
	}
	// Other warnings don't stop the run.
	out, code := run("HEALTH_WARN 1 osds down\n[WRN] OSD_DOWN: 1 osds down")
	if code != 0 || !strings.Contains(out, "rados [bench]") || strings.Contains(out, "REFUSED") {
		t.Errorf("exit %d, output:\n%s", code, out)
	}
}

// Right before writing, the script checks every up and in OSD against Ceph's
// nearfull ratio (from ceph osd dump): one OSD can receive the whole write when
// placement is uneven (an OSD holds at most one copy of each object).
func TestRadosScriptRefusesWhenAnOSDHasNoRoomForTheWrite(t *testing.T) {
	cmd := radosCommand(RadosBenchRequest{PoolName: "bench-test", ObjectSize: "4M", Threads: 16, Tests: []string{"write"}}, false, 10<<30)
	if _, err := os.Stat(cmd[0]); err != nil {
		t.Skipf("%s not available", cmd[0])
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	env := stubTools(t)
	small := filepath.Join(t.TempDir(), "small.json")
	if err := os.WriteFile(small, []byte(smallOSD), 0o644); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Env = append(env, "STUB_OSD_DF="+small)
	out, err := c.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 || strings.Contains(string(out), "rados [bench]") {
		t.Fatalf("exit %v, output:\n%s", err, out)
	}
	refusal, _ := radosRefusal(string(out))
	if !strings.Contains(refusal, "writes up to 9216 MiB") || !strings.Contains(refusal, "osd.1: 66% used, 8440 MiB left before the nearfull ratio (75%)") ||
		strings.Contains(refusal, "osd.0") || strings.Contains(refusal, "osd.2") {
		t.Errorf("refusal %q", refusal)
	}

	run := func(extra ...string) (string, int) {
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Env = append(append([]string{}, env...), extra...)
		out, err := c.CombinedOutput()
		code := 0
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
		return string(out), code
	}

	// A warning ceph prints on stderr doesn't spoil the JSON.
	if out, code := run("STUB_CEPH_WARN=warning: some CLI notice"); code != 0 || !strings.Contains(out, "rados [bench]") {
		t.Errorf("stderr warning: exit %d, output:\n%s", code, out)
	}

	// Unreadable OSD usage: refused, with ceph's error.
	out2, _ := run("STUB_OSD_DF=/nonexistent")
	if refusal, refused := radosRefusal(out2); !refused || !strings.Contains(refusal, "Could not read the OSDs' usage") ||
		!strings.Contains(refusal, "/nonexistent") || strings.Contains(refusal, "{") {
		t.Errorf("unreadable: %q", refusal)
	}

	// No up and in OSD in the usage: refused, not passed.
	allDown := filepath.Join(t.TempDir(), "down.json")
	if err := os.WriteFile(allDown, []byte(`{"nearfull_ratio":0.75,"osds":[{"osd":0,"up":0,"in":0},{"osd":1,"up":0,"in":1}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out3, code := run("STUB_OSD_DUMP=" + allDown)
	if refusal, refused := radosRefusal(out3); !refused || code != 3 || !strings.Contains(refusal, "no up and in OSDs") {
		t.Errorf("no OSDs: exit %d, %q", code, refusal)
	}
}

// A rados command that hangs (writes blocked by a full pool or quota) is stopped by
// its time limit; the test fails with a message saying so.
func TestRadosScriptReportsATimedOutTest(t *testing.T) {
	cmd := radosCommand(RadosBenchRequest{PoolName: "bench-test", ObjectSize: "4M", Threads: 16, Tests: []string{"write", "seq"}}, false, 10<<30)
	if _, err := os.Stat(cmd[0]); err != nil {
		t.Skipf("%s not available", cmd[0])
	}
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Env = append(stubTools(t), "STUB_FAIL=write", "STUB_CODE=124")
	out, err := c.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 124 {
		t.Errorf("exit: %v", err)
	}
	if !strings.Contains(string(out), "did not finish within 150s") || !strings.Contains(string(out), "=== RADOS SEQ ===") {
		t.Errorf("output:\n%s", out)
	}
}

// rados bench starts one write per thread before it checks --max-objects, so it
// writes max(threads, max objects) objects: the command never has more threads than
// objects, and the write stays under the limit for every size and thread count the
// API allows.
func TestRadosWriteStaysUnderTheLimit(t *testing.T) {
	for _, c := range []struct {
		size  string
		limit int64
		want  int64
	}{
		{"4M", 10 << 30, 2304},
		{"64K", 1 << 30, 14745},
		{"64M", 1 << 30, 14},
		{"4M", 1, 1},
	} {
		if got := radosMaxObjects(c.size, c.limit); got != c.want {
			t.Errorf("%s in %d: %d objects, want %d", c.size, c.limit, got, c.want)
		}
	}
	for _, size := range []string{"4K", "64K", "4M", "16M", "64M"} {
		for _, threads := range []int{1, 16, 64, maxThreads} {
			for _, limit := range []int64{minRadosWrite, 10 << 30} {
				cmd := radosCommand(RadosBenchRequest{PoolName: "bench-test", ObjectSize: size, Threads: threads, Tests: []string{"write"}}, false, limit)
				t3, _ := strconv.ParseInt(cmd[5], 10, 64)
				objects, _ := strconv.ParseInt(cmd[9], 10, 64)
				written := max(t3, objects) * sizeBytes(radosSizeRe, size)
				if written > limit || cmd[10] != strconv.FormatInt(objects*sizeBytes(radosSizeRe, size), 10) {
					t.Errorf("%s × %d threads, limit %d: -t %s, %s objects, writes %d", size, threads, limit, cmd[5], cmd[9], written)
				}
			}
		}
	}
	// 256 threads of 64M with a 1Gi limit: 14 threads.
	if cmd := radosCommand(RadosBenchRequest{PoolName: "bench-test", ObjectSize: "64M", Threads: 256, Tests: []string{"write"}}, false, 1<<30); cmd[5] != "14" {
		t.Errorf("threads %s, want 14", cmd[5])
	}
}

func TestRadosProgressShowsThePhase(t *testing.T) {
	tests := []string{"write", "seq", "rand"}
	for _, c := range []struct{ logs, want string }{
		{"", "Starting the benchmark pod..."},
		{"=== RADOS CHECK ===\n", "Checking Ceph free space..."},
		{"=== RADOS CHECK ===\n=== RADOS WRITE ===\n  sec Cur ops\n    1  16  20", "Running write (1/3)..."},
		{"=== RADOS WRITE ===\n" + radosGoodOutput + "=== RADOS SEQ ===\n", "Running sequential read (2/3)..."},
		{"=== RADOS RAND ===\n" + radosGoodOutput + "=== RADOS CLEANUP ===\n", "Cleaning up benchmark objects..."},
	} {
		if got := radosProgress(c.logs, tests); got != c.want {
			t.Errorf("logs %q: %q, want %q", c.logs, got, c.want)
		}
	}
	if got := radosProgress("=== RADOS WRITE ===\n", []string{"write"}); got != "Running write (1/1)..." {
		t.Errorf("write only: %q", got)
	}
}

func TestParseRadosOutputFailsWhenATestFailed(t *testing.T) {
	ok := "=== RADOS WRITE ===\n" + radosGoodOutput
	results, err := parseRadosOutput(ok, []string{"write"})
	if err != nil || len(results) != 1 || results[0].ThroughputMBs != 164.39 || results[0].IOPS != 41 || results[0].AvgLatencyMs != 389 {
		t.Fatalf("err %v, results %+v", err, results)
	}

	failedSeq := ok + "=== RADOS SEQ ===\nhints = 1\nerror during benchmark: (2) No such file or directory\n"
	noIO := strings.Replace(radosGoodOutput, "164.39", "0", 1)
	noIO = strings.Replace(noIO, "Average IOPS:           41", "Average IOPS:           0", 1)
	for _, c := range []struct {
		name, output string
		tests        []string
		want         []string
	}{
		{"failed test", failedSeq, []string{"write", "seq"}, []string{"seq: rados bench failed", "error during benchmark: (2) No such file or directory"}},
		{"missing test", ok, []string{"write", "rand"}, []string{"rand: rados printed no output"}},
		{"no output at all", "", []string{"write"}, []string{"write: rados printed no output"}},
		{"no I/O", "=== RADOS RAND ===\n" + noIO, []string{"rand"}, []string{"rand: rados bench completed no I/O"}},
		// The seq section mentions "write"; it must not count as the write test.
		{"no write section", "=== RADOS SEQ ===\nMust write data before running a read benchmark!\n", []string{"write"}, []string{"write: rados printed no output"}},
	} {
		results, err := parseRadosOutput(c.output, c.tests)
		if err == nil || len(results) != len(c.tests) {
			t.Errorf("%s: err %v, results %+v", c.name, err, results)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: error %q does not contain %q", c.name, err, w)
			}
		}
	}
}

func TestFioCommandRunsTheSameBenchmarksAsBefore(t *testing.T) {
	req := FioBenchRequest{PvcSize: "10Gi", IODepth: 32, NumJobs: 4, Duration: 30, Workloads: []string{"rand-read", "seq-mixed", "custom"},
		CustomWorkload: &FioCustomWorkload{BS: "64k", Pattern: "sequential", Operation: "write", RWMixRead: 70, Duration: 120}}
	cmd := fioCommand(req)
	if cmd[2] != fioScript {
		t.Fatal("the script must be the fixed fioScript")
	}
	got := runCommand(t, cmd)
	fio := func(name, rw, bs, runtime string, extra ...string) string {
		// 2 GiB per job as before (10Gi PVC, 4 jobs); each workload removes its files.
		args := []string{"--name=" + name, "--ioengine=libaio", "--iodepth=32", "--rw=" + rw, "--bs=" + bs, "--direct=1", "--size=2147483648",
			"--unlink=1", "--numjobs=4", "--runtime=" + runtime, "--time_based", "--group_reporting", "--output-format=json",
			"--output=/tmp/fio-" + name + ".json", "--eta=always", "--eta-newline=5", "--directory=/data"}
		return bracket("fio", append(args, extra...)...)
	}
	want := []string{
		"=== FIO rand-read (1/3) ===",
		fio("rand-read", "randread", "4k", "30"),
		"=== FIO_RESULT rand-read ===",
		"=== FIO seq-mixed (2/3) ===",
		fio("seq-mixed", "rw", "128k", "30", "--rwmixread=50"),
		"=== FIO_RESULT seq-mixed ===",
		"=== FIO custom (3/3) ===",
		// rwmixread only applies to mixed workloads, as before.
		fio("custom", "write", "64k", "120"),
		"=== FIO_RESULT custom ===",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A failing fio still prints its result marker, and later workloads still run.
	got = runCommand(t, cmd, "STUB_FAIL=--name=rand-read")
	if len(got) != len(want) {
		t.Errorf("after a failed workload got:\n%s", strings.Join(got, "\n"))
	}
}

// The FIO Job used to succeed even when fio failed (the script ended with cat), so a
// failed run was reported as completed.
func TestFioScriptExitsWithFiosStatus(t *testing.T) {
	cmd := fioCommand(FioBenchRequest{PvcSize: "1Gi", IODepth: 1, NumJobs: 1, Duration: 1, Workloads: []string{"rand-write", "seq-read"}})
	run := func(env ...string) error {
		t.Helper()
		if _, err := os.Stat(cmd[0]); err != nil {
			t.Skipf("%s not available: %v", cmd[0], err)
		}
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Env = append(stubTools(t), env...)
		return c.Run()
	}
	if err := run(); err != nil {
		t.Errorf("all workloads passed, but the script failed: %v", err)
	}
	for _, failing := range []string{"--name=rand-write", "--name=seq-read"} {
		if err := run("STUB_FAIL=" + failing); err == nil {
			t.Errorf("fio failed (%s), but the script exited 0", failing)
		}
	}
	// The output still shows both workloads and their result markers.
	if got := runCommand(t, cmd, "STUB_FAIL=--name=rand-write"); len(got) != 6 {
		t.Errorf("got:\n%s", strings.Join(got, "\n"))
	}
}

// fio's test files were always 2G per job, so the UI's 1Gi and 5Gi PVCs (and 10Gi
// with the default 4 jobs and a second workload) ran out of space.
func TestFioFileSizeFitsThePVC(t *testing.T) {
	for _, c := range []struct {
		pvc  string
		jobs int
		want int64
	}{
		{"1Gi", 1, 819 << 20},
		{"1Gi", 16, 51 << 20},
		{"5Gi", 4, 1024 << 20},
		{"10Gi", 4, 2 << 30}, // as before
		{"100Gi", 1, 2 << 30},
		{"1Gi", 64, 12 << 20}, // too small: refused by validation
	} {
		if got := fioFileBytes(c.pvc, c.jobs); got != c.want {
			t.Errorf("%s with %d jobs: %d MiB, want %d MiB", c.pvc, c.jobs, got>>20, c.want>>20)
		}
	}
	// Every PVC size and job count the UI offers is accepted and fits in 80% of the PVC.
	for _, pvc := range []string{"1Gi", "5Gi", "10Gi", "50Gi", "100Gi"} {
		for _, jobs := range []int{1, 2, 4, 8, 16} {
			req := FioBenchRequest{PvcSize: pvc, NumJobs: jobs, Workloads: []string{"rand-read", "seq-write"}}
			if err := validateFioRequest(&req); err != nil {
				t.Errorf("%s with %d jobs: %v", pvc, jobs, err)
			}
			q := resource.MustParse(pvc)
			if total := fioFileBytes(pvc, jobs) * int64(jobs); total > q.Value()*8/10 || total < minFioFileBytes {
				t.Errorf("%s with %d jobs: %d MiB of files", pvc, jobs, total>>20)
			}
		}
	}
}

// fio's JSON from the failed end-to-end run (ENOSPC after 2 I/Os) was reported as a
// completed run with 125 IOPS.
func TestParseFioOutputFailsWhenFioFailed(t *testing.T) {
	section := func(name, json string, msgs ...string) string {
		out := "=== FIO " + name + " (1/1) ===\n"
		for _, m := range msgs {
			out += m + "\n"
		}
		return out + "=== FIO_RESULT " + name + " ===\n" + json + "\n"
	}
	noIO := strings.Replace(fioGoodJSON, `"total_ios":768000`, `"total_ios":0`, 1)

	for _, c := range []struct {
		name, wl, output string
		want             []string // in the error; none means success
	}{
		{"ok", "rand-read", section("rand-read", fioGoodJSON), nil},
		{"no space", "rand-write", section("rand-write", fioNoSpaceJSON,
			"fio: io_u error on file /data/rand-write.0.0: No space left on device: write offset=1589760000, buflen=4096"),
			[]string{"Random Write: fio error 28 (no space left on device)", "fio: io_u error on file /data/rand-write.0.0: No space left on device"}},
		{"no I/O", "rand-read", section("rand-read", noIO), []string{"Random Read: fio completed no I/O"}},
		{"no result file", "rand-read", section("rand-read", "", "fio: blocksize too large for data set"),
			[]string{"Random Read: fio wrote no result", "fio: blocksize too large for data set"}},
		{"no marker", "rand-read", "fio: command not found\n", []string{"fio wrote no result"}},
		{"bad JSON", "rand-read", section("rand-read", "{not json}"), []string{"not valid JSON"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			results, err := parseFioOutput(c.output, []string{c.wl}, nil)
			if len(results) != 1 {
				t.Fatalf("results: %+v", results)
			}
			if c.want == nil {
				if err != nil || results[0].IOPS != 25600 || results[0].ThroughputMBs != 100 || results[0].P99LatencyUs != 3000 {
					t.Errorf("err %v, result %+v", err, results[0])
				}
				return
			}
			if err == nil {
				t.Fatalf("no error; result %+v", results[0])
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

func TestCustomMixedWorkloadPassesRWMixRead(t *testing.T) {
	req := FioBenchRequest{IODepth: 1, NumJobs: 1, Duration: 30, Workloads: []string{"custom"},
		CustomWorkload: &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: "mixed", RWMixRead: 70}}
	got := runCommand(t, fioCommand(req))
	if len(got) != 3 || !strings.Contains(got[1], "[--rw=randrw]") || !strings.HasSuffix(got[1], "[--directory=/data] [--rwmixread=70]") {
		t.Errorf("got:\n%s", strings.Join(got, "\n"))
	}
}

// Even if validation were bypassed, request values reach the tools as literal
// arguments and are never run by the shell.
func TestJobCommandsNeverRunRequestValues(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "pwned")
	payload := "4M; touch " + canary + "; $(touch " + canary + ") `touch " + canary + "` && touch " + canary

	rados := radosCommand(RadosBenchRequest{PoolName: payload, ObjectSize: payload, Threads: 1, Tests: []string{"write", payload}}, true, 10<<30)
	got := strings.Join(runCommand(t, rados), "\n")
	if !strings.Contains(got, "[-p] ["+payload+"]") || !strings.Contains(got, "[-b] ["+payload+"]") {
		t.Errorf("rados did not get the payload as one argument:\n%s", got)
	}

	fio := fioCommand(FioBenchRequest{IODepth: 1, NumJobs: 1, Duration: 1, Workloads: []string{"custom"},
		CustomWorkload: &FioCustomWorkload{BS: payload, Pattern: "random", Operation: "mixed", RWMixRead: 50}})
	got = strings.Join(runCommand(t, fio), "\n")
	if !strings.Contains(got, "[--bs="+payload+"]") {
		t.Errorf("fio did not get the payload as one argument:\n%s", got)
	}

	if _, err := os.Stat(canary); err == nil {
		t.Fatal("a request value was executed by the shell")
	}
	for _, cmd := range [][]string{rados, fio} {
		if strings.Contains(cmd[2], "touch") {
			t.Fatal("a request value ended up in the script text")
		}
	}
}

func TestFioLabelUsesThisRunsCustomWorkload(t *testing.T) {
	a := &FioCustomWorkload{BS: "4k", Pattern: "random", Operation: "read"}
	b := &FioCustomWorkload{BS: "1M", Pattern: "sequential", Operation: "write"}
	if l := fioLabel("custom", a); l != "Custom (4k random read)" {
		t.Errorf("label a: %q", l)
	}
	if l := fioLabel("custom", b); l != "Custom (1M sequential write)" {
		t.Errorf("label b: %q", l)
	}
	if l := fioLabel("rand-read", b); l != "Random Read" {
		t.Errorf("preset label: %q", l)
	}
}

func TestBenchTimeoutIsGenerous(t *testing.T) {
	// Default RADOS run (3 × 30 s), all six FIO presets, and the longest custom workload:
	// always the run time plus at least half an hour.
	for _, c := range []struct{ runSeconds, tests int }{{90, 3}, {180, 6}, {3600, 1}} {
		run := time.Duration(c.runSeconds) * time.Second
		if d := benchTimeout(c.runSeconds, c.tests); d < run+30*time.Minute {
			t.Errorf("timeout %s for %s of tests is too short", d, run)
		}
	}
}

// rados prints small latencies in exponent form; the parser stopped at the "e" and
// stored 9.1977e-05 s as 9.1977 s. seq and rand print no stddev latency.
func TestParseRadosOutputReadsExponents(t *testing.T) {
	output := `=== RADOS SEQ ===
hints = 1
Total time run:       0.0978046
Total reads made:     100
Read size:            4194304
Object size:          4194304
Bandwidth (MB/sec):   4089.79
Average IOPS:         1022
Stddev IOPS:          0
Max IOPS:             1022
Min IOPS:             1022
Average Latency(s):   0.0150316
Max latency(s):       0.0276955
Min latency(s):       9.1977e-05
=== RADOS RAND ===
hints = 1
Total time run:       30.0012
Total reads made:     212345
Read size:            4096
Object size:          4096
Bandwidth (MB/sec):   27.65
Average IOPS:         7077
Stddev IOPS:          120.5
Max IOPS:             7301
Min IOPS:             6800
Average Latency(s):   0.00225721
Max latency(s):       0.0410228
Min latency(s):       8.4567E-05
`
	results, err := parseRadosOutput(output, []string{"seq", "rand"})
	if err != nil || len(results) != 2 {
		t.Fatalf("err %v, results %+v", err, results)
	}
	near := func(got, want float64) bool { return got > want*0.9999 && got < want*1.0001 }
	seq, rand := results[0], results[1]
	if !near(seq.MinLatencyMs, 0.091977) || !near(seq.MaxLatencyMs, 27.6955) || !near(seq.AvgLatencyMs, 15.0316) || !near(seq.ThroughputMBs, 4089.79) {
		t.Errorf("seq: %+v", seq)
	}
	if !near(rand.MinLatencyMs, 0.084567) || !near(rand.IOPS, 7077) {
		t.Errorf("rand: %+v", rand)
	}
	if seq.StddevLatencyMs != nil || rand.StddevLatencyMs != nil {
		t.Error("seq and rand print no stddev latency; it must be absent, not 0")
	}
	write, err := parseRadosOutput("=== RADOS WRITE ===\n"+radosGoodOutput, []string{"write"})
	if err != nil || write[0].StddevLatencyMs == nil || !near(*write[0].StddevLatencyMs, 50) {
		t.Errorf("write stddev: %v %+v", err, write)
	}
}
