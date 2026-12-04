package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// StorageClassResponse is the JSON response for a StorageClass.
type StorageClassResponse struct {
	Name        string `json:"name"`
	Provisioner string `json:"provisioner"`
	IsDefault   bool   `json:"isDefault"`
}

var cephBlockPoolGVR = schema.GroupVersionResource{
	Group:    "ceph.rook.io",
	Version:  "v1",
	Resource: "cephblockpools",
}

var storageClusterGVR = schema.GroupVersionResource{
	Group:    "ocs.openshift.io",
	Version:  "v1",
	Resource: "storageclusters",
}

// odfStatusResponse is the answer of GET /api/v1/odf-status.
type odfStatusResponse struct {
	// Available says there is a Ceph cluster for RADOS in the Ceph namespace.
	Available bool   `json:"available"`
	Message   string `json:"message"`
	// AccessGranted is false while the runner has no access to the Ceph namespace yet:
	// the first RADOS run grants it (access.go), and Message says so.
	AccessGranted bool `json:"accessGranted"`
}

// handleOdfStatus checks whether ODF/Ceph is available on the cluster.
func handleOdfStatus(w http.ResponseWriter, r *http.Request) {
	clientset, dynClient, err := kubeClients()
	if err != nil {
		writeJSON(w, http.StatusOK, odfStatusResponse{Message: "Cannot connect to cluster API."})
		return
	}
	writeJSON(w, http.StatusOK, odfStatus(r.Context(), clientset, dynClient, envOrDefault("CEPH_NAMESPACE", "openshift-storage")))
}

// odfStatus looks for a Ceph cluster in cephNS: the rook-ceph-mon secret, or a
// StorageCluster. Both need the runner's RADOS access there, which the first RADOS run
// grants. Before that (or when there is no such namespace: no ODF) the API server
// refuses both reads, and a Ceph StorageClass of that cluster tells instead.
func odfStatus(ctx context.Context, clientset kubernetes.Interface, dynClient dynamic.Interface, cephNS string) odfStatusResponse {
	found := odfStatusResponse{Available: true, AccessGranted: true}
	_, err := clientset.CoreV1().Secrets(cephNS).Get(ctx, "rook-ceph-mon", metav1.GetOptions{})
	if err == nil {
		return found
	}
	if !apierrors.IsForbidden(err) {
		list, listErr := dynClient.Resource(storageClusterGVR).Namespace(cephNS).List(ctx, metav1.ListOptions{Limit: 1})
		if listErr == nil && len(list.Items) > 0 {
			return found
		}
	} else if hasCephStorageClass(ctx, clientset, cephNS) {
		return odfStatusResponse{Available: true, Message: fmt.Sprintf("Storage Bench has no access to namespace %s yet. "+
			"The first RADOS run grants it with the permissions of the user who starts it, so a cluster admin must start it. "+
			"Or a cluster admin runs: %s", cephNS, grantCommand(cephNS))}
	}
	return odfStatusResponse{
		AccessGranted: !apierrors.IsForbidden(err),
		Message:       "ODF (OpenShift Data Foundation) is not detected on this cluster. RADOS benchmarks require an ODF/Ceph cluster.",
	}
}

// hasCephStorageClass reports whether a Ceph RBD or CephFS StorageClass uses the Ceph
// cluster in cephNS: its clusterID is that namespace (as ODF sets it), or its
// provisioner is that cluster's CSI driver ("openshift-storage.rbd.csi.ceph.com"; the
// clusterID can be a hash).
func hasCephStorageClass(ctx context.Context, clientset kubernetes.Interface, cephNS string) bool {
	list, err := clientset.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false
	}
	for i := range list.Items {
		sc := &list.Items[i]
		if _, ceph := cephPoolsOf(sc); ceph && (sc.Parameters["clusterID"] == cephNS || strings.HasPrefix(sc.Provisioner, cephNS+".")) {
			return true
		}
	}
	return false
}

// radosPoolPGs is the PG count of the temporary test pool (env RADOS_POOL_PGS). The
// autoscaler would start a new, empty pool at 1 PG, which puts the whole benchmark on
// three OSDs: the result shows three OSDs, not the cluster, and the write piles up on
// them. The autoscaler is turned off for the test pool so it keeps this count while
// the benchmark runs.
var radosPoolPGs = func() string {
	v := envOrDefault("RADOS_POOL_PGS", "32")
	if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 1024 {
		log.Printf("RADOS_POOL_PGS must be a number from 1 to 1024; using 32")
		return "32"
	}
	return v
}()

// createTestPool creates the CephBlockPool CR for benchmarking: 3 replicas, failure
// domain host, radosPoolPGs PGs, and a quota (max_bytes) of quotaBytes, so the
// benchmark can't write more than the free-space check allowed even if rados ignored
// its object limit.
func createTestPool(poolName string, quotaBytes int64) error {
	ctx := context.Background()
	_, dynClient, err := kubeClients()
	if err != nil {
		return err
	}

	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")

	poolObj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "ceph.rook.io/v1",
			"kind":       "CephBlockPool",
			"metadata": map[string]interface{}{
				"name":      poolName,
				"namespace": storageNS,
				"labels": map[string]interface{}{
					"app.kubernetes.io/part-of": "oct-storage-bench",
					"oct-storage-bench/managed": "true",
				},
			},
			"spec": map[string]interface{}{
				"failureDomain": "host",
				"replicated": map[string]interface{}{
					"size": int64(3),
				},
				// Rook runs "ceph osd pool set <pool> <name> <value>" for each.
				"parameters": map[string]interface{}{
					"pg_autoscale_mode": "off",
					"pg_num":            radosPoolPGs,
				},
				"quotas": map[string]interface{}{
					"maxSize": resource.NewQuantity(quotaBytes, resource.BinarySI).String(),
				},
			},
		},
	}

	_, err = dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Create(ctx, poolObj, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create pool: %v", err)
	}

	log.Printf("created test pool %s/%s (%s PGs, quota %s)", storageNS, poolName, radosPoolPGs, humanBytes(quotaBytes))
	return nil
}

// poolBeingDeleted reports whether the CephBlockPool exists and is being deleted. A
// run must not reuse such a pool: Rook may be unable to finish the delete (it doesn't
// delete pools while Ceph is HEALTH_ERR), and the pool goes away under the benchmark
// when it can.
func poolBeingDeleted(poolName string) bool {
	_, dynClient, err := kubeClients()
	if err != nil {
		return false
	}
	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")
	pool, err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Get(context.Background(), poolName, metav1.GetOptions{})
	return err == nil && pool.GetDeletionTimestamp() != nil
}

// poolStatus is what the runner knows about a Ceph pool of the run's name.
type poolStatus int

const (
	// poolAbsent: Ceph's metrics list no pool of that name.
	poolAbsent poolStatus = iota
	// poolOurs: a CephBlockPool with the Storage Bench managed label (a kept test
	// pool), which a run reuses.
	poolOurs
	// poolForeign: a CephBlockPool of that name without the managed label: not ours.
	// Rook would adopt it and set the test pool's PG count and quota on it.
	poolForeign
	// poolLingering: Ceph lists the pool but there is no CephBlockPool of that name.
	// Most likely the pool of a run that just ended: the mgr metrics list a pool for a
	// while after Rook deleted it. A run waits for it to go (waitPoolUnlisted).
	poolLingering
	// poolUnknown: Ceph lists the pool and its CephBlockPool can't be read (before the
	// first RADOS run grants access, or an API error).
	poolUnknown
)

// poolStatusOf tells what a pool of this name is, from the Ceph metrics c and its
// CephBlockPool. The error says why the CephBlockPool couldn't be read (poolUnknown).
func poolStatusOf(ctx context.Context, c *cephCapacity, poolName string) (poolStatus, error) {
	if _, listed := c.Pools[poolName]; !listed {
		return poolAbsent, nil
	}
	_, dynClient, err := kubeClients()
	if err != nil {
		return poolUnknown, err
	}
	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")
	pool, err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Get(ctx, poolName, metav1.GetOptions{})
	switch {
	case err == nil && pool.GetLabels()["oct-storage-bench/managed"] == "true":
		return poolOurs, nil
	case err == nil:
		return poolForeign, nil
	case apierrors.IsNotFound(err):
		return poolLingering, nil
	}
	return poolUnknown, err
}

// poolUnlistWait is how long a run waits for Ceph to stop listing a pool of its name
// that has no CephBlockPool (poolLingering).
var poolUnlistWait = time.Minute

// waitPoolUnlisted waits until Ceph's metrics no longer list poolName. After
// poolUnlistWait the pool is still there although no CephBlockPool has that name, so
// it isn't a Storage Bench test pool: the error says so.
func waitPoolUnlisted(ctx context.Context, poolName string) error {
	cephNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")
	deadline := time.Now().Add(poolUnlistWait)
	for {
		c, err := fetchCephCapacity(ctx, cephNS)
		if err == nil {
			if _, listed := c.Pools[poolName]; !listed {
				log.Printf("Ceph no longer lists pool %s", poolName)
				return nil
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return errors.New(cannotCheck(cephNS, err))
			}
			return fmt.Errorf("A Ceph pool named %s is still there after %s, and there is no CephBlockPool of that name, so it isn't a Storage Bench test pool (or Ceph is still removing it). Use another test pool name.",
				poolName, poolUnlistWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// foreignPool and unknownPool are the refusals for a run whose pool name is taken.
func foreignPool(poolName string) string {
	return fmt.Sprintf("A Ceph pool named %s already exists, and it isn't a Storage Bench test pool (its CephBlockPool has no Storage Bench label). Use another test pool name.", poolName)
}

func unknownPool(poolName string, err error) string {
	return fmt.Sprintf("A Ceph pool named %s already exists, and Storage Bench can't tell whether it is one of its test pools: reading its CephBlockPool failed (%v). Use another test pool name.", poolName, err)
}

// waitForPoolReady polls the CephBlockPool until its phase is Ready. After 5 minutes
// it returns an error: the pool may not have its PG count and quota yet (Rook doesn't
// create pools while Ceph is HEALTH_ERR), so the benchmark must not write to it.
func waitForPoolReady(ctx context.Context, poolName string, job *benchmarkJob) error {
	_, dynClient, err := kubeClients()
	if err != nil {
		return err
	}

	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")

	for i := 0; i < 60; i++ {
		select {
		case <-ctx.Done():
			return fmt.Errorf("cancelled")
		case <-time.After(pollInterval):
		}

		pool, err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Get(ctx, poolName, metav1.GetOptions{})
		if err != nil {
			job.setProgress(fmt.Sprintf("Waiting for the test pool... (%ds)", (i+1)*5))
			continue
		}

		status, ok := pool.Object["status"].(map[string]interface{})
		if ok {
			phase, _ := status["phase"].(string)
			if phase == "Ready" {
				log.Printf("pool %s is Ready", poolName)
				return nil
			}
			job.setProgress(fmt.Sprintf("Waiting for the test pool... (pool phase: %s, %ds)", phase, (i+1)*5))
		} else {
			job.setProgress(fmt.Sprintf("Waiting for the test pool... (%ds)", (i+1)*5))
		}
	}

	return fmt.Errorf("the test pool %s did not become Ready within 5 minutes; Rook may not be creating pools (it doesn't while Ceph is HEALTH_ERR). Check the CephBlockPool's status", poolName)
}

// cleanupTestPool deletes a CephBlockPool CR created by the benchmark. deleted is
// true when the API accepted the delete; err is set when the delete failed (a pool
// that is gone, or not managed by Storage Bench, is left alone without an error).
func cleanupTestPool(poolName string) (deleted bool, err error) {
	ctx := context.Background()
	_, dynClient, err := kubeClients()
	if err != nil {
		return false, err
	}

	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")

	pool, err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Get(ctx, poolName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if pool.GetLabels()["oct-storage-bench/managed"] != "true" {
		log.Printf("cleanupTestPool: refusing to delete pool %s (not managed by us)", poolName)
		return false, nil
	}

	if err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Delete(ctx, poolName, metav1.DeleteOptions{}); err != nil {
		return false, err
	}
	log.Printf("cleanupTestPool: deleted pool %s/%s", storageNS, poolName)
	return true, nil
}

// poolDeleteWait is how long the runner waits for Rook to remove a deleted test pool.
var poolDeleteWait = 2 * time.Minute

// waitPoolGone waits until the deleted test pool is gone. When it is still there
// after poolDeleteWait it returns a warning for the user: Rook doesn't delete pools
// while Ceph is HEALTH_ERR (for example when an OSD is full), so a full cluster can't
// free space by itself, and the pool has to be removed in Ceph.
func waitPoolGone(poolName string) string {
	_, dynClient, err := kubeClients()
	if err != nil {
		return ""
	}
	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")
	deadline := time.Now().Add(poolDeleteWait)
	for {
		_, err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Get(context.Background(), poolName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return ""
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(pollInterval)
	}
	health := "unknown"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if c, err := fetchCephCapacity(ctx, storageNS); err == nil {
		health = c.Health
	}
	msg := fmt.Sprintf("The test pool %s/%s is still being deleted after %s (Ceph health: %s). Rook does not delete pools while Ceph is HEALTH_ERR, "+
		"for example when an OSD is full. To remove it and free its space, run in the rook-ceph-tools pod: "+
		"ceph osd pool rm %s %s --yes-i-really-really-mean-it (this needs mon_allow_pool_delete=true). Rook then removes the CephBlockPool.",
		storageNS, poolName, poolDeleteWait, health, poolName, poolName)
	log.Printf("%s", msg)
	return msg
}

// cephConfigName is the Secret with ceph.conf and the admin keyring that the RADOS
// bench pod mounts as /etc/ceph. It exists only while a RADOS run is in progress.
// Versions up to 0.1.2 wrote it as a ConfigMap and never deleted it. The fixed name
// lets the runner's RBAC limit delete to this one object.
const cephConfigName = "ceph-bench-config"

// ensureCephConfig reads the Ceph connection info from openshift-storage
// and creates the cephConfigName Secret with ceph.conf and keyring in the same
// namespace. Recreates every run so credential rotation takes effect; the caller
// deletes it when the run ends (deleteCephConfig with the returned UID).
func ensureCephConfig(ctx context.Context, clientset kubernetes.Interface, cephNS string) (types.UID, error) {
	// Delete a stale copy so we always write fresh credentials.
	_ = clientset.CoreV1().Secrets(cephNS).Delete(ctx, cephConfigName, metav1.DeleteOptions{})

	// FSID lives in the rook-ceph-mon secret.
	monSecret, err := clientset.CoreV1().Secrets(cephNS).Get(ctx, "rook-ceph-mon", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("cannot read rook-ceph-mon secret from %s: %v", cephNS, err)
	}
	fsid := string(monSecret.Data["fsid"])
	if fsid == "" {
		return "", fmt.Errorf("rook-ceph-mon secret missing fsid field")
	}

	// Admin keyring: try rook-ceph-admin-keyring (field "keyring", pre-formatted)
	// first, then fall back to rook-ceph-client.admin (field "key").
	var keyring string
	adminKRSecret, err := clientset.CoreV1().Secrets(cephNS).Get(ctx, "rook-ceph-admin-keyring", metav1.GetOptions{})
	if err == nil {
		kr := strings.TrimSpace(string(adminKRSecret.Data["keyring"]))
		if kr != "" {
			keyring = kr + "\n"
			log.Printf("using pre-formatted keyring from rook-ceph-admin-keyring")
		}
	}
	if keyring == "" {
		adminSecret, err := clientset.CoreV1().Secrets(cephNS).Get(ctx, "rook-ceph-client.admin", metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("cannot find admin keyring in %s: tried rook-ceph-admin-keyring and rook-ceph-client.admin: %v", cephNS, err)
		}
		adminKey := strings.TrimSpace(string(adminSecret.Data["key"]))
		if adminKey == "" {
			return "", fmt.Errorf("rook-ceph-client.admin secret missing key field")
		}
		keyring = fmt.Sprintf("[client.admin]\n\tkey = %s\n", adminKey)
	}

	monHost := getMonEndpoints(ctx, clientset, cephNS)

	// Match rook-ceph-tools format: bare IP:port, no [v2:] wrapper.
	// The toolbox uses "IP:3300,IP:3300,IP:3300" — copy that exactly.
	monCfgSecret, err := clientset.CoreV1().Secrets(cephNS).Get(ctx, "rook-ceph-config", metav1.GetOptions{})
	if err == nil {
		if mh := strings.TrimSpace(string(monCfgSecret.Data["mon_host"])); mh != "" {
			// Strip [v2:...] wrappers: "[v2:1.2.3.4:3300]" → "1.2.3.4:3300"
			var stripped []string
			for _, part := range strings.Split(mh, ",") {
				part = strings.TrimSpace(part)
				part = strings.TrimPrefix(part, "[")
				part = strings.TrimSuffix(part, "]")
				part = strings.TrimPrefix(part, "v2:")
				part = strings.TrimPrefix(part, "v1:")
				stripped = append(stripped, part)
			}
			monHost = strings.Join(stripped, ",")
			log.Printf("using mon_host (stripped v2 wrappers): %s", monHost)
		}
	}

	cephConf := fmt.Sprintf("[global]\nmon_host = %s\n\n[client.admin]\nkeyring = /etc/ceph/ceph.client.admin.keyring\n", monHost)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cephConfigName,
			Namespace: cephNS,
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "oct-storage-bench",
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"ceph.conf":                 []byte(cephConf),
			"ceph.client.admin.keyring": []byte(keyring),
		},
	}

	created, err := clientset.CoreV1().Secrets(cephNS).Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("cannot create %s Secret: %v", cephConfigName, err)
	}
	log.Printf("created %s Secret in %s", cephConfigName, cephNS)
	return created.UID, nil
}

// deleteCephConfig removes the run's Ceph config Secret. It uses its own context so
// it also runs after the benchmark was cancelled, and deletes only the copy with the
// given UID, so a run that ends late never removes the next run's Secret.
func deleteCephConfig(clientset kubernetes.Interface, cephNS string, uid types.UID) {
	opts := metav1.DeleteOptions{}
	if uid != "" {
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	err := clientset.CoreV1().Secrets(cephNS).Delete(context.Background(), cephConfigName, opts)
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		log.Printf("could not delete %s Secret in %s: %v", cephConfigName, cephNS, err)
	}
}

// deleteLeftoverCephConfig runs at startup, before the API is served. It removes a
// ceph-bench-config ConfigMap left by older versions (it holds the Ceph admin
// keyring) and a Secret left by a run that was interrupted by a restart. Only that
// exact name is touched.
//
// Without access to the Ceph namespace (before the first RADOS run, or without ODF)
// there is nothing of the runner's there: one line (which of the two, as ODF detection
// tells before the grant), and nothing else to do.
func deleteLeftoverCephConfig(ctx context.Context, clientset kubernetes.Interface, cephNS string) {
	if err := clientset.CoreV1().ConfigMaps(cephNS).Delete(ctx, cephConfigName, metav1.DeleteOptions{}); err == nil {
		log.Printf("deleted leftover %s ConfigMap in %s", cephConfigName, cephNS)
	} else if apierrors.IsForbidden(err) {
		if hasCephStorageClass(ctx, clientset, cephNS) {
			log.Printf("no access to namespace %s yet (the first RADOS run grants it), so no leftover Ceph config to remove there", cephNS)
		} else {
			log.Printf("ODF not detected (no access to namespace %s and no Ceph StorageClass of it); RADOS is unavailable, and there is no leftover Ceph config to remove", cephNS)
		}
		return
	} else if !apierrors.IsNotFound(err) {
		log.Printf("could not delete leftover %s ConfigMap in %s: %v", cephConfigName, cephNS, err)
	}
	if err := clientset.CoreV1().Secrets(cephNS).Delete(ctx, cephConfigName, metav1.DeleteOptions{}); err == nil {
		log.Printf("deleted leftover %s Secret in %s", cephConfigName, cephNS)
	} else if !apierrors.IsNotFound(err) {
		log.Printf("could not delete leftover %s Secret in %s: %v", cephConfigName, cephNS, err)
	}
}

// getMonEndpoints reads monitor addresses from the rook-ceph-mon-endpoints ConfigMap.
func getMonEndpoints(ctx context.Context, clientset kubernetes.Interface, cephNS string) string {
	cm, err := clientset.CoreV1().ConfigMaps(cephNS).Get(ctx, "rook-ceph-mon-endpoints", metav1.GetOptions{})
	if err == nil {
		if data, ok := cm.Data["data"]; ok && data != "" {
			return parseMonEndpoints(data)
		}
	}
	return fmt.Sprintf("rook-ceph-mon-a.%s.svc.cluster.local,rook-ceph-mon-b.%s.svc.cluster.local,rook-ceph-mon-c.%s.svc.cluster.local", cephNS, cephNS, cephNS)
}

// parseMonEndpoints turns "a=10.0.0.1:6789,b=10.0.0.2:6789" into "10.0.0.1,10.0.0.2".
func parseMonEndpoints(data string) string {
	var hosts []string
	for _, entry := range strings.Split(data, ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), "=", 2)
		if len(parts) == 2 {
			host := strings.TrimSpace(parts[1])
			if idx := strings.LastIndex(host, ":"); idx > 0 {
				host = host[:idx]
			}
			hosts = append(hosts, host)
		}
	}
	if len(hosts) == 0 {
		return data
	}
	return strings.Join(hosts, ",")
}

// handleListStorageClasses returns available StorageClasses from the cluster.
func handleListStorageClasses(w http.ResponseWriter, _ *http.Request) {
	ctx := context.Background()
	clientset, _, err := kubeClients()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "kubernetes client error")
		return
	}

	scList, err := clientset.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list StorageClasses")
		return
	}

	var result []StorageClassResponse
	for _, sc := range scList.Items {
		isDefault := false
		if v, ok := sc.Annotations["storageclass.kubernetes.io/is-default-class"]; ok && v == "true" {
			isDefault = true
		}
		result = append(result, StorageClassResponse{
			Name:        sc.Name,
			Provisioner: sc.Provisioner,
			IsDefault:   isDefault,
		})
	}

	writeJSON(w, http.StatusOK, result)
}

// waitForPoolReady uses time.After internally via the 5-second select in the loop above.
