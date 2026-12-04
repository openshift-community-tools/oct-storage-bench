package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Before a benchmark writes to Ceph, the runner checks Ceph's free space, so a
// benchmark can never fill an OSD. A full OSD stops writes to every pool on the
// cluster, and Rook then stops deleting pools too, so the benchmark's own pool
// can't be removed to free the space.
//
// There are two checks:
//
//  1. The pre-flight here, in the runner, before anything is created (also shown in
//     the UI before a run). It reads the Ceph mgr's Prometheus metrics (the mgr
//     "prometheus" module, which ODF always enables), so it needs no Ceph
//     credentials:
//     - ceph_health_status and ceph_health_detail: a run is refused while Ceph is
//     HEALTH_ERR (Rook neither creates nor deletes pools then) or any OSD or pool is
//     nearfull, backfillfull or full;
//     - ceph_osd_nearfull_ratio and ceph_osd_full_ratio: Ceph's thresholds. Only
//     Ceph 20 and later export them; before that the check assumes the default
//     margin between them, 10% of the raw capacity (ODF's and upstream's defaults
//     are 0.75 and 0.85), and says so in its verdict;
//     - ceph_pool_avail_raw: the raw bytes a pool's CRUSH rule can still take before
//     its fullest OSD reaches the full ratio (Ceph's "MAX AVAIL" times the
//     replication factor);
//     - ceph_cluster_total_bytes: the raw capacity of all OSDs;
//     - ceph_pool_metadata: the pool names and their replication.
//     The safe amount is what a pool can take before its fullest OSD reaches the
//     nearfull ratio instead of the full ratio:
//     safe raw bytes = avail_raw - (full_ratio - nearfull_ratio) × total raw bytes
//     safe bytes     = safe raw bytes / replication factor
//     This assumes data spreads over the OSDs by their size.
//  2. For RADOS, the bench pod's own check right before it writes (radosScript, with
//     the ceph CLI): no HEALTH_ERR, no nearfull/backfillfull/full check, and every
//     up and in OSD has room for the whole write before Ceph's nearfull ratio (from
//     "ceph osd dump"). An OSD holds at most one copy of each object, so it can
//     receive up to the whole write when placement is uneven. This check is exact
//     and current, and works on every Ceph version.
//
// The worst case a run can write:
//   - RADOS: rados bench writes as fast as the cluster allows for its whole run, so
//     threads × object size × duration doesn't bound it. The runner bounds it
//     instead: --max-objects caps the write test (with no more threads than objects,
//     because rados starts one write per thread before it checks the cap), and a
//     quota (max_bytes) on the temporary pool backs that up. Both come from the write
//     limit: RADOS_MAX_WRITE (default 10Gi), or less when less is safe.
//   - FIO: the PVC's size (fio writes up to 80% of it, and RBD keeps the written
//     blocks until the PVC is deleted).

// capacityVerdict is the result of the free-space check for one planned run.
type capacityVerdict struct {
	// CephBacked is false for a FIO run on storage that isn't Ceph; the runner has
	// no way to check that storage, so the run is allowed.
	CephBacked bool `json:"cephBacked"`
	OK         bool `json:"ok"`
	// Reason says why the run is refused (empty when OK).
	Reason string `json:"reason,omitempty"`
	// Note qualifies an OK verdict (for example, Ceph's ratios were assumed).
	Note string `json:"note,omitempty"`
	// Pool is the Ceph pool the run writes to.
	Pool string `json:"pool,omitempty"`
	// SafeBytes is how much the run may write before the fullest OSD would reach
	// the nearfull ratio.
	SafeBytes int64 `json:"safeBytes"`
	// WriteBytes is the most this run will write.
	WriteBytes int64 `json:"writeBytes"`
	// NearfullRatio and FullRatio are Ceph's, or 0 when Ceph doesn't report them.
	NearfullRatio float64 `json:"nearfullRatio,omitempty"`
	FullRatio     float64 `json:"fullRatio,omitempty"`
	// Health is Ceph's overall health (HEALTH_OK, HEALTH_WARN, HEALTH_ERR).
	Health string `json:"health,omitempty"`
}

// cephCapacity is what the check reads from the Ceph mgr's metrics.
type cephCapacity struct {
	Health string
	// RatiosKnown is false before Ceph 20, whose metrics have no ratios.
	RatiosKnown   bool
	NearfullRatio float64
	FullRatio     float64
	TotalBytes    float64
	// FullChecks are the active nearfull, backfillfull and full health checks.
	FullChecks []string
	Pools      map[string]cephPool // by pool name
}

type cephPool struct {
	// RawPerByte is the pool's replication factor: 3 for "replica:3", 1.5 for
	// erasure coding 2+1. Zero when the metrics don't say.
	RawPerByte float64
	AvailRaw   float64
}

// fullChecks are the Ceph health checks that refuse a run.
var fullChecks = []string{"OSD_FULL", "OSD_BACKFILLFULL", "OSD_NEARFULL", "POOL_FULL", "POOL_BACKFILLFULL", "POOL_NEARFULL"}

const (
	radosReplicas = 3
	// minRadosWrite is the smallest write limit that still gives a useful RADOS
	// result; with less safe space the run is refused.
	minRadosWrite = 1 << 30
	// defaultRatioMargin is full_ratio - nearfull_ratio with ODF's and upstream's
	// defaults (0.85 - 0.75), assumed when Ceph doesn't report its ratios.
	defaultRatioMargin = 0.10
)

// radosMaxWrite is the most a RADOS write test writes (env RADOS_MAX_WRITE).
var radosMaxWrite = func() int64 {
	q, err := resource.ParseQuantity(envOrDefault("RADOS_MAX_WRITE", "10Gi"))
	if err != nil || q.Value() < minRadosWrite {
		log.Printf("RADOS_MAX_WRITE must be a size of at least 1Gi; using 10Gi")
		return 10 << 30
	}
	return q.Value()
}()

// cephMetricsURL is the Ceph mgr's Prometheus endpoint for the Ceph cluster in
// namespace: env CEPH_METRICS_URL for the runner's own Ceph namespace, otherwise the
// rook-ceph-mgr Service in that namespace.
func cephMetricsURL(namespace string) string {
	if u := envOrDefault("CEPH_METRICS_URL", ""); u != "" && namespace == envOrDefault("CEPH_NAMESPACE", "openshift-storage") {
		return u
	}
	return "http://rook-ceph-mgr." + namespace + ".svc:9283/metrics"
}

var metricsClient = &http.Client{Timeout: 15 * time.Second}

// fetchCephCapacity reads the free space of the Ceph cluster in namespace from its
// mgr's metrics. Tests replace it.
var fetchCephCapacity = func(ctx context.Context, namespace string) (*cephCapacity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cephMetricsURL(namespace), nil)
	if err != nil {
		return nil, err
	}
	resp, err := metricsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return parseCephMetrics(io.LimitReader(resp.Body, 64<<20))
}

// parseCephMetrics reads the metrics the capacity check needs from the mgr's
// Prometheus text output.
func parseCephMetrics(r io.Reader) (*cephCapacity, error) {
	c := &cephCapacity{Pools: map[string]cephPool{}}
	names := map[string]string{} // pool id -> name
	rates := map[string]float64{}
	avail := map[string]float64{}
	var seen struct{ near, full, total, health bool }
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		name, labels, value, ok := parseMetricLine(line)
		if !ok {
			continue
		}
		switch name {
		case "ceph_health_status":
			seen.health = true
			c.Health = map[float64]string{0: "HEALTH_OK", 1: "HEALTH_WARN", 2: "HEALTH_ERR"}[value]
		case "ceph_osd_nearfull_ratio":
			c.NearfullRatio, seen.near = value, true
		case "ceph_osd_full_ratio":
			c.FullRatio, seen.full = value, true
		case "ceph_cluster_total_bytes":
			c.TotalBytes, seen.total = value, true
		case "ceph_health_detail":
			if value == 1 && slices.Contains(fullChecks, labels["name"]) {
				c.FullChecks = append(c.FullChecks, labels["name"])
			}
		case "ceph_pool_metadata":
			names[labels["pool_id"]] = labels["name"]
			rates[labels["pool_id"]] = rawPerByte(labels["description"])
		case "ceph_pool_avail_raw":
			avail[labels["pool_id"]] = value
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !seen.total || !seen.health || len(avail) == 0 {
		return nil, errors.New("the Ceph mgr metrics have no free-space figures (ceph_health_status, ceph_cluster_total_bytes, ceph_pool_avail_raw)")
	}
	c.RatiosKnown = seen.near && seen.full
	for id, a := range avail {
		if n, ok := names[id]; ok {
			c.Pools[n] = cephPool{RawPerByte: rates[id], AvailRaw: a}
		}
	}
	slices.Sort(c.FullChecks)
	return c, nil
}

// parseMetricLine splits `name{k="v",...} value` (the timestamp, if any, is ignored).
func parseMetricLine(line string) (name string, labels map[string]string, value float64, ok bool) {
	rest := line
	if i := strings.IndexAny(line, "{ "); i < 0 {
		return "", nil, 0, false
	} else {
		name, rest = line[:i], line[i:]
	}
	labels = map[string]string{}
	if strings.HasPrefix(rest, "{") {
		rest = rest[1:]
		for {
			rest = strings.TrimLeft(rest, ", ")
			if strings.HasPrefix(rest, "}") {
				rest = rest[1:]
				break
			}
			eq := strings.Index(rest, `="`)
			if eq < 0 {
				return "", nil, 0, false
			}
			key := rest[:eq]
			rest = rest[eq+2:]
			var b strings.Builder
			closed := false
			for i := 0; i < len(rest); i++ {
				switch ch := rest[i]; {
				case ch == '\\' && i+1 < len(rest):
					i++
					if rest[i] == 'n' {
						b.WriteByte('\n')
					} else {
						b.WriteByte(rest[i])
					}
				case ch == '"':
					rest, closed = rest[i+1:], true
				default:
					b.WriteByte(ch)
				}
				if closed {
					break
				}
			}
			if !closed {
				return "", nil, 0, false
			}
			labels[key] = b.String()
		}
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", nil, 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", nil, 0, false
	}
	return name, labels, v, true
}

// rawPerByte reads the replication factor from a pool's description: "replica:3"
// is 3, "ec:2+1" is 1.5. Zero when it can't tell.
func rawPerByte(desc string) float64 {
	if n, ok := strings.CutPrefix(desc, "replica:"); ok {
		if v, err := strconv.ParseFloat(n, 64); err == nil && v > 0 {
			return v
		}
	}
	if km, ok := strings.CutPrefix(desc, "ec:"); ok {
		k, m, found := strings.Cut(km, "+")
		kv, err1 := strconv.ParseFloat(k, 64)
		mv, err2 := strconv.ParseFloat(m, 64)
		if found && err1 == nil && err2 == nil && kv > 0 {
			return (kv + mv) / kv
		}
	}
	return 0
}

// margin is the raw bytes between the full and the nearfull ratio: Ceph's ratios,
// or defaultRatioMargin when Ceph doesn't report them. Never negative.
func (c *cephCapacity) margin() float64 {
	ratio := defaultRatioMargin
	if c.RatiosKnown {
		ratio = max(0, c.FullRatio-c.NearfullRatio)
	}
	return ratio * c.TotalBytes
}

// safeBytes is how many bytes a pool with the given replication factor can take
// before its fullest OSD reaches the nearfull ratio, from avail_raw (the raw bytes
// the pool's rule can take before its fullest OSD reaches the full ratio).
func (c *cephCapacity) safeBytes(availRaw, rate float64) int64 {
	if rate <= 0 {
		rate = radosReplicas
	}
	safe := (availRaw - c.margin()) / rate
	if safe <= 0 || math.IsNaN(safe) {
		return 0
	}
	return int64(safe)
}

// minAvailRaw is the smallest avail_raw of all pools: the RADOS test pool doesn't
// exist yet, so the check assumes it gets the tightest rule of any pool.
func (c *cephCapacity) minAvailRaw() float64 {
	first := true
	var m float64
	for _, p := range c.Pools {
		if first || p.AvailRaw < m {
			m, first = p.AvailRaw, false
		}
	}
	return m
}

// nearfull is the nearfull ratio for messages: "75%", or a description when Ceph
// doesn't report it.
func (c *cephCapacity) nearfull() string {
	if !c.RatiosKnown {
		return "Ceph's nearfull ratio"
	}
	return "the nearfull ratio (" + pct(c.NearfullRatio) + ")"
}

// refuseUnhealthy is the verdict while Ceph is HEALTH_ERR or reports nearfull,
// backfillfull or full OSDs or pools.
func (c *cephCapacity) refuseUnhealthy(v capacityVerdict) (capacityVerdict, bool) {
	switch {
	case len(c.FullChecks) > 0:
		v.Reason = fmt.Sprintf("Ceph is low on free space (%s; health %s). A benchmark could fill an OSD, and a full OSD stops writes to every pool on the cluster. Free up space or add capacity first.",
			strings.Join(c.FullChecks, ", "), c.Health)
	case c.Health == "HEALTH_ERR":
		v.Reason = "Ceph is HEALTH_ERR. Rook neither creates nor deletes pools then, and a benchmark adds load to a cluster that is already in trouble. Fix the cluster's health first."
	default:
		return v, false
	}
	v.OK = false
	return v, true
}

func (c *cephCapacity) verdict() capacityVerdict {
	v := capacityVerdict{CephBacked: true, Health: c.Health}
	if c.RatiosKnown {
		v.NearfullRatio, v.FullRatio = c.NearfullRatio, c.FullRatio
	} else {
		v.Note = "This Ceph version doesn't report its nearfull and full ratios, so the check assumed the default margin between them (10% of the raw capacity)."
	}
	return v
}

// radosVerdict checks Ceph's health and free space for a RADOS run on poolName. The
// pool name itself is checked separately (poolStatusOf): before a run, only once the
// runner may read the CephBlockPools. WriteBytes is the write limit: the most the
// write test writes (radosMaxWrite, or the safe amount when that is smaller).
func radosVerdict(c *cephCapacity, poolName string) capacityVerdict {
	v := c.verdict()
	v.Pool = poolName
	v.SafeBytes = c.safeBytes(c.minAvailRaw(), radosReplicas)
	v.WriteBytes = min(radosMaxWrite, v.SafeBytes)
	if refused, ok := c.refuseUnhealthy(v); ok {
		return refused
	}
	if v.WriteBytes < minRadosWrite {
		v.Reason = fmt.Sprintf("Ceph can take only %s more before its fullest OSD reaches %s; a RADOS benchmark needs at least %s. Free up space or add capacity first.",
			humanBytes(v.SafeBytes), c.nearfull(), humanBytes(minRadosWrite))
		return v
	}
	v.OK = true
	return v
}

// cephPoolsOf are the Ceph pools a StorageClass writes to (the RBD pool and its data
// pool, or the CephFS data pool), and whether it is Ceph RBD or CephFS at all.
func cephPoolsOf(sc *storagev1.StorageClass) (pools []string, ceph bool) {
	switch {
	case strings.HasSuffix(sc.Provisioner, "rbd.csi.ceph.com"):
		for _, k := range []string{"pool", "dataPool"} {
			if p := sc.Parameters[k]; p != "" {
				pools = append(pools, p)
			}
		}
		return pools, true
	case strings.HasSuffix(sc.Provisioner, "cephfs.csi.ceph.com"):
		if p := sc.Parameters["pool"]; p != "" {
			return []string{p}, true
		}
		if fs := sc.Parameters["fsName"]; fs != "" {
			return []string{fs + "-data0"}, true
		}
		return nil, true
	}
	return nil, false
}

// cephNamespaceOf is the namespace of the Ceph cluster a Ceph StorageClass uses: its
// clusterID (the Rook cluster's namespace in ODF), or the runner's Ceph namespace.
func cephNamespaceOf(sc *storagev1.StorageClass) string {
	if id := sc.Parameters["clusterID"]; id != "" {
		return id
	}
	return envOrDefault("CEPH_NAMESPACE", "openshift-storage")
}

// fioVerdict checks a FIO run of pvcBytes on the Ceph StorageClass sc, with the
// metrics c of the Ceph cluster in namespace ns.
func fioVerdict(sc *storagev1.StorageClass, ns string, pvcBytes int64, c *cephCapacity) capacityVerdict {
	pools, _ := cephPoolsOf(sc)
	v := c.verdict()
	v.Pool, v.WriteBytes = strings.Join(pools, ","), pvcBytes
	if refused, ok := c.refuseUnhealthy(v); ok {
		return refused
	}
	if len(pools) == 0 {
		v.Reason = fmt.Sprintf("Could not tell which Ceph pool StorageClass %s uses, so its free space can't be checked.", sc.Name)
		return v
	}
	v.SafeBytes = math.MaxInt64
	for _, name := range pools {
		p, found := c.Pools[name]
		if !found {
			v.SafeBytes = 0
			v.Reason = fmt.Sprintf("StorageClass %s uses Ceph pool %s, which the Ceph metrics in namespace %s don't list, so its free space can't be checked.",
				sc.Name, name, ns)
			return v
		}
		v.SafeBytes = min(v.SafeBytes, c.safeBytes(p.AvailRaw, p.RawPerByte))
	}
	if pvcBytes > v.SafeBytes {
		v.Reason = fmt.Sprintf("This run can write up to its PVC size (%s), but Ceph pool %s can take only %s more before its fullest OSD reaches %s. Use a smaller PVC, or free up space first.",
			humanBytes(pvcBytes), v.Pool, humanBytes(v.SafeBytes), c.nearfull())
		return v
	}
	v.OK = true
	return v
}

func cannotCheck(namespace string, err error) string {
	return fmt.Sprintf("Could not check Ceph's free space, so the benchmark did not start: reading the Ceph mgr metrics at %s failed: %v", cephMetricsURL(namespace), err)
}

// noODF is the answer for RADOS on a cluster without ODF.
const noODF = "ODF is not detected on this cluster; RADOS needs ODF."

// radosUnavailable is the verdict for a RADOS run when there is no Ceph cluster in the
// Ceph namespace (as GET /api/v1/odf-status tells), and whether that is so. Not Ceph
// backed: there is no Ceph to check.
func radosUnavailable(ctx context.Context) (capacityVerdict, bool) {
	clientset, dynClient, err := kubeClients()
	if err != nil || odfStatus(ctx, clientset, dynClient, envOrDefault("CEPH_NAMESPACE", "openshift-storage")).Available {
		return capacityVerdict{}, false
	}
	return capacityVerdict{Reason: noODF}, true
}

// checkRadosCapacity is the check the page shows before a RADOS run on poolName: ODF,
// Ceph's free space, then the pool name as far as the runner can tell now. A run
// checks the name again after the access check (handleStartRadosBench), so only a
// foreign CephBlockPool refuses here; a pool that may be the previous run's, or one
// whose CephBlockPool the runner can't read yet, gets a note.
func checkRadosCapacity(ctx context.Context, poolName string) capacityVerdict {
	if v, unavailable := radosUnavailable(ctx); unavailable {
		return v
	}
	v, c := checkRadosFreeSpace(ctx, poolName)
	if !v.OK {
		return v
	}
	note := ""
	switch status, err := poolStatusOf(ctx, c, poolName); status {
	case poolForeign:
		v.OK, v.Reason = false, foreignPool(poolName)
	case poolLingering:
		note = fmt.Sprintf("Ceph still lists a pool named %s, but there is no CephBlockPool of that name: most likely a test pool that was just deleted (Ceph's figures lag a little). The run waits up to %s for it to go.",
			poolName, poolUnlistWait)
	case poolUnknown:
		note = fmt.Sprintf("Ceph lists a pool named %s, and Storage Bench can't tell yet whether it is one of its kept test pools (%v). The run checks that again, with access to the Ceph namespace, before it creates anything.",
			poolName, err)
	}
	if note != "" {
		v.Note = strings.TrimSpace(v.Note + " " + note)
	}
	return v
}

// checkRadosFreeSpace is Ceph's health and free space for a RADOS run on poolName, and
// the Ceph metrics it read (nil when refused before reading them).
func checkRadosFreeSpace(ctx context.Context, poolName string) (capacityVerdict, *cephCapacity) {
	if err := checkRadosPoolName(poolName); err != nil {
		return capacityVerdict{CephBacked: true, Pool: poolName, Reason: err.Error()}, nil
	}
	cephNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")
	c, err := fetchCephCapacity(ctx, cephNS)
	if err != nil {
		return capacityVerdict{CephBacked: true, Pool: poolName, Reason: cannotCheck(cephNS, err)}, nil
	}
	return radosVerdict(c, poolName), c
}

// checkFioCapacity is the pre-flight check for a FIO run. Only Ceph StorageClasses
// are checked; for others the verdict is OK with CephBacked false.
func checkFioCapacity(ctx context.Context, storageClass, pvcSize string) capacityVerdict {
	q, err := resource.ParseQuantity(pvcSize)
	if err != nil {
		return capacityVerdict{Reason: "pvcSize must be a size like 10Gi"}
	}
	sc, err := findStorageClass(ctx, storageClass)
	if err != nil {
		return capacityVerdict{Reason: fmt.Sprintf("Could not read the StorageClasses: %v", err)}
	}
	if sc == nil {
		return capacityVerdict{OK: true, WriteBytes: q.Value()}
	}
	if _, ceph := cephPoolsOf(sc); !ceph {
		return capacityVerdict{OK: true, WriteBytes: q.Value()}
	}
	ns := cephNamespaceOf(sc)
	c, err := fetchCephCapacity(ctx, ns)
	if cephNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage"); err != nil && ns != cephNS && noSuchHost(err) {
		// No rook-ceph-mgr Service in the clusterID's namespace (clusterID isn't
		// always a namespace): use the runner's Ceph cluster. The pools must still be
		// in its metrics, so the wrong cluster's figures are never used.
		ns = cephNS
		c, err = fetchCephCapacity(ctx, ns)
	}
	if err != nil {
		return capacityVerdict{CephBacked: true, WriteBytes: q.Value(), Reason: cannotCheck(ns, err)}
	}
	return fioVerdict(sc, ns, q.Value(), c)
}

// noSuchHost reports whether err is a DNS "no such host": the metrics Service
// doesn't exist.
func noSuchHost(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// findStorageClass returns the named StorageClass, or the default one for "", or
// nil when there is none.
func findStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	clientset, _, err := kubeClients()
	if err != nil {
		return nil, err
	}
	list, err := clientset.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		sc := &list.Items[i]
		if (name != "" && sc.Name == name) ||
			(name == "" && sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true") {
			return sc, nil
		}
	}
	return nil, nil
}

// handleCapacity is GET /api/v1/capacity?type=rados&poolName=NAME or
// ?type=fio&storageClass=NAME&pvcSize=10Gi: the pre-flight check, so the UI can show
// the free space and why a run would be refused before it is started.
func handleCapacity(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	q := r.URL.Query()
	switch q.Get("type") {
	case "rados":
		pool := q.Get("poolName")
		if pool == "" {
			pool = "bench-test"
		}
		writeJSON(w, http.StatusOK, checkRadosCapacity(ctx, pool))
	case "fio":
		size := q.Get("pvcSize")
		if size == "" {
			size = "10Gi"
		}
		writeJSON(w, http.StatusOK, checkFioCapacity(ctx, q.Get("storageClass"), size))
	default:
		writeError(w, http.StatusBadRequest, "type must be rados or fio")
	}
}

func humanBytes(b int64) string {
	const gi = 1 << 30
	if b >= 1<<40 {
		return fmt.Sprintf("%.1f TiB", float64(b)/(1<<40))
	}
	if b >= gi {
		return fmt.Sprintf("%.1f GiB", float64(b)/gi)
	}
	return fmt.Sprintf("%d MiB", b>>20)
}

func pct(ratio float64) string {
	return fmt.Sprintf("%.0f%%", ratio*100)
}
