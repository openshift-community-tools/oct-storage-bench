package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/kubeclient"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/server"
)

// extension is the catalog id, used for the cluster policy's per-extension auth mode.
const extension = "oct-storage-bench"

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	log.Println("benchmark-runner starting")

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Remove the Ceph config a previous version or an interrupted run left behind,
	// before any new run can create its own.
	if clientset, _, err := kubeClients(); err != nil {
		log.Printf("startup cleanup skipped: %v", err)
	} else {
		cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		deleteLeftoverCephConfig(cleanupCtx, clientset, envOrDefault("CEPH_NAMESPACE", "openshift-storage"))
		cancel()
	}

	// The API is reached only through the console proxy with the user's token
	// (ConsolePlugin authorization: UserToken). Every route is checked with the
	// caller's permissions (backend-security-kit). The runner ships AUTH_MODE=enforce;
	// a cluster admin can override it in the cluster policy.
	kc, err := kubeclient.InCluster()
	if err != nil {
		log.Fatalf("kubeclient: %v", err)
	}
	policy := auth.NewPolicySource(kc, 0, logger)
	go policy.Run(ctx)
	authz, err := auth.New(auth.Options{
		Extension: extension,
		Mode:      auth.ModeFromEnv(),
		Client:    kc,
		Policy:    policy,
		Logger:    logger,
	}, apiRoutes())
	if err != nil {
		log.Fatalf("permission table: %v", err)
	}

	// HTTPS API on 8443 (serving cert injected by OpenShift); /healthz and /readyz
	// on plain HTTP 8080.
	if err := server.Run(ctx, server.Config{
		Addr:       ":8443",
		CertFile:   envOrDefault("TLS_CERT", "/var/serving-cert/tls.crt"),
		KeyFile:    envOrDefault("TLS_KEY", "/var/serving-cert/tls.key"),
		HealthAddr: ":8080",
		Handler:    authz.Handler(),
		Logger:     logger,
	}); err != nil {
		log.Fatalf("API server: %v", err)
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
