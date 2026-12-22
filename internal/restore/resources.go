package restore

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"reflect"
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
		ref.UID = owner.GetUID()
		refs = append(refs, ref)
	}
	return refs, nil
}

// The target API assigns UIDs. Only token subjects use the historical identity.
func (r *run) put(ctx context.Context, src *object, status bool) error {
	o := clean(src)
	refs, err := r.owners(ctx, src)
	if err != nil {
		return err
	}
	current, err := r.get(ctx, o.GetKind(), o.GetName())
	create := apierrors.IsNotFound(err)
	if !create && err != nil {
		return err
	}
	if !create {
		if current.GetDeletionTimestamp() != nil {
			return fmt.Errorf("target is terminating")
		}
		o.SetUID(current.GetUID())
		o.SetResourceVersion(current.GetResourceVersion())
		o.SetFinalizers(current.GetFinalizers())
		if len(refs) == 0 && o.GetKind() == kindSecret {
			refs = current.GetOwnerReferences()
		}
		if tracking := current.GetAnnotations()["argocd.argoproj.io/tracking-id"]; tracking != "" {
			a := o.GetAnnotations()
			if a == nil {
				a = map[string]string{}
			}
			a["argocd.argoproj.io/tracking-id"] = tracking
			o.SetAnnotations(a)
		}
	}
	o.SetOwnerReferences(refs)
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
		if s, ok := src.Object["status"]; ok {
			o.Object["status"] = s
		} else {
			delete(o.Object, "status")
		}
		return r.c.Status().Update(ctx, o)
	}
	return nil
}

func (r *run) credential(s *object) bool {
	for _, ref := range s.GetOwnerReferences() {
		if ref.Kind == kindClient || ref.Kind == kindExporter {
			return true
		}
	}
	return false
}

func (r *run) validate() error {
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
			if kind == kindSecret && !r.credential(o) && !r.trustSecret(o.GetName()) {
				continue
			}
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
	return r.validateTrust()
}

func (r *run) resources(ctx context.Context) error {
	r.section("Restoring application state with services suspended")
	if err := r.verifyTrust(ctx); err != nil {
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
				if r.credential(s) {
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

const legacyHash = "jumpstarter.dev/legacy-token-hash"

func retainedAsLegacy(src, live *object) bool {
	current := value(live, "data", "token")
	if current == "" || current == value(src, "data", "token") {
		return false
	}
	token, err := base64.StdEncoding.DecodeString(value(src, "data", "token"))
	return err == nil && len(token) > 0 && live.GetAnnotations()[legacyHash] == fmt.Sprintf("%x", sha256.Sum256(token))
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
	r.log("Verifying restored identities, credentials, ownership and leases")
	live := inventory{}
	var rotated, changed int
	for _, kind := range []string{kindClient, kindExporter, kindLease, kindExporterAccessPolicy, kindSecret} {
		list, err := r.list(ctx, kind)
		if err != nil {
			return err
		}
		for i := range list {
			live[kind] = append(live[kind], &list[i])
		}
		for _, src := range r.items[kind] {
			if kind == kindSecret && !r.credential(src) {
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
				if !reflect.DeepEqual(o.Object["data"], src.Object["data"]) {
					if !suspended && retainedAsLegacy(src, o) {
						rotated++
					} else {
						changed++
					}
				}
				for _, ref := range src.GetOwnerReferences() {
					if ref.Kind == kindClient || ref.Kind == kindExporter {
						owner := live.find(ref.Kind, ref.Name)
						if owner == nil || !metav1.IsControlledBy(o, owner) {
							return fmt.Errorf("wrong owner on Secret/%s", name)
						}
					}
				}
			case kindLease:
				if err := verifyLease(src, o, suspended); err != nil {
					return err
				}
			}
			if suspended && (kind == kindClient || kind == kindExporter || kind == kindLease) && !reflect.DeepEqual(o.Object["status"], src.Object["status"]) {
				return fmt.Errorf("status differs from backup for %s/%s", kind, name)
			}
		}
	}
	if rotated > 0 {
		r.log("Verified legacy token hashes for %d rotated credentials", rotated)
	}
	if changed > 0 {
		return fmt.Errorf("credential verification: %d unexpected token changes", changed)
	}
	return nil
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
	tracking := strings.Split(js.GetAnnotations()["argocd.argoproj.io/tracking-id"], ":")[0]
	found := tracking == ""
	for _, app := range apps {
		matches := tracking == app.GetName()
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
