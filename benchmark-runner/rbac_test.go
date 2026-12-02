package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	k8stesting "k8s.io/client-go/testing"
)

const (
	runnerSA   = "benchmark-runner"
	runnerSANS = "oct-storage-bench"
)

// saRules are the rules deploy/rbac.yaml grants the runner's ServiceAccount:
// cluster-wide ones, and per namespace.
type saRules struct {
	cluster []rbacv1.PolicyRule
	ns      map[string][]rbacv1.PolicyRule
}

func loadRBAC(t *testing.T) saRules {
	t.Helper()
	f, err := os.Open("../deploy/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type doc struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Rules    []rbacv1.PolicyRule `json:"rules"`
		RoleRef  rbacv1.RoleRef      `json:"roleRef"`
		Subjects []rbacv1.Subject    `json:"subjects"`
	}
	var docs []doc
	dec := yaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		var d doc
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, d)
	}
	roles := map[string][]rbacv1.PolicyRule{} // "ClusterRole/name" or "Role/ns/name"
	for _, d := range docs {
		switch d.Kind {
		case "ClusterRole":
			roles["ClusterRole/"+d.Metadata.Name] = d.Rules
		case "Role":
			roles["Role/"+d.Metadata.Namespace+"/"+d.Metadata.Name] = d.Rules
		}
	}
	bindsSA := func(subjects []rbacv1.Subject) bool {
		return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
			return s.Kind == "ServiceAccount" && s.Name == runnerSA && s.Namespace == runnerSANS
		})
	}
	out := saRules{ns: map[string][]rbacv1.PolicyRule{}}
	for _, d := range docs {
		if !bindsSA(d.Subjects) {
			continue
		}
		key := "ClusterRole/" + d.RoleRef.Name
		if d.RoleRef.Kind == "Role" {
			key = "Role/" + d.Metadata.Namespace + "/" + d.RoleRef.Name
		}
		rules, ok := roles[key]
		if !ok {
			t.Fatalf("%s %s binds missing %s", d.Kind, d.Metadata.Name, key)
		}
		switch d.Kind {
		case "ClusterRoleBinding":
			out.cluster = append(out.cluster, rules...)
		case "RoleBinding":
			out.ns[d.Metadata.Namespace] = append(out.ns[d.Metadata.Namespace], rules...)
		}
	}
	return out
}

func matches(list []string, v string) bool {
	return slices.Contains(list, v) || slices.Contains(list, "*")
}

// allows applies Kubernetes RBAC rule matching: a rule with resourceNames matches only
// requests that name one of them, so it never matches create or list.
func (r saRules) allows(verb, group, resource, namespace, name string) bool {
	rules := r.cluster
	if namespace != "" {
		rules = append(slices.Clone(rules), r.ns[namespace]...)
	}
	for _, rule := range rules {
		if matches(rule.Verbs, verb) && matches(rule.APIGroups, group) && matches(rule.Resources, resource) &&
			(len(rule.ResourceNames) == 0 || (name != "" && slices.Contains(rule.ResourceNames, name))) {
			return true
		}
	}
	return false
}

func describe(a k8stesting.Action) (verb, group, resource, namespace, name string) {
	gvr := a.GetResource()
	resource = gvr.Resource
	if sub := a.GetSubresource(); sub != "" {
		resource += "/" + sub
	}
	switch act := a.(type) {
	case k8stesting.GetAction:
		name = act.GetName()
	case k8stesting.DeleteAction:
		name = act.GetName()
	case k8stesting.UpdateAction:
		name = act.GetObject().(interface{ GetName() string }).GetName()
	}
	return a.GetVerb(), gvr.Group, resource, a.GetNamespace(), name
}

// Every API call the runner makes with its ServiceAccount, in every scenario, must be
// allowed by deploy/rbac.yaml, and the RBAC must grant nothing the runner doesn't use.
func TestEveryAPICallIsAllowedByRBAC(t *testing.T) {
	rbac := loadRBAC(t)
	seen := map[string]bool{}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			fc := newFakeCluster(t, sc.outcome)
			sc.run(t, fc)
			for _, a := range fc.actions() {
				verb, group, resource, ns, name := describe(a)
				call := fmt.Sprintf("%s %s %s (group %q) in %q", verb, resource, name, group, ns)
				seen[strings.Join([]string{ns, group, resource, verb}, "|")] = true
				if !rbac.allows(verb, group, resource, ns, name) {
					t.Errorf("not allowed by deploy/rbac.yaml: %s", call)
				}
			}
		})
	}

	// Each granted verb is used in some scenario.
	var unused []string
	check := func(ns string, rules []rbacv1.PolicyRule) {
		for _, rule := range rules {
			for _, g := range rule.APIGroups {
				for _, res := range rule.Resources {
					for _, v := range rule.Verbs {
						if !seen[strings.Join([]string{ns, g, res, v}, "|")] {
							unused = append(unused, fmt.Sprintf("%s %s (group %q) in %q", v, res, g, ns))
						}
					}
				}
			}
		}
	}
	check("", rbac.cluster)
	for ns, rules := range rbac.ns {
		check(ns, rules)
	}
	sort.Strings(unused)
	if len(unused) > 0 {
		t.Errorf("RBAC grants verbs the runner never uses: %v", unused)
	}
}

// The ServiceAccount must not be able to read Secrets by listing or by guessing names.
func TestRBACDoesNotExposeOtherSecrets(t *testing.T) {
	rbac := loadRBAC(t)
	for _, c := range []struct{ verb, ns, name string }{
		{"list", testCephNS, ""},
		{"get", testCephNS, "rook-ceph-osd-encryption-key"},
		{"get", testCephNS, cephConfigName},
		{"delete", testCephNS, "rook-ceph-mon"},
		{"get", "kube-system", "rook-ceph-mon"},
		{"get", testBenchNS, "anything"},
	} {
		if rbac.allows(c.verb, "", "secrets", c.ns, c.name) {
			t.Errorf("RBAC allows %s secret %q in %s", c.verb, c.name, c.ns)
		}
	}
	for _, c := range []struct{ verb, group, resource string }{
		{"create", "batch", "jobs"},
		{"create", "", "persistentvolumeclaims"},
		{"create", "", "configmaps"},
		{"delete", "ceph.rook.io", "cephclusters"},
	} {
		if rbac.allows(c.verb, c.group, c.resource, "some-other-namespace", "") {
			t.Errorf("RBAC allows %s %s outside the tool's namespaces", c.verb, c.resource)
		}
	}
}
