package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// stubTools puts fake rados and fio on PATH. Each prints its arguments as
// "tool [arg] [arg] ...", so a test sees exactly what the real tool would receive.
// The stub exits 1 when one of its arguments equals $STUB_FAIL.
func stubTools(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	stub := `#!/bin/sh
printf '%s' "$(basename "$0")"
for a in "$@"; do printf ' [%s]' "$a"; done
printf '\n'
for a in "$@"; do [ -n "$STUB_FAIL" ] && [ "$a" = "$STUB_FAIL" ] && exit 1; done
exit 0
`
	for _, tool := range []string{"rados", "fio"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
}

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
	cmd := radosCommand(req)
	if cmd[2] != radosScript {
		t.Fatal("the script must be the fixed radosScript")
	}
	got := runCommand(t, cmd)
	// What the 0.1.x shell string ran, one tool invocation per line.
	want := []string{
		"=== RADOS WRITE ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "write", "--no-cleanup", "-t", "16", "-b", "4M"),
		"=== RADOS SEQ ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "seq", "-t", "16"),
		"=== RADOS RAND ===",
		bracket("rados", "bench", "-p", "bench-test", "30", "rand", "-t", "16"),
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

	rados := radosCommand(RadosBenchRequest{PoolName: payload, ObjectSize: payload, Threads: 1, Tests: []string{"write", payload}})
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
