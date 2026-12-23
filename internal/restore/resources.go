package restore

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func value(o *object, path ...string) string {
	v, _, _ := unstructured.NestedString(o.Object, path...)
	return v
}

func blank(kind, name, ns string) *object {
	api := map[string]string{
		"ConfigMap": "v1", "Namespace": "v1", "Pod": "v1", "Deployment": "apps/v1",
		"Application": "argoproj.io/v1alpha1", "CertificateRequest": certManagerAPI,
	}[kind]
	for _, f := range files {
		if kind == f.kind {
			api = f.api
		}
	}
	o := &object{}
	o.SetAPIVersion(api)
	o.SetKind(kind)
	o.SetName(name)
	o.SetNamespace(ns)
	return o
}

func (r *run) get(ctx context.Context, kind, name string) (*object, error) {
	o := blank(kind, name, r.Namespace)
	if kind == "Namespace" {
		o.SetNamespace("")
	}
	return o, r.c.Get(ctx, client.ObjectKeyFromObject(o), o)
}

func (r *run) list(ctx context.Context, kind string) ([]object, error) {
	l := &unstructured.UnstructuredList{}
	l.SetAPIVersion(blank(kind, "", "").GetAPIVersion())
	l.SetKind(kind + "List")
	ns := r.Namespace
	if kind == "Application" {
		ns = ""
	}
	err := r.c.List(ctx, l, client.InNamespace(ns))
	return l.Items, err
}

func (r *run) inventory(ctx context.Context, kinds ...string) (inventory, error) {
	live := inventory{}
	for _, kind := range kinds {
		list, err := r.list(ctx, kind)
		if err != nil {
			return nil, err
		}
		live[kind] = make([]*object, len(list))
		for i := range list {
			live[kind][i] = &list[i]
		}
	}
	return live, nil
}

const exporterSetLabel = "exporterset.jumpstarter.dev/name"

func belongsToSet(o *object, members map[string]bool) bool {
	if o.GetLabels()[exporterSetLabel] != "" {
		return true
	}
	for _, ref := range o.GetOwnerReferences() {
		if ref.Kind == "ExporterSet" || ref.Kind == kindExporter && members[ref.Name] {
			return true
		}
	}
	return o.GetKind() == kindLease && (members[value(o, "status", "exporterRef", "name")] ||
		members[value(o, "spec", "exporterRef", "name")] || value(o, "status", "exporterSetRef", "name") != "" ||
		value(o, "spec", "selector", "matchLabels", exporterSetLabel) != "")
}

// ExporterSets provision their own members. Exclude the whole relationship
// before validating owners or planning writes, including target name collisions.
func (r *run) skipExporterSets(live inventory) {
	skip := map[string]map[string]bool{kindExporter: {}, kindSecret: {}, kindLease: {}}
	// Discover members on both sides before following their dependents.
	for _, kind := range []string{kindExporter, kindSecret, kindLease} {
		for _, items := range []inventory{r.items, live} {
			for _, o := range items[kind] {
				if !belongsToSet(o, skip[kindExporter]) {
					continue
				}
				skip[kind][o.GetName()] = true
				if kind == kindExporter {
					skip[kindSecret][value(o, "status", "credential", "name")] = true
					skip[kindLease][value(o, "status", "leaseRef", "name")] = true
				}
			}
		}
		before := len(r.items[kind])
		r.items[kind] = slices.DeleteFunc(r.items[kind], func(o *object) bool { return skip[kind][o.GetName()] })
		if n := before - len(r.items[kind]); n > 0 {
			r.log("Skipping %d %s objects associated with ExporterSets", n, kind)
		}
	}
}

// Lease status is authoritative: the controller may not have copied the
// assignment to the exporter yet. Read it after suspension (or during dry run).
func (r *run) protectLeases(live inventory) error {
	busy := map[string]string{}
	for _, lease := range live[kindLease] {
		exporter := value(lease, "status", "exporterRef", "name")
		ended, _, _ := unstructured.NestedBool(lease.Object, "status", "ended")
		if exporter != "" && !ended && lease.GetLabels()["jumpstarter.dev/lease-ended"] != "true" &&
			r.items.find(kindLease, lease.GetName()) == nil {
			busy[exporter] = lease.GetName()
		}
	}
	r.items[kindLease] = slices.DeleteFunc(r.items[kindLease], func(l *object) bool {
		exporter := value(l, "status", "exporterRef", "name")
		if exporter == "" {
			exporter = value(l, "spec", "exporterRef", "name")
		}
		if active := busy[exporter]; active != "" {
			r.log("Skipping Lease/%s: Exporter/%s has active target Lease/%s", l.GetName(), exporter, active)
			return true
		}
		return false
	})
	for _, e := range r.items[kindExporter] {
		active := busy[e.GetName()]
		if active == "" {
			continue
		}
		if err := unstructured.SetNestedField(e.Object, active, "status", "leaseRef", "name"); err != nil {
			return err
		}
		// Hook progress belongs to the running lease, not the skipped one.
		unstructured.RemoveNestedField(e.Object, "status", "leaseHooks")
		target := live.find(kindExporter, e.GetName())
		if target == nil {
			continue
		}
		if hooks, ok, _ := unstructured.NestedMap(target.Object, "status", "leaseHooks"); ok {
			if err := unstructured.SetNestedMap(e.Object, hooks, "status", "leaseHooks"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *run) planResources(ctx context.Context) error {
	live, err := r.inventory(ctx, kindClient, kindExporter, kindSecret, kindLease)
	if err != nil {
		return err
	}
	r.skipExporterSets(live)
	r.items[kindSecret] = slices.DeleteFunc(r.items[kindSecret], func(s *object) bool {
		return !credential(s) && !r.trustSecret(s.GetName())
	})
	if err := r.validateResources(); err != nil {
		return err
	}
	for _, src := range r.items[kindSecret] {
		if s := live.find(kindSecret, src.GetName()); s != nil && (credential(src) || credential(s)) {
			if err := live.checkCredential(src, s); err != nil {
				return err
			}
		}
	}
	if r.DryRun {
		return r.protectLeases(live)
	}
	return nil
}

const migrated = "jumpstarter.dev/migrated-uid"

func clean(src *object) *object {
	o := src.DeepCopy()
	delete(o.Object, "status")
	m := o.Object["metadata"].(map[string]any)
	for _, key := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields",
		"deletionTimestamp", "deletionGracePeriodSeconds", "finalizers", "selfLink", "ownerReferences"} {
		delete(m, key)
	}
	a := o.GetAnnotations()
	delete(a, "kubectl.kubernetes.io/last-applied-configuration")
	delete(a, "argocd.argoproj.io/tracking-id")
	if o.GetKind() == kindClient || o.GetKind() == kindExporter {
		if a == nil {
			a = map[string]string{}
		}
		if a[migrated] == "" {
			a[migrated] = string(src.GetUID())
		}
	}
	o.SetAnnotations(a)
	return o
}

func (r *run) owners(ctx context.Context, src *object) ([]metav1.OwnerReference, error) {
	var refs []metav1.OwnerReference
	for _, ref := range src.GetOwnerReferences() {
		if src.GetKind() == kindLease && ref.Kind == kindExporter {
			continue
		}
		owner, err := r.get(ctx, ref.Kind, ref.Name)
		if err != nil {
			return nil, fmt.Errorf("resolve %s/%s: %w", ref.Kind, ref.Name, err)
		}
		if owner.GetAPIVersion() != ref.APIVersion || owner.GetDeletionTimestamp() != nil {
			return nil, fmt.Errorf("invalid target owner %s/%s", ref.Kind, ref.Name)
		}
		if ref.Kind == kindExporter && belongsToSet(owner, nil) {
			return nil, fmt.Errorf("target Exporter/%s now belongs to an ExporterSet", ref.Name)
		}
		ref.UID = owner.GetUID()
		refs = append(refs, ref)
	}
	return refs, nil
}

func checkCredentialOwner(secret *object, want *metav1.OwnerReference) error {
	got := metav1.GetControllerOf(secret)
	if want == nil || got == nil || want.UID == "" || want.UID != got.UID || want.Kind != got.Kind ||
		want.Name != got.Name || want.APIVersion != got.APIVersion {
		return fmt.Errorf("wrong owner on Secret/%s", secret.GetName())
	}
	return nil
}

func (live inventory) checkCredential(src, secret *object) error {
	ref := metav1.GetControllerOf(src)
	if ref != nil {
		owner := live.find(ref.Kind, ref.Name)
		if owner == nil || owner.GetDeletionTimestamp() != nil {
			return fmt.Errorf("missing target owner %s/%s for Secret/%s", ref.Kind, ref.Name, secret.GetName())
		}
		ref.UID = owner.GetUID()
	}
	return checkCredentialOwner(secret, ref)
}

func prepareUpdate(o, current *object) error {
	if current.GetDeletionTimestamp() != nil {
		return fmt.Errorf("target is terminating")
	}
	if o.GetKind() == kindExporter && belongsToSet(current, nil) {
		return fmt.Errorf("target exporter now belongs to an ExporterSet")
	}
	if o.GetKind() == kindSecret {
		if credential(o) || credential(current) {
			if err := checkCredentialOwner(current, metav1.GetControllerOf(o)); err != nil {
				return err
			}
		} else if len(o.GetOwnerReferences()) == 0 {
			o.SetOwnerReferences(current.GetOwnerReferences())
		}
	}
	o.SetUID(current.GetUID())
	o.SetResourceVersion(current.GetResourceVersion())
	o.SetFinalizers(current.GetFinalizers())
	if tracking := current.GetAnnotations()["argocd.argoproj.io/tracking-id"]; tracking != "" {
		return unstructured.SetNestedField(o.Object, tracking, "metadata", "annotations", "argocd.argoproj.io/tracking-id")
	}
	return nil
}

// The controller publishes endpoint only after reconciling the credential.
// Clear it even if the target uses the same endpoint as the backup.
func restoredStatus(src *object) any {
	if src.GetKind() == kindClient || src.GetKind() == kindExporter {
		if status, ok := src.Object["status"].(map[string]any); ok {
			s := maps.Clone(status)
			delete(s, "endpoint")
			return s
		}
	}
	return src.Object["status"]
}

// The target API assigns UIDs. Only token subjects use the historical identity.
func (r *run) put(ctx context.Context, src *object, status bool) error {
	o := clean(src)
	refs, err := r.owners(ctx, src)
	if err != nil {
		return err
	}
	o.SetOwnerReferences(refs)
	current, err := r.get(ctx, o.GetKind(), o.GetName())
	create := apierrors.IsNotFound(err)
	if !create && err != nil {
		return err
	}
	if !create {
		if err := prepareUpdate(o, current); err != nil {
			return err
		}
	}
	if r.Verbose || (o.GetKind() == kindSecret && r.trustSecret(o.GetName())) {
		action := "Updating"
		if create {
			action = "Creating"
		}
		detail := ""
		if status {
			detail = " with status"
		}
		if owner := metav1.GetControllerOf(o); owner != nil {
			detail += fmt.Sprintf(" (owner: %s/%s)", owner.Kind, owner.Name)
		}
		r.log("%s %s/%s%s", action, o.GetKind(), o.GetName(), detail)
	}
	if create {
		err = r.c.Create(ctx, o)
	} else {
		err = r.c.Update(ctx, o)
	}
	if err != nil {
		if o.GetKind() == kindSecret {
			return fmt.Errorf("secret write failed (%s)", apierrors.ReasonForError(err))
		}
		return err
	}
	if status {
		if s := restoredStatus(src); s != nil {
			o.Object["status"] = s
		} else {
			delete(o.Object, "status")
		}
		return r.c.Status().Update(ctx, o)
	}
	return nil
}

func credential(s *object) bool {
	ref := metav1.GetControllerOf(s)
	return ref != nil && (ref.Kind == kindClient || ref.Kind == kindExporter)
}

func (r *run) validateResources() error {
	for _, kind := range []string{kindClient, kindExporter} {
		for _, o := range r.items[kind] {
			if o.GetUID() == "" && o.GetAnnotations()[migrated] == "" {
				return fmt.Errorf("%s/%s lacks migration identity", kind, o.GetName())
			}
			name := value(o, "status", "credential", "name")
			if name != "" {
				s := r.items.find(kindSecret, name)
				if s == nil || !metav1.IsControlledBy(s, o) {
					return fmt.Errorf("%s/%s missing or inconsistent credential %s", kind, o.GetName(), name)
				}
			}
			if name := value(o, "status", "leaseRef", "name"); name != "" {
				l := r.items.find(kindLease, name)
				if l == nil || value(l, "status", "exporterRef", "name") != o.GetName() {
					return fmt.Errorf("%s/%s inconsistent lease %s", kind, o.GetName(), name)
				}
			}
		}
	}
	for _, l := range r.items[kindLease] {
		name := value(l, "status", "exporterRef", "name")
		if name != "" {
			e := r.items.find(kindExporter, name)
			if e == nil || value(e, "status", "leaseRef", "name") != l.GetName() {
				return fmt.Errorf("lease %s inconsistent exporter %s", l.GetName(), name)
			}
		}
		if name := value(l, "spec", "clientRef", "name"); name != "" && r.items.find(kindClient, name) == nil {
			return fmt.Errorf("lease %s missing client %s", l.GetName(), name)
		}
	}
	for _, kind := range []string{kindSecret, kindClient, kindExporter, kindLease, kindExporterAccessPolicy, kindIssuer, kindCertificate} {
		for _, o := range r.items[kind] {
			for _, ref := range o.GetOwnerReferences() {
				if kind == kindLease && ref.Kind == kindExporter {
					continue
				}
				owner := r.items.find(ref.Kind, ref.Name)
				if owner == nil || owner.GetAPIVersion() != ref.APIVersion || owner.GetUID() != ref.UID {
					return fmt.Errorf("%s/%s inconsistent owner %s/%s", kind, o.GetName(), ref.Kind, ref.Name)
				}
			}
		}
	}
	return nil
}

func (r *run) resources(ctx context.Context) error {
	r.section("Restoring application state with services suspended")
	live, err := r.inventory(ctx, kindExporter, kindLease)
	if err != nil {
		return err
	}
	r.skipExporterSets(live)
	if err := r.protectLeases(live); err != nil {
		return err
	}
	for _, kind := range []string{kindClient, kindExporter, kindExporterAccessPolicy, kindSecret, kindLease} {
		if err := r.stopped(ctx); err != nil {
			return err
		}
		objects := r.items[kind]
		if kind == kindSecret {
			objects = nil
			for _, s := range r.items[kind] {
				if credential(s) {
					objects = append(objects, s)
				}
			}
		}
		label := map[string]string{kindClient: "Clients", kindExporter: "Exporters", kindExporterAccessPolicy: "Access policies", kindSecret: "Credential secrets", kindLease: "Leases"}[kind]
		if r.Verbose {
			r.section(label)
		}
		r.progress(label, 0, len(objects))
		var mu sync.Mutex
		completed := 0
		group, work := errgroup.WithContext(ctx)
		group.SetLimit(8)
		for _, o := range objects {
			if work.Err() != nil {
				break
			}
			group.Go(func() error {
				if err := r.put(work, o, kind != kindSecret && kind != kindExporterAccessPolicy); err != nil {
					return fmt.Errorf("%s/%s: %w", kind, o.GetName(), err)
				}
				mu.Lock()
				completed++
				r.progress(label, completed, len(objects))
				mu.Unlock()
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
	}
	return r.stopped(ctx)
}

const (
	legacyHash   = "jumpstarter.dev/legacy-token-hash"
	previousHash = "jumpstarter.dev/previous-token-hash"
)

func verifiedRotation(src, live *object) bool {
	current := value(live, "data", "token")
	if current == "" || current == value(src, "data", "token") {
		return false
	}
	token, err := base64.StdEncoding.DecodeString(value(src, "data", "token"))
	if err != nil || len(token) == 0 {
		return false
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(token))
	annotations := live.GetAnnotations()
	owner := metav1.GetControllerOf(src)
	return annotations[legacyHash] == hash || owner != nil && owner.Kind == kindExporter && annotations[previousHash] == hash
}

func verifyLease(src, live *object, suspended bool) error {
	if suspended && metav1.GetControllerOf(live) != nil {
		return fmt.Errorf("unexpected controller owner on Lease/%s", src.GetName())
	}
	if start := value(src, "status", "beginTime"); start != "" && start != value(live, "status", "beginTime") {
		return fmt.Errorf("beginTime changed on Lease/%s", src.GetName())
	}
	return nil
}

// Check the server's stored objects, including /status, before enabling reconciliation.
func (r *run) verifyResources(ctx context.Context, suspended bool) error {
	r.log("Verifying restored identities, credentials, ownership, leases and policies")
	kinds := []string{kindClient, kindExporter, kindLease, kindExporterAccessPolicy, kindSecret}
	live, err := r.inventory(ctx, kinds...)
	if err != nil {
		return err
	}
	var rotated int
	var changed []string
	for _, kind := range kinds {
		for _, src := range r.items[kind] {
			if kind == kindSecret && !credential(src) {
				continue
			}
			name := src.GetName()
			o := live.find(kind, name)
			if o == nil {
				return fmt.Errorf("missing restored %s/%s", kind, name)
			}
			switch kind {
			case kindClient, kindExporter:
				if o.GetAnnotations()[migrated] != clean(src).GetAnnotations()[migrated] {
					return fmt.Errorf("migration identity changed on %s/%s", kind, name)
				}
			case kindSecret:
				if err := live.checkCredential(src, o); err != nil {
					return err
				}
				if !reflect.DeepEqual(o.Object["data"], src.Object["data"]) {
					if !suspended && verifiedRotation(src, o) {
						rotated++
					} else {
						changed = append(changed, "Secret/"+name)
					}
				}
			case kindExporterAccessPolicy:
				if !reflect.DeepEqual(o.Object["spec"], src.Object["spec"]) {
					return fmt.Errorf("spec differs from backup for %s/%s", kind, name)
				}
			case kindLease:
				if err := verifyLease(src, o, suspended); err != nil {
					return err
				}
			}
			if suspended && (kind == kindClient || kind == kindExporter || kind == kindLease) && !reflect.DeepEqual(o.Object["status"], restoredStatus(src)) {
				return fmt.Errorf("status differs from backup for %s/%s", kind, name)
			}
		}
	}
	if rotated > 0 {
		r.log("Verified token hashes for %d rotated credentials", rotated)
	}
	if len(changed) > 0 {
		return fmt.Errorf("credential verification: unexpected token changes in %s", strings.Join(changed, ", "))
	}
	return nil
}

// Only compare explicit API hosts. Named destinations, in-cluster aliases
// and local proxies may still point to the target.
func clusterHost(server string) string {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.Trim(u.Path, "/") != "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if !strings.Contains(host, ".") || net.ParseIP(host) != nil || host == "kubernetes.default" || strings.HasPrefix(host, "kubernetes.default.svc") {
		return ""
	}
	// OpenShift exposes the same API through internal and external DNS.
	if domain, ok := strings.CutPrefix(host, "api-int."); ok {
		return "api." + domain
	}
	return host
}

func (r *run) checkGitOps(ctx context.Context, js *object) error {
	apps, err := r.list(ctx, "Application")
	if err != nil {
		if meta.IsNoMatchError(err) {
			r.log("Argo CD Application API not installed; skipping sync checks")
			return nil
		}
		return fmt.Errorf("cannot verify Argo CD applications: %w", err)
	}
	tracking, _, _ := strings.Cut(js.GetAnnotations()["argocd.argoproj.io/tracking-id"], ":")
	found := tracking == ""
	target := clusterHost(r.Server)
	for _, app := range apps {
		dest := clusterHost(value(&app, "spec", "destination", "server"))
		if target != "" && dest != "" && dest != target && value(&app, "spec", "destination", "name") == "" {
			continue
		}
		// Argo CD prefixes Applications outside its own namespace.
		matches := tracking == app.GetName() || tracking == app.GetNamespace()+"_"+app.GetName()
		found = found || matches
		resources, _, _ := unstructured.NestedSlice(app.Object, "status", "resources")
		for _, item := range resources {
			m, _ := item.(map[string]any)
			kind, _ := m["kind"].(string)
			name, _ := m["name"].(string)
			if m["namespace"] == r.Namespace && (r.items.find(kind, name) != nil || kind == kindJumpstarter) {
				matches = true
			}
		}
		if !matches {
			continue
		}
		auto, ok, _ := unstructured.NestedMap(app.Object, "spec", "syncPolicy", "automated")
		if (ok && auto["enabled"] != false) || value(&app, "status", "operationState", "phase") == "Running" {
			return fmt.Errorf("disable auto-sync/self-healing and finish any sync for Argo CD Application %s/%s", app.GetNamespace(), app.GetName())
		}
	}
	if !found {
		return fmt.Errorf("cannot verify managing Argo CD Application %s", tracking)
	}
	return nil
}
