package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// RADOS runs in the Ceph namespace (CEPH_NAMESPACE, default openshift-storage), which
// exists only with ODF. So the bundle holds the RADOS rules as ClusterRole
// oct-storage-bench-rados and doesn't bind it: an object in a missing namespace would
// make the whole install fail, also for FIO. The first RADOS run binds it in the Ceph
// namespace with the caller's own token (ensureRadosAccess).
const (
	radosRoleName        = "oct-storage-bench-rados"
	radosBindingName     = "oct-storage-bench-rados"
	runnerServiceAccount = "benchmark-runner"
)

// radosAccess is everything ClusterRole oct-storage-bench-rados (deploy/rbac.yaml)
// allows, which is what a RADOS run, the ODF detection and the startup cleanup do in
// the Ceph namespace; a test keeps the two the same. The CephBlockPool create comes
// first: only that binding (or the Role of 0.2.1 and earlier) gives it, so when it is
// allowed and a later rule isn't, the role behind the binding is out of date.
var radosAccess = []authorizationv1.ResourceAttributes{
	{Verb: "create", Group: "ceph.rook.io", Resource: "cephblockpools"},
	{Verb: "get", Group: "ceph.rook.io", Resource: "cephblockpools"},
	{Verb: "delete", Group: "ceph.rook.io", Resource: "cephblockpools"},
	{Verb: "get", Group: "batch", Resource: "jobs"},
	{Verb: "create", Group: "batch", Resource: "jobs"},
	{Verb: "delete", Group: "batch", Resource: "jobs"},
	{Verb: "list", Resource: "pods"},
	{Verb: "get", Resource: "pods", Subresource: "log"},
	{Verb: "get", Resource: "secrets", Name: "rook-ceph-mon"},
	{Verb: "get", Resource: "secrets", Name: "rook-ceph-admin-keyring"},
	{Verb: "get", Resource: "secrets", Name: "rook-ceph-client.admin"},
	{Verb: "get", Resource: "secrets", Name: "rook-ceph-config"},
	{Verb: "get", Resource: "configmaps", Name: "rook-ceph-mon-endpoints"},
	{Verb: "create", Resource: "secrets"},
	{Verb: "delete", Resource: "secrets", Name: cephConfigName},
	{Verb: "delete", Resource: "configmaps", Name: cephConfigName},
	{Verb: "list", Group: "ocs.openshift.io", Resource: "storageclusters"},
}

func describeAccess(ra authorizationv1.ResourceAttributes) string {
	s := ra.Verb + " " + ra.Resource
	if ra.Subresource != "" {
		s += "/" + ra.Subresource
	}
	if ra.Group != "" {
		s += " (" + ra.Group + ")"
	}
	if ra.Name != "" {
		s += " " + ra.Name
	}
	return s
}

// accessError is a RADOS run refused because the runner lacks its rules in the Ceph
// namespace and the caller's request could not change that. The message says what to
// do. Answered with 409: the cluster's state must change first. (Not 403: the console
// replaces the text of a 403 with its own.)
type accessError struct{ msg string }

func (e *accessError) Error() string { return e.msg }

// callerClients returns a client that acts as the caller, with their own token and no
// fallback to the runner's ServiceAccount, so the API server applies the caller's
// permissions. Tests replace it.
var callerClients = func(token string) (kubernetes.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config: %v", err)
	}
	// Drops the ServiceAccount token file (which would win over BearerToken) and keeps
	// the cluster CA.
	config = rest.AnonymousClientConfig(config)
	config.BearerToken = token
	return kubernetes.NewForConfig(config)
}

// grantPoll is how long ensureRadosAccess waits between checks after it created the
// RoleBinding (the API server's RBAC cache takes a moment); it checks grantPolls times.
var grantPoll = 500 * time.Millisecond

const grantPolls = 10

// radosGrantMu makes check-and-grant one step, so two RADOS starts at once don't both
// try to create the RoleBinding.
var radosGrantMu sync.Mutex

// missingRadosAccess returns the first RADOS permission the runner lacks in ns, or ""
// when it has them all (asked of the API server: SelfSubjectAccessReview, which every
// authenticated account may create). Which binding grants them doesn't matter: the
// RoleBinding the first run creates, or the Role and RoleBinding that 0.2.1 and
// earlier installed. partial reports that it may create CephBlockPools there (the
// first rule) though it lacks another one, so the role behind its binding is missing
// rules (older than this runner).
func missingRadosAccess(ctx context.Context, cs kubernetes.Interface, ns string) (missing string, partial bool, err error) {
	for i, ra := range radosAccess {
		ra.Namespace = ns
		review, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx,
			&authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &ra}},
			metav1.CreateOptions{})
		if err != nil {
			// A failed review is not a missing grant (no hint to grant it).
			return "", false, fmt.Errorf("could not check Storage Bench's access in namespace %s: %v", ns, err)
		}
		if !review.Status.Allowed {
			return describeAccess(ra), i > 0, nil
		}
	}
	return "", false, nil
}

// ensureRadosAccess makes sure the runner holds its RADOS rules in the Ceph namespace
// ns. When it lacks one, it creates the RoleBinding that grants them with the caller's
// token (grantRadosAccess), which works only for someone who may grant them there, such
// as a cluster admin. Errors that need someone to act are *accessError.
func ensureRadosAccess(ctx context.Context, ns, token string) error {
	radosGrantMu.Lock()
	defer radosGrantMu.Unlock()
	cs, _, err := kubeClients()
	if err != nil {
		return err
	}
	missing, partial, err := missingRadosAccess(ctx, cs, ns)
	if err != nil || missing == "" {
		return err
	}
	result, reason, err := grantRadosAccess(ctx, ns, token)
	if err != nil {
		return err
	}
	switch {
	case result == grantRefused && partial:
		// Only its binding lets the runner create CephBlockPools there, so the role
		// behind it lacks rules. The caller couldn't read the binding to say more.
		return &accessError{fmt.Sprintf("Storage Bench may create CephBlockPools in namespace %s, but it may not %s there: the role its RoleBinding there refers to is missing rules (older than this version). "+
			"Update Storage Bench from the storefront (or apply deploy/rbac.yaml of this version).", ns, missing)}
	case result == grantRefused:
		return &accessError{fmt.Sprintf("Storage Bench has no access to namespace %s yet (it may not %s there), and it could not be granted with your permissions: %s. %s",
			ns, missing, reason, grantHint(ns))}
	}
	// The API server's RBAC cache picks up a new RoleBinding within moments: wait for
	// one this call created, and for an existing one that grants nothing yet (someone
	// else, another runner pod or an admin, may have just created it). A binding that
	// grants some of the rules is in the cache already: answer at once.
	for i := 0; (result == grantCreated || !partial) && i < grantPolls; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(grantPoll):
		}
		if missing, _, err = missingRadosAccess(ctx, cs, ns); err != nil || missing == "" {
			return err
		}
	}
	return &accessError{fmt.Sprintf("Storage Bench has the RoleBinding %s in namespace %s, but it still may not %s there: ClusterRole %s is missing or out of date. "+
		"Update Storage Bench from the storefront (or apply deploy/rbac.yaml of this version).",
		radosBindingName, ns, missing, radosRoleName)}
}

// grantResult is what grantRadosAccess did.
type grantResult int

const (
	// grantRefused: no binding was created (no caller token, or the API server
	// refused the caller); the reason says why.
	grantRefused grantResult = iota
	// grantExisting: a RoleBinding of that name was there already, and it grants the
	// ClusterRole to the runner (read and checked with the caller's token).
	grantExisting
	// grantCreated: this call created the RoleBinding.
	grantCreated
)

// grantRadosAccess creates the RoleBinding oct-storage-bench-rados in the Ceph
// namespace ns, which binds ClusterRole oct-storage-bench-rados (in the bundle) to the
// runner's ServiceAccount. It runs with the caller's own token, so the API server allows
// it only for someone who may create RoleBindings there and holds those permissions (or
// may bind that ClusterRole), for example a cluster admin; nobody gains access through
// the runner. A binding of that name that grants something else is an *accessError
// that says how to fix it; a create that fails for another reason than the caller's
// permissions is an error.
//
// The binding is owned by the runner's Namespace, so the garbage collector deletes it
// with that namespace: whoever creates a namespace and ServiceAccount of those names
// later must not inherit the access (it reads the Ceph admin keyring).
func grantRadosAccess(ctx context.Context, ns, token string) (grantResult, string, error) {
	if token == "" {
		log.Printf("no access to namespace %s for RADOS, and no caller token to grant it", ns)
		return grantRefused, "the request carried no user token", nil
	}
	ucs, err := callerClients(token)
	if err != nil {
		return grantRefused, "", err
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      radosBindingName,
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/part-of":    "oct-storage-bench",
				"app.kubernetes.io/managed-by": "oct-storage-bench",
			},
		},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: radosRoleName},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: runnerServiceAccount, Namespace: runnerNamespace()}},
	}
	// No blockOwnerDeletion: nothing needs to wait for the binding, and it would need
	// update on the Namespace's finalizers. A caller who may not read the Namespace
	// (or a Namespace that isn't there) gets a binding without the owner; any other
	// failure stops the grant, rather than leave a binding that outlives the install.
	owner, nsErr := ucs.CoreV1().Namespaces().Get(ctx, runnerNamespace(), metav1.GetOptions{})
	switch {
	case nsErr == nil:
		binding.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: owner.Name, UID: owner.UID}}
	case !apierrors.IsForbidden(nsErr) && !apierrors.IsNotFound(nsErr):
		return grantRefused, "", fmt.Errorf("could not read namespace %s, the owner of RoleBinding %s: %v", runnerNamespace(), radosBindingName, nsErr)
	}
	_, err = ucs.RbacV1().RoleBindings(ns).Create(ctx, binding, metav1.CreateOptions{})
	switch {
	case err == nil:
		log.Printf("granted RADOS access in namespace %s (RoleBinding %s, created with the caller's permissions)", ns, radosBindingName)
		if nsErr != nil {
			log.Printf("RoleBinding %s/%s has no owner, so it won't be deleted with namespace %s (delete it when removing Storage Bench): reading that namespace with the caller's permissions failed: %v",
				ns, radosBindingName, runnerNamespace(), nsErr)
		}
		return grantCreated, "", nil
	case apierrors.IsAlreadyExists(err):
		if err := checkExistingBinding(ctx, ucs, ns); err != nil {
			return grantRefused, "", err
		}
		return grantExisting, "", nil
	case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
		log.Printf("could not grant RADOS access in namespace %s with the caller's permissions: %v", ns, err)
		return grantRefused, truncStr(err.Error(), 2000), nil
	default:
		return grantRefused, "", fmt.Errorf("could not create RoleBinding %s in namespace %s: %v", radosBindingName, ns, err)
	}
}

// checkExistingBinding reads the RoleBinding that already exists (with the caller's
// token: the runner may not read RoleBindings). It must refer to ClusterRole
// oct-storage-bench-rados and include the runner's ServiceAccount.
func checkExistingBinding(ctx context.Context, ucs kubernetes.Interface, ns string) error {
	rb, err := ucs.RbacV1().RoleBindings(ns).Get(ctx, radosBindingName, metav1.GetOptions{})
	if err != nil {
		return &accessError{fmt.Sprintf("RoleBinding %s exists in namespace %s, but it could not be read to check it: %v", radosBindingName, ns, err)}
	}
	ref := rb.RoleRef
	bindsRunner := false
	var others []string
	for _, s := range rb.Subjects {
		if s.Kind == rbacv1.ServiceAccountKind && s.Name == runnerServiceAccount && s.Namespace == runnerNamespace() {
			bindsRunner = true
		} else if s.Namespace != "" {
			others = append(others, s.Kind+" "+s.Namespace+"/"+s.Name)
		} else {
			others = append(others, s.Kind+" "+s.Name)
		}
	}
	switch {
	case ref.Kind == "ClusterRole" && ref.Name == radosRoleName && bindsRunner:
		if len(others) > 0 {
			log.Printf("warning: RoleBinding %s/%s also grants ClusterRole %s (the Ceph admin keyring) to %s", ns, radosBindingName, radosRoleName, strings.Join(others, ", "))
		}
		return nil
	case ref.Kind == "Role" && ref.Name == radosRoleName && bindsRunner:
		// The binding 0.2.1 and earlier installed. It works while its Role is there
		// with all the rules (then the access check passes and nothing gets here).
		log.Printf("RoleBinding %s/%s is the one of Storage Bench 0.2.1 and earlier, and its Role is missing or out of date", ns, radosBindingName)
		return &accessError{fmt.Sprintf("RoleBinding %s in namespace %s is the one Storage Bench 0.2.1 and earlier installed. It refers to Role %s, which is missing or out of date. "+
			"Remove both when no RADOS run is in progress; the next RADOS run by a cluster admin then grants access with ClusterRole %s: oc delete rolebinding,role %s -n %s --ignore-not-found",
			radosBindingName, ns, radosRoleName, radosRoleName, radosBindingName, ns)}
	}
	log.Printf("RoleBinding %s/%s exists but does not grant %s to the runner", ns, radosBindingName, radosRoleName)
	return &accessError{fmt.Sprintf("RoleBinding %s in namespace %s exists but does not grant ClusterRole %s to ServiceAccount %s:%s. Replace it: oc delete rolebinding %s -n %s && %s",
		radosBindingName, ns, radosRoleName, runnerNamespace(), runnerServiceAccount, radosBindingName, ns, grantCommand(ns))}
}

// grantCommand is the command that grants the runner its RADOS rules in ns.
func grantCommand(ns string) string {
	return fmt.Sprintf("oc create rolebinding %s -n %s --clusterrole=%s --serviceaccount=%s:%s",
		radosBindingName, ns, radosRoleName, runnerNamespace(), runnerServiceAccount)
}

// grantHint says how the runner gets its RADOS rules in ns.
func grantHint(ns string) string {
	return fmt.Sprintf("The first RADOS run started by someone who may grant it there (for example a cluster admin) does that automatically; or a cluster admin runs: %s",
		grantCommand(ns))
}

// runnerNamespace is the namespace of the runner and its ServiceAccount.
func runnerNamespace() string { return envOrDefault("NAMESPACE", "oct-storage-bench") }

// writeAccessError answers a RADOS start that ensureRadosAccess refused.
func writeAccessError(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	var ae *accessError
	if errors.As(err, &ae) {
		code = http.StatusConflict
	}
	log.Printf("RADOS run refused: %v", err)
	writeError(w, code, err.Error())
}
