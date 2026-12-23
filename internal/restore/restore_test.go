package restore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestRestoreProgress(t *testing.T) {
	var out bytes.Buffer
	r := run{out: &out}
	r.progress("Clients", 1, 4)
	r.progress("Clients", 4, 4)
	if out.String() != "    Clients: 4/4 (100%)\n" {
		t.Fatalf("redirected output: %q", out.String())
	}
	out.Reset()
	r.Progress = true
	r.progress("Clients", 1, 4)
	r.progress("Clients", 4, 4)
	if !bytes.Contains(out.Bytes(), []byte("25%  1/4\r")) || !bytes.HasSuffix(out.Bytes(), []byte("100%  4/4\n")) {
		t.Fatalf("interactive output: %q", out.String())
	}
}

func TestEndpointProgress(t *testing.T) {
	dep := blank("Deployment", "jumpstarter-controller", "lab")
	env := []any{map[string]any{"name": "GRPC_ENDPOINT", "value": "target:443"}}
	if err := unstructured.SetNestedSlice(dep.Object, []any{map[string]any{"env": env}}, "spec", "template", "spec", "containers"); err != nil {
		t.Fatal(err)
	}
	src := blank("Exporter", "board", "lab")
	src.Object["status"] = map[string]any{"endpoint": "source:443"}
	live := src.DeepCopy()
	live.Object["status"] = map[string]any{"endpoint": "target:443"}
	var out bytes.Buffer
	r := run{name: "jumpstarter", out: &out, items: inventory{"Exporter": {src}}, c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(dep, live).Build()}
	r.Namespace = "lab"
	if err := r.reconciled(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out.Bytes(), []byte("source:443 → target:443")) || !bytes.Contains(out.Bytes(), []byte("endpoints match target:443")) {
		t.Fatalf("missing endpoint reconciliation details: %s", out.String())
	}
}

func TestSignerMigration(t *testing.T) {
	secret := blank("Secret", "board-exporter", "lab")
	secret.Object["data"] = map[string]any{"token": "YWJj"}
	secret.SetAnnotations(map[string]string{legacyHash: "existing"})
	live := secret.DeepCopy()
	live.Object["data"] = map[string]any{"token": "bmV3"}
	if verifiedRotation(secret, live) {
		t.Fatal("accepted stale legacy hash")
	}
	// SHA-256 of the decoded backup token "abc".
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	live.SetAnnotations(map[string]string{legacyHash: hash})
	require.True(t, verifiedRotation(secret, live))
	live.SetAnnotations(map[string]string{previousHash: hash})
	user := blank(kindClient, "user", "lab")
	secret.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(user, user.GroupVersionKind())})
	require.False(t, verifiedRotation(secret, live), "only exporters self-renew")
	exporter := blank(kindExporter, "board", "lab")
	secret.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(exporter, exporter.GroupVersionKind())})
	require.True(t, verifiedRotation(secret, live))
	delete(live.Object, "data")
	require.False(t, verifiedRotation(secret, live), "missing replacement token")
}

func TestGitOpsGuard(t *testing.T) {
	js := blank("Jumpstarter", "jumpstarter", "lab")
	js.SetAnnotations(map[string]string{"argocd.argoproj.io/tracking-id": "managed:operator.jumpstarter.dev/Jumpstarter:lab/jumpstarter"})
	for _, listErr := range []error{&meta.NoKindMatchError{}, os.ErrPermission} {
		r := run{c: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return listErr
			},
		}).Build()}
		if err := r.checkGitOps(t.Context(), js); (err != nil) != (listErr == os.ErrPermission) {
			t.Fatalf("unexpected decision for list error %v: %v", listErr, err)
		}
	}
	for _, tc := range []struct {
		tracking  string
		name      string
		automated map[string]any
		block     bool
	}{
		{"managed", "managed", map[string]any{}, true},
		{"managed", "managed", map[string]any{"selfHeal": true}, true},
		{"managed", "managed", map[string]any{"enabled": false}, false},
		{"argocd_managed", "managed", nil, false},
		{"argocd_managed", "managed", map[string]any{}, true},
		{"other_managed", "managed", nil, true},
		{"managed", "missing", nil, true},
	} {
		js.SetAnnotations(map[string]string{"argocd.argoproj.io/tracking-id": tc.tracking + ":operator.jumpstarter.dev/Jumpstarter:lab/jumpstarter"})
		app := blank("Application", tc.name, "argocd")
		if tc.automated != nil {
			if err := unstructured.SetNestedMap(app.Object, tc.automated, "spec", "syncPolicy", "automated"); err != nil {
				t.Fatal(err)
			}
		}
		r := run{c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(app).Build()}
		r.Namespace = "lab"
		if err := r.checkGitOps(t.Context(), js); (err != nil) != tc.block {
			t.Fatalf("unexpected decision for %+v: %v", tc, err)
		}
	}
}

func TestGitOpsDestinations(t *testing.T) {
	js := blank(kindJumpstarter, "js", "lab")
	// Without a tracking ID the resource list is the only evidence of management.
	for _, dest := range []map[string]any{
		{"server": "https://proxy.lab.example:6443"},
		{"server": "https://api-int.lab.example:6443"},
		{"server": "https://kubernetes.default.svc"},
		{"name": "alias"},
	} {
		app := blank("Application", "managed", "argocd")
		app.Object["spec"] = map[string]any{
			"destination": dest,
			"syncPolicy":  map[string]any{"automated": map[string]any{}},
		}
		app.Object["status"] = map[string]any{"resources": []any{map[string]any{"kind": kindJumpstarter, "namespace": "lab", "name": "js"}}}
		r := run{c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(app).Build()}
		r.Namespace, r.Server = "lab", "https://api.lab.example:6443"
		require.ErrorContains(t, r.checkGitOps(t.Context(), js), "disable auto-sync", "%+v", dest)
	}
}

func ownedBy(kind, name string, owner *object) *object {
	o := blank(kind, name, "lab")
	o.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(owner, owner.GroupVersionKind())})
	return o
}

func TestSuspensionBlockers(t *testing.T) {
	js := blank(kindJumpstarter, "js", "lab")
	js.SetUID("live")
	js.SetAnnotations(map[string]string{restoreReplicas: `{"controller":1,"routers":1,"attempt":"test"}`})
	require.NoError(t, setReplicas(js, 0, 0))
	dep := ownedBy("Deployment", "js-controller", js)
	dep.Object["spec"] = map[string]any{"replicas": int64(0)}
	pod := func(name, phase string) *object {
		p := blank("Pod", name, "lab")
		p.Object["status"] = map[string]any{"phase": phase}
		return p
	}
	builder := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(js, dep,
		pod("js-controller-old", "Failed"), pod("js-router-0-old", "Succeeded"), pod("other", "Running"))
	r := run{js: js, name: "js", c: builder.Build()}
	r.Namespace = "lab"
	require.NoError(t, r.stopped(t.Context()))
	r.c = builder.WithObjects(pod("js-controller-a", "Running"), pod("js-router-0-b", "Pending"),
		pod("js-controller-c", "Unknown")).Build()
	err := r.stopped(t.Context())
	require.ErrorContains(t, err, "Pod/js-controller-a (Running)")
	require.ErrorContains(t, err, "Pod/js-router-0-b (Pending)")
	require.ErrorContains(t, err, "Pod/js-controller-c (Unknown)")
	require.NotContains(t, err.Error(), "old")
}

func TestSkipExporterSets(t *testing.T) {
	ctx := t.Context()
	set := blank("ExporterSet", "qemu", "lab")
	set.SetAPIVersion("virtualtarget.jumpstarter.dev/v1alpha1")
	set.SetUID("pool")
	member := ownedBy(kindExporter, "board-2", set)
	member.SetUID("ephemeral")
	member.Object["status"] = map[string]any{"leaseRef": map[string]any{"name": "assigned"}}
	assigned := blank(kindLease, "assigned", "lab")
	assigned.Object["status"] = map[string]any{"exporterRef": map[string]any{"name": member.GetName()}}
	pinned := blank(kindLease, "pinned", "lab")
	pinned.Object["spec"] = map[string]any{"exporterRef": map[string]any{"name": "target-member"}}
	pending := blank(kindLease, "pending", "lab")
	pending.Object["status"] = map[string]any{"exporterSetRef": map[string]any{"name": set.GetName()}}
	selector := blank(kindLease, "selector", "lab")
	selector.Object["spec"] = map[string]any{"selector": map[string]any{"matchLabels": map[string]any{exporterSetLabel: "qemu"}}}
	liveMember := ownedBy(kindExporter, "target-member", set)
	standalone := blank(kindExporter, "board-1", "lab")
	standalone.SetUID("standalone")
	standalone.Object["status"] = map[string]any{"leaseRef": map[string]any{"name": "keep"}}
	keep := ownedBy(kindLease, "keep", standalone)
	keep.Object["status"] = map[string]any{"exporterRef": map[string]any{"name": standalone.GetName()}}
	credential := ownedBy(kindSecret, "board-1-exporter", standalone)
	js := blank(kindJumpstarter, "js", "lab")
	js.SetUID("target")
	dep := ownedBy("Deployment", "js-controller", js)
	dep.Object["spec"] = map[string]any{"replicas": int64(0)}
	existing := blank(kindExporter, "board-1", "lab")
	existing.SetUID("target-board")
	r := run{name: "js", out: &bytes.Buffer{}, items: inventory{
		kindExporter: {member, standalone, blank(kindExporter, "target-member", "lab")},
		kindSecret:   {ownedBy(kindSecret, "token", member), credential, ownedBy(kindSecret, "config", member)},
		kindLease:    {assigned, pinned, pending, selector, ownedBy(kindLease, "by-owner", member), keep},
	}, c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithStatusSubresource(existing, keep).
		WithObjects(blank("Namespace", "lab", ""), js, dep, existing, liveMember).Build()}
	r.Namespace = "lab"
	r.IncludeUnassignedLeases = true
	require.NoError(t, r.loadTarget(ctx))
	require.NoError(t, r.planResources(ctx))
	require.Equal(t, []*object{standalone}, r.items[kindExporter])
	require.Equal(t, []*object{credential}, r.items[kindSecret])
	require.Equal(t, []*object{keep}, r.items[kindLease])
	require.NoError(t, r.suspend(ctx))
	require.NoError(t, r.resources(ctx))
	require.NoError(t, r.verifyResources(ctx, true))
	live, err := r.inventory(ctx, kindExporter, kindSecret, kindLease)
	require.NoError(t, err)
	require.Len(t, live[kindExporter], 2)
	require.Equal(t, liveMember.GetOwnerReferences(), live.find(kindExporter, "target-member").GetOwnerReferences())
	require.Len(t, live[kindSecret], 1)
	require.Len(t, live[kindLease], 1)

	// A missing owner outside the skipped set is still an invalid backup.
	r.items[kindSecret] = append(r.items[kindSecret], ownedBy(kindSecret, "orphan", blank(kindExporter, "missing", "lab")))
	require.ErrorContains(t, r.validateResources(), "inconsistent owner Exporter/missing")
}

func TestUnassignedLeases(t *testing.T) {
	expression := func(name, op string) *object {
		l := blank(kindLease, name, "lab")
		expr := map[string]any{"key": exporterSetLabel, "operator": op}
		if op == "In" || op == "NotIn" {
			expr["values"] = []any{"qemu"}
		}
		l.Object["spec"] = map[string]any{"selector": map[string]any{"matchExpressions": []any{expr}}}
		return l
	}
	pinned := blank(kindLease, "pinned", "lab")
	pinned.Object["spec"] = map[string]any{"exporterRef": map[string]any{"name": "board"}}
	ordinary := blank(kindLease, "waiting", "lab")
	ordinary.Object["spec"] = map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"arch": "arm"}}}
	notIn := expression("not-in", "NotIn")
	absent := expression("standalone", "DoesNotExist")
	exporter := blank(kindExporter, "board", "lab")
	exporter.SetUID("source")
	exporter.Object["status"] = map[string]any{"leaseRef": map[string]any{"name": "active"}}
	assigned := assignedLease("active", "board", false)
	for _, include := range []bool{false, true} {
		r := run{items: inventory{
			kindExporter: {exporter},
			kindLease:    {assigned, ordinary, pinned, expression("set", "In"), expression("any-set", "Exists"), notIn, absent},
		}, c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()}
		r.Namespace, r.IncludeUnassignedLeases = "lab", include
		require.NoError(t, r.planResources(t.Context()))
		if include {
			require.Equal(t, []*object{assigned, ordinary, pinned, notIn, absent}, r.items[kindLease])
		} else {
			require.Equal(t, []*object{assigned}, r.items[kindLease])
		}
	}
}

func assignedLease(name, board string, ended bool) *object {
	l := blank(kindLease, name, "lab")
	l.Object["status"] = map[string]any{"exporterRef": map[string]any{"name": board}, "ended": ended}
	return l
}

func TestKeepActiveTargetLease(t *testing.T) {
	existing := assignedLease("same", "other", false)
	ended := assignedLease("finished", "free", true)
	active := assignedLease("in-use", "board", false)
	exporter := blank(kindExporter, "board", "lab")
	exporter.Object["status"] = map[string]any{
		"leaseRef":   map[string]any{"name": "obsolete"},
		"leaseHooks": map[string]any{"leaseUID": "obsolete"},
	}
	pinned := blank(kindLease, "pinned", "lab")
	pinned.Object["spec"] = map[string]any{"exporterRef": map[string]any{"name": "board"}}
	free := assignedLease("available", "free", false)
	target := blank(kindExporter, "board", "lab")
	target.Object["status"] = map[string]any{"leaseHooks": map[string]any{"leaseUID": "running"}}
	r := run{items: inventory{
		kindExporter: {exporter},
		kindLease:    {assignedLease("obsolete", "board", false), existing, pinned, free},
	}}
	require.NoError(t, r.protectLeases(inventory{kindLease: {active, ended, existing}, kindExporter: {target}}))
	require.Equal(t, []*object{existing, free}, r.items[kindLease])
	require.Equal(t, "in-use", value(exporter, "status", "leaseRef", "name"))
	require.Equal(t, "running", value(exporter, "status", "leaseHooks", "leaseUID"))
}

func TestProtectReassignedAndReleasedLeases(t *testing.T) {
	a, b, c := blank(kindExporter, "a", "lab"), blank(kindExporter, "b", "lab"), blank(kindExporter, "c", "lab")
	a.Object["status"] = map[string]any{"leaseRef": map[string]any{"name": "incoming"}}
	b.Object["status"] = map[string]any{"leaseRef": map[string]any{"name": "moved"}}
	c.Object["status"] = map[string]any{"leaseRef": map[string]any{"name": "ended"}}
	target := blank(kindExporter, "a", "lab")
	target.Object["status"] = map[string]any{"leaseHooks": map[string]any{"leaseUID": "still-active"}}
	r := run{items: inventory{
		kindExporter: {a, b, c},
		kindLease:    {assignedLease("moved", "b", false), assignedLease("incoming", "a", false), assignedLease("ended", "c", false)},
	}}
	live := inventory{
		kindExporter: {target},
		kindLease:    {assignedLease("moved", "a", false), assignedLease("busy", "b", false), assignedLease("ended", "c", true)},
	}
	for range 2 {
		require.NoError(t, r.protectLeases(live))
		require.Empty(t, r.items[kindLease])
		require.Equal(t, "moved", value(a, "status", "leaseRef", "name"))
		require.Equal(t, "still-active", value(a, "status", "leaseHooks", "leaseUID"))
		require.Equal(t, "busy", value(b, "status", "leaseRef", "name"))
		require.Empty(t, value(c, "status", "leaseRef", "name"))
	}
}

func TestRestoreClearsEndpointBeforeReconciliation(t *testing.T) {
	for _, kind := range []string{kindClient, kindExporter} {
		src := blank(kind, "board", "lab")
		src.SetUID("source")
		src.Object["status"] = map[string]any{"endpoint": "same:443", "credential": map[string]any{"name": "keep"}}
		existing := src.DeepCopy()
		existing.SetUID("target")
		r := run{items: inventory{kind: {src}}, c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).
			WithStatusSubresource(existing).WithObjects(existing).Build()}
		r.Namespace = "lab"
		require.NoError(t, r.put(t.Context(), src, true))
		got, err := r.get(t.Context(), kind, "board")
		require.NoError(t, err)
		require.Empty(t, value(got, "status", "endpoint"))
		require.Equal(t, "keep", value(got, "status", "credential", "name"))
		require.Equal(t, "same:443", value(src, "status", "endpoint"))
		require.NoError(t, r.verifyResources(t.Context(), true))
	}
}

func TestCredentialChecks(t *testing.T) {
	ctx := t.Context()
	src := blank(kindExporter, "board", "lab")
	src.SetUID("source")
	target := clean(src)
	target.SetUID("target")
	token := ownedBy(kindSecret, "board-exporter", src)
	token.Object["data"] = map[string]any{"token": "YWJj"}
	other := ownedBy(kindSecret, "board-exporter", src) // stale UID
	other.Object["data"] = map[string]any{"token": "bmV3"}
	r := run{items: inventory{kindExporter: {src}, kindSecret: {token}},
		c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(target, other).Build()}
	r.Namespace = "lab"
	require.ErrorContains(t, r.planResources(ctx), "wrong owner on Secret/board-exporter")
	require.ErrorContains(t, r.put(ctx, token, false), "wrong owner on Secret/board-exporter")
	current, err := r.get(ctx, kindSecret, token.GetName())
	require.NoError(t, err)
	require.Equal(t, "bmV3", value(current, "data", "token"))
	current.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(target, target.GroupVersionKind())})
	current.SetAnnotations(map[string]string{previousHash: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"})
	require.NoError(t, r.c.Update(ctx, current))
	require.NoError(t, r.planResources(ctx))
	require.ErrorContains(t, r.verifyResources(ctx, true), "Secret/board-exporter")
	require.NoError(t, r.verifyResources(ctx, false))
}

func TestPolicyRulesVerified(t *testing.T) {
	policy := blank(kindExporterAccessPolicy, "users", "lab")
	target := policy.DeepCopy()
	target.Object["spec"] = map[string]any{"policies": []any{map[string]any{"spotAccess": true}}}
	r := run{items: inventory{kindExporterAccessPolicy: {policy}},
		c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(target).Build()}
	r.Namespace = "lab"
	require.ErrorContains(t, r.verifyResources(t.Context(), true), "spec differs")

	js := blank(kindJumpstarter, "js", "lab")
	js.SetAnnotations(map[string]string{restoreReplicas: "new attempt"})
	require.NoError(t, r.c.Create(t.Context(), js))
	r.name, r.js = "js", js.DeepCopy()
	r.js.SetAnnotations(map[string]string{restoreReplicas: "old attempt"})
	require.ErrorContains(t, r.put(t.Context(), policy, false), "restore attempt changed")
}

func TestIdentityAndOwnership(t *testing.T) {
	exporter := blank("Exporter", "board", "lab")
	exporter.SetUID("source")
	exporter.SetResourceVersion("123")
	exporter.Object["status"] = map[string]any{"endpoint": "old"}
	copy := clean(exporter)
	if copy.GetAnnotations()[migrated] != "source" || copy.GetUID() != "" || copy.GetResourceVersion() != "" || copy.Object["status"] != nil {
		t.Fatal("migration did not separate identity from API metadata")
	}
	copy.SetUID("target")
	if clean(copy).GetAnnotations()[migrated] != "source" {
		t.Fatal("second migration changed identity")
	}
	r := run{c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(copy).Build()}
	r.Namespace = "lab"
	owner := *metav1.NewControllerRef(exporter, exporter.GroupVersionKind())
	for _, kind := range []string{"Secret", "Lease"} {
		o := blank(kind, "test", "lab")
		o.SetOwnerReferences([]metav1.OwnerReference{owner})
		refs, err := r.owners(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "Lease" && len(refs) != 0 {
			t.Fatal("lease would be garbage collected")
		}
		if kind == "Secret" && (len(refs) != 1 || refs[0].UID != types.UID("target") || !*refs[0].Controller) {
			t.Fatal("stale credential owner")
		}
	}
}

func TestRestoreExistingLease(t *testing.T) {
	lease := blank("Lease", "assigned", "lab")
	lease.SetUID("target-lease")
	lease.SetOwnerReferences([]metav1.OwnerReference{{Kind: "Exporter", Name: "board", UID: "target-board"}})
	lease.Object["status"] = map[string]any{"ended": true}
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithStatusSubresource(lease).WithObjects(lease).Build()
	r := run{c: c}
	r.Namespace = "lab"
	src := lease.DeepCopy()
	src.SetUID("source-lease")
	src.Object["status"] = map[string]any{"beginTime": "2026-12-21T15:03:26Z", "ended": false}
	for range 2 {
		if err := r.put(t.Context(), src, true); err != nil {
			t.Fatal(err)
		}
		got, err := r.get(t.Context(), "Lease", "assigned")
		if err != nil {
			t.Fatal(err)
		}
		if got.GetUID() != "target-lease" || len(got.GetOwnerReferences()) != 0 || value(got, "status", "beginTime") != "2026-12-21T15:03:26Z" {
			t.Fatalf("bad lease on replay: %+v", got)
		}
	}
}

func TestArchive(t *testing.T) {
	for _, path := range []string{"snapshot/lab/clients.yaml", "../lab/clients.yaml", "/lab/clients.yaml", "snapshot/../clients.yaml"} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		w := tar.NewWriter(gz)
		if err := w.WriteHeader(&tar.Header{Name: path, Size: 2, Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("{}")); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		b, err := unpack(&buf)
		if path != "snapshot/lab/clients.yaml" {
			if err == nil {
				t.Fatalf("accepted %q", path)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(t.TempDir(), "backup")
		if err := b.Extract(dir); err != nil {
			t.Fatal(err)
		}
		if err := b.Extract(dir); err == nil {
			t.Fatal("overwrote extracted backup")
		}
		info, err := os.Stat(filepath.Join(dir, path))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("extracted file permissions")
		}
	}
}

func TestOpenEncryptedBackup(t *testing.T) {
	dir := t.TempDir()
	path, key := filepath.Join(dir, "backup.enc"), filepath.Join(dir, "passphrase")
	require.NoError(t, os.WriteFile(key, []byte("test backup\nignored\n"), 0600))
	// OpenSSL enc -aes-256-cbc -salt -pbkdf2 -iter 100000 with 8- and
	// 16-byte salts, encrypting a tar.gz with a single clients.yaml file.
	for _, encoded := range []string{
		"U2FsdGVkX18bgKI9eBaxl9WH7P9wsLrW+bO8cm3L0PDPjvIYCW7wXusL3cJ84GwHDM1JIU1W2v9mISNG2OacJzBuu6u560PL" +
			"6WlWS1GfRBP9+nJSxIQuKhEKOfy87/4g9QMdjosb6+/bzh8jwOyDBdpO5Tq22OXb7PWi+VJlhmBEeiaHvTr4Px5iaerESoKs",
		"U2FsdGVkX19+F+KbK9sDm0x8n8EF+zOJOeIVMTpP3nO59Y30WOeU4h2qqUo2eGazgw4JULspgexCbdn3pppsMHBfq4w/N27I" +
			"kGbZhNLhfq6KhWFrC+GQF9bBJ0zS5nphbMUZanjfj2IiGnsjJ4A5G1pbmhngJDL+5RNIHcT29GqFy+716FUIoPdcmZbaR5h4fNAcG9jqeWA=",
	} {
		data, err := base64.StdEncoding.DecodeString(encoded)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
		b, err := Open(path, key)
		require.NoError(t, err)
		require.Equal(t, "{}", string(b["snapshot/lab/clients.yaml"]))
		_, err = decrypt(data[:len(data)-1], key)
		require.Error(t, err)
	}
	_, err := Open(path, key+".missing")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "passphrase.missing")
	require.NoError(t, os.WriteFile(key, []byte("wrong"), 0600))
	_, err = Open(path, key)
	require.ErrorContains(t, err, "decryption failed")
}

func TestRetryKeepsOriginalCounts(t *testing.T) {
	ctx := t.Context()
	for _, existing := range []bool{false, true} {
		ns := blank("Namespace", "lab", "")
		src := blank(kindJumpstarter, "js", "lab")
		src.SetUID("source")
		require.NoError(t, setReplicas(src, 1, 2))
		builder := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(ns)
		controller, routers := int64(1), int64(2)
		if existing {
			js := src.DeepCopy()
			js.SetUID("live")
			controller, routers = 0, 4 // preserve an intentionally suspended controller
			require.NoError(t, setReplicas(js, controller, routers))
			builder.WithObjects(js)
		}
		c := builder.Build()
		load := func() *run {
			r := &run{c: c, items: inventory{kindJumpstarter: {src}}, name: "js"}
			r.Namespace = "lab"
			require.NoError(t, r.loadTarget(ctx))
			require.Equal(t, controller, r.Controller)
			require.Equal(t, routers, r.Routers)
			return r
		}
		first, stale := load(), load()
		require.NoError(t, first.suspend(ctx))
		require.Error(t, stale.suspend(ctx), "two confirmations based on the same preflight")
		js, err := first.currentTarget(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, js.GetAnnotations()[restoreReplicas])
		require.Zero(t, replicas(js, "controller", -1))
		require.Zero(t, replicas(js, "routers", -1))
		require.NoError(t, first.scale(ctx, js, 0, routers, js.GetAnnotations()[restoreReplicas]))

		// Interrupt after routers start and retry from a new process.
		retry := load()
		require.NoError(t, retry.suspend(ctx))
		_, err = first.currentTarget(ctx)
		require.ErrorContains(t, err, "restore attempt changed")
		js, err = retry.currentTarget(ctx)
		require.NoError(t, err)
		require.NoError(t, retry.scale(ctx, js, retry.Controller, retry.Routers, ""))
		done := load()
		require.NotContains(t, done.js.GetAnnotations(), restoreReplicas)
	}
}

func TestRejectInvalidSuspension(t *testing.T) {
	for _, tc := range []struct {
		marker     string
		controller int64
		want       string
	}{
		{`{`, 0, "invalid jumpstarter.dev/restore-replicas"},
		{`{"controller":0}`, 0, "invalid restore replica counts"},
		{`{"controller":1,"routers":-1}`, 0, "invalid restore replica counts"},
		{`{"controller":1,"routers":3}`, 1, "replicas changed"},
	} {
		js := blank(kindJumpstarter, "js", "lab")
		js.SetAnnotations(map[string]string{restoreReplicas: tc.marker})
		require.NoError(t, setReplicas(js, tc.controller, 0))
		r := run{name: "js", c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(blank("Namespace", "lab", ""), js).Build()}
		r.Namespace = "lab"
		require.ErrorContains(t, r.loadTarget(t.Context()), tc.want)
	}
}

func TestRejectReplacementJumpstarter(t *testing.T) {
	original := blank(kindJumpstarter, "js", "lab")
	original.SetUID("original")
	replacement := original.DeepCopy()
	replacement.SetUID("replacement")
	r := run{name: "js", js: original, c: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(replacement).Build()}
	r.Namespace = "lab"
	_, err := r.currentTarget(t.Context())
	require.ErrorContains(t, err, "target Jumpstarter")
}

func TestDeploymentReadiness(t *testing.T) {
	d := blank("Deployment", "js-controller", "lab")
	d.SetGeneration(2)
	d.Object["spec"] = map[string]any{"replicas": int64(2)}
	status := map[string]any{"observedGeneration": int64(2), "replicas": int64(2), "readyReplicas": int64(2), "updatedReplicas": int64(2)}
	d.Object["status"] = status
	require.True(t, deploymentReady(d, 2))
	require.False(t, deploymentReady(d, 3))
	for k := range status {
		status[k] = int64(1)
		require.False(t, deploymentReady(d, 2), "stale %s", k)
		status[k] = int64(2)
	}
}
