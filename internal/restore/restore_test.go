package restore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"testing"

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
	if retainedAsLegacy(secret, live) {
		t.Fatal("accepted stale legacy hash")
	}
	// SHA-256 of the decoded backup token "abc".
	live.SetAnnotations(map[string]string{legacyHash: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"})
	if !retainedAsLegacy(secret, live) {
		t.Fatal("rejected verified rotation")
	}
	delete(live.Object, "data")
	if retainedAsLegacy(secret, live) {
		t.Fatal("accepted missing replacement token")
	}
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
		name      string
		automated map[string]any
		block     bool
	}{
		{"managed", map[string]any{}, true},
		{"managed", map[string]any{"selfHeal": true}, true},
		{"managed", map[string]any{"enabled": false}, false},
		{"missing", nil, true},
	} {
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

func TestCheckpointKeepsOriginalCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.yaml")
	r := run{Options: Options{StateFile: path, State: State{Context: "lab", Server: "server", Namespace: "lab", NamespaceUID: "uid", Path: "backup", Digest: "hash", Controller: 1, Routers: 2, Next: "prepare"}}}
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	second := run{Options: Options{StateFile: path}}
	if err := second.save(); err == nil {
		t.Fatal("overwrote original counts")
	}
	r.Next = "resources"
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	s, err := ReadState(path)
	if err != nil || s != r.State {
		t.Fatalf("resume: %+v %v", s, err)
	}
	r.Next = "done"
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	if err := second.save(); err != nil {
		t.Fatalf("could not reuse checkpoint path after completion: %v", err)
	}
}
