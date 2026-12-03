package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/validate"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Limits for benchmark requests. They are well above what the UI offers, and every
// value is also passed to the benchmark Job as a separate argument, never as shell
// text (see jobs.go).
const (
	minBlockBytes     = 512
	maxBlockBytes     = 64 << 20
	maxThreads        = 256
	maxIODepth        = 1024
	maxNumJobs        = 64
	maxDurationSec    = 3600
	maxDescription    = 1024
	maxPvcSizeDisplay = "100Ti"
	// minRadosObjectBytes is the smallest RADOS object size (the UI's smallest).
	minRadosObjectBytes = 4096
	// radosPoolPrefix starts every RADOS test pool name, so a test pool can never
	// be one of the cluster's own pools.
	radosPoolPrefix = "bench-"
)

var (
	// rados accepts a byte count with an optional K or M suffix (upper case only).
	radosSizeRe = regexp.MustCompile(`^([1-9][0-9]{0,8})([KM]?)$`)
	// fio accepts k/K and m/M (powers of 1024 by default).
	fioSizeRe  = regexp.MustCompile(`^([1-9][0-9]{0,8})([kKmM]?)$`)
	maxPvcSize = resource.MustParse(maxPvcSizeDisplay)

	// radosTestOrder is the order rados runs its tests in: seq and rand read the
	// objects that write leaves (--no-cleanup) in the same run.
	radosTestOrder = []string{"write", "seq", "rand"}
	// customRW maps a custom workload's access pattern and operation to fio's --rw.
	customRW = map[string]map[string]string{
		"random":     {"read": "randread", "write": "randwrite", "mixed": "randrw"},
		"sequential": {"read": "read", "write": "write", "mixed": "rw"},
	}
)

// sizeOK reports whether s matches re and lies between minBlockBytes and maxBlockBytes.
func sizeOK(re *regexp.Regexp, s string) bool {
	n := sizeBytes(re, s)
	return n >= minBlockBytes && n <= maxBlockBytes
}

// sizeBytes is the byte count of s (a number with an optional K or M suffix), or 0
// when s doesn't match re.
func sizeBytes(re *regexp.Regexp, s string) int64 {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0
	}
	switch strings.ToUpper(m[2]) {
	case "K":
		n <<= 10
	case "M":
		n <<= 20
	}
	return n
}

func inRange(field string, v, lo, hi int) error {
	if v < lo || v > hi {
		return fmt.Errorf("%s must be between %d and %d", field, lo, hi)
	}
	return nil
}

func checkDescription(s string) error {
	if utf8.RuneCountInString(s) > maxDescription {
		return fmt.Errorf("description must be at most %d characters", maxDescription)
	}
	return nil
}

// validateRadosRequest fills in defaults for omitted fields and rejects anything else
// that isn't a plain, expected value.
// checkRadosPoolName checks a RADOS test pool name: a Kubernetes name that starts
// with radosPoolPrefix.
func checkRadosPoolName(name string) error {
	if validate.DNS1123Subdomain(name) != nil || !strings.HasPrefix(name, radosPoolPrefix) {
		return errors.New("poolName must start with " + radosPoolPrefix + " and be a Kubernetes name: lowercase letters, digits, '-' and '.', ending with a letter or digit")
	}
	return nil
}

func validateRadosRequest(req *RadosBenchRequest) error {
	if req.PoolName == "" {
		req.PoolName = "bench-test"
	}
	if req.ObjectSize == "" {
		req.ObjectSize = "4M"
	}
	if req.Threads == 0 {
		req.Threads = 16
	}

	if len(req.Tests) == 0 {
		return errors.New("no tests specified")
	}
	if len(req.Tests) > len(radosTestOrder) {
		return fmt.Errorf("at most %d tests", len(radosTestOrder))
	}
	want := map[string]bool{}
	for _, t := range req.Tests {
		if !slices.Contains(radosTestOrder, t) {
			return errors.New("tests must be write, seq or rand")
		}
		want[t] = true
	}
	if !want["write"] {
		return errors.New("tests seq and rand read the objects the write test leaves: include write")
	}
	// Each test once, in the order they can run.
	req.Tests = slices.DeleteFunc(slices.Clone(radosTestOrder), func(t string) bool { return !want[t] })
	if err := checkRadosPoolName(req.PoolName); err != nil {
		return err
	}
	// Smaller objects take more raw space per byte than the write limit assumes.
	if !sizeOK(radosSizeRe, req.ObjectSize) || sizeBytes(radosSizeRe, req.ObjectSize) < minRadosObjectBytes {
		return errors.New("objectSize must be a size like 4M, 64K or 4096, between 4K and 64M")
	}
	if err := inRange("threads", req.Threads, 1, maxThreads); err != nil {
		return err
	}
	return checkDescription(req.Description)
}

// validateFioRequest fills in defaults for omitted fields and rejects anything else
// that isn't a plain, expected value. The PVC size is checked here so a typo is a 400,
// not a panic in the benchmark goroutine.
func validateFioRequest(req *FioBenchRequest) error {
	if req.IODepth == 0 {
		req.IODepth = 32
	}
	if req.NumJobs == 0 {
		req.NumJobs = 4
	}
	if req.Duration == 0 {
		req.Duration = defaultFioDuration
	}
	if req.PvcSize == "" {
		req.PvcSize = "10Gi"
	}

	if len(req.Workloads) == 0 {
		return errors.New("no workloads specified")
	}
	if len(req.Workloads) > len(workloadConfigs)+1 {
		return fmt.Errorf("at most %d workloads", len(workloadConfigs)+1)
	}
	for _, wl := range req.Workloads {
		if wl == "custom" {
			if req.CustomWorkload == nil {
				return errors.New("workload custom needs customWorkload")
			}
			continue
		}
		if _, ok := workloadConfigs[wl]; !ok {
			return errors.New("unknown workload: use rand-read, rand-write, rand-mixed, seq-read, seq-write, seq-mixed or custom")
		}
	}
	if req.StorageClass != "" && validate.DNS1123Subdomain(req.StorageClass) != nil {
		return errors.New("storageClass must be a StorageClass name")
	}
	q, err := resource.ParseQuantity(req.PvcSize)
	if err != nil || q.Sign() <= 0 || q.Cmp(maxPvcSize) > 0 {
		return fmt.Errorf("pvcSize must be a size like 10Gi, at most %s", maxPvcSizeDisplay)
	}
	if err := inRange("ioDepth", req.IODepth, 1, maxIODepth); err != nil {
		return err
	}
	if err := inRange("numJobs", req.NumJobs, 1, maxNumJobs); err != nil {
		return err
	}
	if fioFileBytes(req.PvcSize, req.NumJobs) < minFioFileBytes {
		jobs := "jobs"
		if req.NumJobs == 1 {
			jobs = "job"
		}
		return fmt.Errorf("pvcSize %s is too small for %d %s: each job needs a test file of at least %dMi in 80%% of the PVC; use a larger PVC or fewer jobs",
			req.PvcSize, req.NumJobs, jobs, minFioFileBytes>>20)
	}
	if err := inRange("duration", req.Duration, 1, maxDurationSec); err != nil {
		return err
	}
	if cw := req.CustomWorkload; cw != nil {
		if !sizeOK(fioSizeRe, cw.BS) {
			return errors.New("customWorkload.bs must be a block size like 4k, 64k or 1M, between 512 bytes and 64M")
		}
		if fileBytes := fioFileBytes(req.PvcSize, req.NumJobs); sizeBytes(fioSizeRe, cw.BS) > fileBytes {
			return fmt.Errorf("customWorkload.bs %s is larger than each job's %dMi test file; use a larger PVC, fewer jobs or a smaller block size",
				cw.BS, fileBytes>>20)
		}
		if customRW[cw.Pattern] == nil {
			return errors.New("customWorkload.pattern must be random or sequential")
		}
		if customRW[cw.Pattern][cw.Operation] == "" {
			return errors.New("customWorkload.operation must be read, write or mixed")
		}
		if err := inRange("customWorkload.rwmixread", cw.RWMixRead, 0, 100); err != nil {
			return err
		}
		if cw.Duration != 0 {
			if err := inRange("customWorkload.duration", cw.Duration, 1, maxDurationSec); err != nil {
				return err
			}
		}
	}
	return checkDescription(req.Description)
}
