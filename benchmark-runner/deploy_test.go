package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// decodeAll returns the objects of one kind from a multi-document manifest.
func decodeAll[T any](t *testing.T, path string, kind string) []T {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []T
	dec := yaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(raw, &meta) != nil || meta.Kind != kind {
			continue
		}
		var obj T
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		out = append(out, obj)
	}
	return out
}

// The runner ships in enforce mode behind the console proxy with the user's token,
// and only the console can reach its API port.
func TestDeployManifests(t *testing.T) {
	var runner *appsv1.Deployment
	for _, d := range decodeAll[appsv1.Deployment](t, "../deploy/deployment.yaml", "Deployment") {
		if d.Name == "benchmark-runner" {
			runner = &d
		}
	}
	if runner == nil {
		t.Fatal("no benchmark-runner Deployment")
	}
	mode := ""
	for _, e := range runner.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "AUTH_MODE" {
			mode = e.Value
		}
	}
	if mode != "enforce" {
		t.Errorf("benchmark-runner AUTH_MODE = %q, want enforce", mode)
	}

	// Probes on the kit's plain health port, which the NetworkPolicy opens to the
	// host network (the kubelet).
	c := runner.Spec.Template.Spec.Containers[0]
	for name, probe := range map[string]*corev1.Probe{"/healthz": c.LivenessProbe, "/readyz": c.ReadinessProbe} {
		if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Path != name || probe.HTTPGet.Port.IntValue() != 8080 ||
			probe.HTTPGet.Scheme != "" && probe.HTTPGet.Scheme != corev1.URISchemeHTTP {
			t.Errorf("benchmark-runner probe for %s: %+v", name, probe)
		}
	}

	type consolePlugin struct {
		Spec struct {
			Proxy []struct {
				Alias         string `json:"alias"`
				Authorization string `json:"authorization"`
			} `json:"proxy"`
		} `json:"spec"`
	}
	plugins := decodeAll[consolePlugin](t, "../deploy/consoleplugin.yaml", "ConsolePlugin")
	if len(plugins) != 1 || len(plugins[0].Spec.Proxy) != 1 ||
		plugins[0].Spec.Proxy[0].Alias != "benchmark-runner" || plugins[0].Spec.Proxy[0].Authorization != "UserToken" {
		t.Errorf("ConsolePlugin proxy: %+v", plugins)
	}

	nps := decodeAll[networkingv1.NetworkPolicy](t, "../deploy/networkpolicy.yaml", "NetworkPolicy")
	if len(nps) != 1 {
		t.Fatalf("want one NetworkPolicy, have %d", len(nps))
	}
	np := nps[0]
	if np.Namespace != runner.Namespace || np.Spec.PodSelector.MatchLabels["app"] != runner.Spec.Template.Labels["app"] {
		t.Errorf("NetworkPolicy does not select the runner: %+v", np.Spec.PodSelector)
	}
	api := np.Spec.Ingress[0]
	if api.From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "openshift-console" || api.Ports[0].Port.IntValue() != 8443 {
		t.Errorf("API port must be open to openshift-console only: %+v", api)
	}
	if len(np.Spec.Ingress) != 2 || np.Spec.Ingress[1].Ports[0].Port.IntValue() != 8080 {
		t.Errorf("the health port must be open for the probes: %+v", np.Spec.Ingress)
	}
}
