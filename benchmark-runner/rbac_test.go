package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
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
	// clusterRoles are all the ClusterRoles in the file, bound or not.
	clusterRoles map[string][]rbacv1.PolicyRule
	// namespaces are the namespaces of the file's objects.
	namespaces map[string]bool
	// bound are the roles the file's bindings refer to ("ClusterRole/name").
	bound map[string]bool
}

// withRadosGrant adds what the RoleBinding the first RADOS run creates grants: the
// rules of ClusterRole oct-storage-bench-rados in openshift-storage.
func (r saRules) withRadosGrant() saRules {
	ns := map[string][]rbacv1.PolicyRule{}
	for k, v := range r.ns {
		ns[k] = slices.Clone(v)
	}
	ns[testCephNS] = append(ns[testCephNS], r.clusterRoles[radosRoleName]...)
	r.ns = ns
	return r
}

func bindsRunner(subjects []rbacv1.Subject) bool {
	return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
		return s.Kind == "ServiceAccount" && s.Name == runnerSA && s.Namespace == runnerSANS
	})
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
	out := saRules{ns: map[string][]rbacv1.PolicyRule{}, clusterRoles: map[string][]rbacv1.PolicyRule{},
		namespaces: map[string]bool{}, bound: map[string]bool{}}
	roles := map[string][]rbacv1.PolicyRule{} // "ClusterRole/name" or "Role/ns/name"
	for _, d := range docs {
		if d.Metadata.Namespace != "" {
			out.namespaces[d.Metadata.Namespace] = true
		}
		switch d.Kind {
		case "ClusterRole":
			roles["ClusterRole/"+d.Metadata.Name] = d.Rules
			out.clusterRoles[d.Metadata.Name] = d.Rules
		case "Role":
			roles["Role/"+d.Metadata.Namespace+"/"+d.Metadata.Name] = d.Rules
		}
	}
	for _, d := range docs {
		if d.RoleRef.Kind == "ClusterRole" {
			out.bound["ClusterRole/"+d.RoleRef.Name] = true
		}
		if !bindsRunner(d.Subjects) {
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

// allows applies Kubernetes RBAC rule matching (rulesAllow) to the rules that apply in
// namespace.
func (r saRules) allows(verb, group, resource, namespace, name string) bool {
	rules := r.cluster
	if namespace != "" {
		rules = append(slices.Clone(rules), r.ns[namespace]...)
	}
	return rulesAllow(rules, verb, group, resource, name)
}

// rulesAllow applies Kubernetes RBAC rule matching: a rule with resourceNames matches
// only requests that name one of them, so it never matches create or list.
func rulesAllow(rules []rbacv1.PolicyRule, verb, group, resource, name string) bool {
	for _, rule := range rules {
		if matches(rule.Verbs, verb) && matches(rule.APIGroups, group) && matches(rule.Resources, resource) &&
			(len(rule.ResourceNames) == 0 || (name != "" && slices.Contains(rule.ResourceNames, name))) {
			return true
		}
	}
	return false
}

// everyAccountMay is what Kubernetes allows every authenticated account (ClusterRole
// system:basic-user): the runner checks its own access with SelfSubjectAccessReviews.
func everyAccountMay(verb, group, resource string) bool {
	return verb == "create" && group == "authorization.k8s.io" && resource == "selfsubjectaccessreviews"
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
// allowed by deploy/rbac.yaml (with the RoleBinding the first RADOS run creates in
// openshift-storage), and the RBAC must grant nothing the runner doesn't use. Calls
// made with the caller's token (the grant) aren't the ServiceAccount's.
func TestEveryAPICallIsAllowedByRBAC(t *testing.T) {
	rbac := loadRBAC(t).withRadosGrant()
	seen := map[string]bool{}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			fc := newFakeCluster(t, sc.outcome)
			sc.run(t, fc)
			for _, a := range fc.actions() {
				verb, group, resource, ns, name := describe(a)
				call := fmt.Sprintf("%s %s %s (group %q) in %q", verb, resource, name, group, ns)
				seen[strings.Join([]string{ns, group, resource, verb}, "|")] = true
				if !rbac.allows(verb, group, resource, ns, name) && !everyAccountMay(verb, group, resource) {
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

// The ServiceAccount must not be able to read Secrets by listing or by guessing names,
// also once the first RADOS run has granted its rules in openshift-storage.
func TestRBACDoesNotExposeOtherSecrets(t *testing.T) {
	rbac := loadRBAC(t).withRadosGrant()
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

// The bundle installs on any cluster: nothing in it is in a namespace other than its
// own (openshift-storage exists only with ODF, and the storefront refuses a bundle
// whose objects need a namespace the cluster doesn't have). The RADOS rules are a
// ClusterRole that nothing in the bundle binds, so before the first RADOS run the
// runner may do nothing in openshift-storage.
func TestBundleNeedsNoODF(t *testing.T) {
	for _, f := range []string{"namespace", "rbac", "service", "deployment", "consoleplugin", "networkpolicy"} {
		path := "../deploy/" + f + ".yaml"
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
		for {
			var d struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"metadata"`
			}
			if err := dec.Decode(&d); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if d.Metadata.Namespace != "" && d.Metadata.Namespace != runnerSANS {
				t.Errorf("%s: %s %s is in namespace %s", path, d.Kind, d.Metadata.Name, d.Metadata.Namespace)
			}
		}
	}

	rbac := loadRBAC(t)
	if _, ok := rbac.clusterRoles[radosRoleName]; !ok {
		t.Fatalf("no ClusterRole %s", radosRoleName)
	}
	if rbac.bound["ClusterRole/"+radosRoleName] {
		t.Errorf("ClusterRole %s must not be bound in the bundle (the first RADOS run binds it in the Ceph namespace only)", radosRoleName)
	}
	for _, c := range []struct{ verb, group, resource, name string }{
		{"create", "batch", "jobs", ""},
		{"create", "ceph.rook.io", "cephblockpools", ""},
		{"get", "", "secrets", "rook-ceph-admin-keyring"},
		{"list", "ocs.openshift.io", "storageclusters", ""},
	} {
		if rbac.allows(c.verb, c.group, c.resource, testCephNS, c.name) {
			t.Errorf("before the grant the runner may %s %s %s in %s", c.verb, c.resource, c.name, testCephNS)
		}
		if !rbac.withRadosGrant().allows(c.verb, c.group, c.resource, testCephNS, c.name) {
			t.Errorf("after the grant the runner may not %s %s %s in %s", c.verb, c.resource, c.name, testCephNS)
		}
	}
}

// The access check asks for exactly what ClusterRole oct-storage-bench-rados grants
// (each verb, resource and name): a rule the runner needs but the check skips would
// never be granted, and a check for a rule the role lacks would never pass.
func TestRadosAccessMatchesTheClusterRole(t *testing.T) {
	want, got := map[string]bool{}, map[string]bool{}
	for _, r := range loadRBAC(t).clusterRoles[radosRoleName] {
		names := r.ResourceNames
		if len(names) == 0 {
			names = []string{""}
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					for _, n := range names {
						want[strings.TrimSpace(v+" "+g+"/"+res+" "+n)] = true
					}
				}
			}
		}
	}
	for _, ra := range radosAccess {
		res := ra.Resource
		if ra.Subresource != "" {
			res += "/" + ra.Subresource
		}
		got[strings.TrimSpace(ra.Verb+" "+ra.Group+"/"+res+" "+ra.Name)] = true
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("radosAccess %v,\nClusterRole %s %v", got, radosRoleName, want)
	}
}
