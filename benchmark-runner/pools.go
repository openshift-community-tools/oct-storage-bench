package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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

// handleOdfStatus checks whether ODF/Ceph is available on the cluster.
func handleOdfStatus(w http.ResponseWriter, _ *http.Request) {
	ctx := context.Background()
	clientset, dynClient, err := kubeClients()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"available": false,
			"message":   "Cannot connect to cluster API.",
		})
		return
	}

	cephNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")

	// Check for the rook-ceph-mon secret
	_, err = clientset.CoreV1().Secrets(cephNS).Get(ctx, "rook-ceph-mon", metav1.GetOptions{})
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"available": true,
			"message":   "",
		})
		return
	}

	// Fallback: check for StorageCluster CR
	list, listErr := dynClient.Resource(storageClusterGVR).Namespace(cephNS).List(ctx, metav1.ListOptions{Limit: 1})
	if listErr == nil && len(list.Items) > 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"available": true,
			"message":   "",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"available": false,
		"message":   "ODF (OpenShift Data Foundation) is not detected on this cluster. RADOS benchmarks require an ODF/Ceph cluster.",
	})
}

// createTestPool creates a CephBlockPool CR for benchmarking. Ceph's PG autoscaler
// sets its PG count, as for any other ODF pool.
func createTestPool(poolName string) error {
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
			},
		},
	}

	_, err = dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Create(ctx, poolObj, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create pool: %v", err)
	}

	log.Printf("created test pool %s/%s", storageNS, poolName)
	return nil
}

// waitForPoolReady polls the CephBlockPool until its phase is Ready or timeout.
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
			job.setProgress(fmt.Sprintf("Waiting for PG distribution... (%ds)", (i+1)*5))
			continue
		}

		status, ok := pool.Object["status"].(map[string]interface{})
		if ok {
			phase, _ := status["phase"].(string)
			if phase == "Ready" {
				log.Printf("pool %s is Ready", poolName)
				return nil
			}
			job.setProgress(fmt.Sprintf("Waiting for PG distribution... (pool phase: %s, %ds)", phase, (i+1)*5))
		} else {
			job.setProgress(fmt.Sprintf("Waiting for PG distribution... (%ds)", (i+1)*5))
		}
	}

	// After 5 minutes, proceed anyway with a warning
	log.Printf("pool %s did not reach Ready phase after 5 minutes, proceeding anyway", poolName)
	return nil
}

// cleanupTestPool deletes a CephBlockPool CR created by the benchmark.
func cleanupTestPool(poolName string) {
	ctx := context.Background()
	_, dynClient, err := kubeClients()
	if err != nil {
		log.Printf("cleanupTestPool: %v", err)
		return
	}

	storageNS := envOrDefault("CEPH_NAMESPACE", "openshift-storage")

	pool, err := dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Get(ctx, poolName, metav1.GetOptions{})
	if err != nil {
		log.Printf("cleanupTestPool: pool %s not found: %v", poolName, err)
		return
	}

	labels := pool.GetLabels()
	if labels == nil || labels["oct-storage-bench/managed"] != "true" {
		log.Printf("cleanupTestPool: refusing to delete pool %s (not managed by us)", poolName)
		return
	}

	err = dynClient.Resource(cephBlockPoolGVR).Namespace(storageNS).Delete(ctx, poolName, metav1.DeleteOptions{})
	if err != nil {
		log.Printf("cleanupTestPool: delete error: %v", err)
		return
	}
	log.Printf("cleanupTestPool: deleted pool %s/%s", storageNS, poolName)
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
func deleteLeftoverCephConfig(ctx context.Context, clientset kubernetes.Interface, cephNS string) {
	if err := clientset.CoreV1().ConfigMaps(cephNS).Delete(ctx, cephConfigName, metav1.DeleteOptions{}); err == nil {
		log.Printf("deleted leftover %s ConfigMap in %s", cephConfigName, cephNS)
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
