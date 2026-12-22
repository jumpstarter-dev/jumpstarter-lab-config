// Package restore restores one Jumpstarter namespace through its operator.
package restore

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

type State struct {
	Context      string `json:"context"`
	Server       string `json:"server"`
	Namespace    string `json:"namespace"`
	NamespaceUID string `json:"namespaceUID"`
	Path         string `json:"path"`
	Digest       string `json:"sha256"`
	Existed      bool   `json:"existed"`
	Controller   int64  `json:"controllerReplicas"`
	Routers      int64  `json:"routerReplicas"`
	Next         string `json:"next"`
}

type Options struct {
	State
	StateFile, Phase string
	DryRun, Resume   bool
}

type run struct {
	Options
	c     client.Client
	items inventory
	out   io.Writer
	name  string
}

func ReadState(path string) (State, error) {
	var s State
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	err = yaml.UnmarshalStrict(data, &s)
	if err == nil && (s.Context == "" || s.Server == "" || s.NamespaceUID == "" || s.Digest == "" || s.Path == "") {
		err = fmt.Errorf("incomplete restore state")
	}
	return s, err
}

func (r *run) save() error {
	data, err := yaml.Marshal(r.State)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(r.StateFile), ".restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if !r.Resume {
		// Exclusive creation prevents losing the original counts on a second run.
		if err := os.Link(f.Name(), r.StateFile); err != nil {
			return fmt.Errorf("create state (use --resume for an existing restore): %w", err)
		}
		r.Resume = true
		return nil
	}
	return os.Rename(f.Name(), r.StateFile)
}

func replicas(js *object, component string, fallback int64) int64 {
	n, ok, _ := unstructured.NestedInt64(js.Object, "spec", component, "replicas")
	if !ok {
		return fallback
	}
	return n
}

func Run(ctx context.Context, c client.Client, b Backup, opts Options, out io.Writer) error {
	items, digest, err := b.decode(opts.Namespace)
	if err != nil {
		return err
	}
	r := &run{Options: opts, c: c, items: items, out: out, name: items["Jumpstarter"][0].GetName()}
	if err := r.validate(); err != nil {
		return err
	}
	ns, err := r.get(ctx, "Namespace", r.Namespace)
	if err != nil {
		return err
	}
	if r.Resume && (r.Digest != digest || r.NamespaceUID != string(ns.GetUID())) {
		return fmt.Errorf("backup contents or target namespace changed since checkpoint")
	}
	r.NamespaceUID, r.Digest = string(ns.GetUID()), digest
	all, err := r.list(ctx, "Jumpstarter")
	if err != nil {
		return err
	}
	if len(all) > 1 || len(all) == 1 && all[0].GetName() != r.name {
		return fmt.Errorf("conflicting Jumpstarter in %s", r.Namespace)
	}
	js := items["Jumpstarter"][0]
	if len(all) == 1 {
		js = &all[0]
		if js.GetDeletionTimestamp() != nil {
			return fmt.Errorf("target Jumpstarter is terminating")
		}
	} else if r.Resume && (r.Existed || r.Next != "prepare") {
		return fmt.Errorf("target Jumpstarter disappeared")
	} else {
		js = clean(js)
		fmt.Fprintf(out, "Will create Jumpstarter/%s using backup baseDomain %q\n", r.name, value(js, "spec", "baseDomain"))
	}
	if !r.Resume {
		r.Existed = len(all) == 1
		r.Controller, r.Routers = replicas(js, "controller", 1), replicas(js, "routers", 3)
		r.Next = "prepare"
	}
	if enabled, _, _ := unstructured.NestedBool(js.Object, "spec", "certManager", "enabled"); !enabled || value(js, "spec", "certManager", "server", "issuerRef", "name") != "" {
		return fmt.Errorf("restore requires operator-managed self-signed CA")
	}
	fmt.Fprintf(out, "%s/%s: %s, controller=%d routers=%d; %d clients, %d exporters, %d leases\n",
		r.Context, r.Namespace, r.name, r.Controller, r.Routers, len(items["Client"]), len(items["Exporter"]), len(items["Lease"]))
	if err := r.checkGitOps(ctx, js); err != nil {
		return err
	}
	if err := r.checkTarget(ctx, js); err != nil {
		return err
	}
	deps, err := r.list(ctx, "Deployment")
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if (dep.GetName() == r.name+"-controller" || strings.HasPrefix(dep.GetName(), r.name+"-router-")) && !metav1.IsControlledBy(&dep, js) {
			return fmt.Errorf("Deployment/%s is not managed by the target Jumpstarter", dep.GetName())
		}
	}
	phases := []string{"prepare", "resources", "resume", "done"}
	start := slices.Index(phases, r.Next)
	if start < 0 || (r.Phase != "all" && r.Phase != r.Next) {
		return fmt.Errorf("expected phase %s, got %s", r.Next, r.Phase)
	}
	if r.DryRun {
		fmt.Fprintf(out, "Read-only preflight passed. Next: %s; suspend via Jumpstarter, restore trust and resources, resume original counts\n", r.Next)
		return nil
	}
	if start == 3 {
		return fmt.Errorf("restore already completed")
	}
	if err := r.save(); err != nil {
		return err
	}
	steps := []func(context.Context) error{r.prepare, r.resources, r.resume}
	for idx := start; idx < len(steps); idx++ {
		fmt.Fprintf(out, "Phase: %s\n", r.Next)
		if err := steps[idx](ctx); err != nil {
			return fmt.Errorf("%s failed; checkpoint %s: %w", r.Next, r.StateFile, err)
		}
		r.Next = phases[idx+1]
		if err := r.save(); err != nil {
			return err
		}
		if r.Phase != "all" {
			break
		}
	}
	fmt.Fprintf(out, "Checkpoint %s: %s\n", r.StateFile, r.Next)
	return nil
}

func setReplicas(js *object, controller, routers int64) error {
	if err := unstructured.SetNestedField(js.Object, controller, "spec", "controller", "replicas"); err != nil {
		return err
	}
	return unstructured.SetNestedField(js.Object, routers, "spec", "routers", "replicas")
}

func (r *run) scale(ctx context.Context, controller, routers int64) error {
	js, err := r.get(ctx, "Jumpstarter", r.name)
	if apierrors.IsNotFound(err) && !r.Existed && r.Next == "prepare" {
		js = clean(r.items["Jumpstarter"][0])
		if err := setReplicas(js, 0, 0); err != nil {
			return err
		}
		return r.c.Create(ctx, js)
	}
	if err != nil {
		return err
	}
	before := js.DeepCopy()
	if err := setReplicas(js, controller, routers); err != nil {
		return err
	}
	return r.c.Patch(ctx, js, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func until(ctx context.Context, what string, check func(context.Context) (bool, error)) error {
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 4*time.Minute, true, check)
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", what, err)
	}
	return nil
}

func (r *run) quiet(ctx context.Context) (bool, error) {
	js, err := r.get(ctx, "Jumpstarter", r.name)
	if err != nil {
		return false, err
	}
	if replicas(js, "controller", 1) != 0 || replicas(js, "routers", 3) != 0 {
		return false, fmt.Errorf("suspension reverted; check GitOps")
	}
	deps, err := r.list(ctx, "Deployment")
	if err != nil {
		return false, err
	}
	controller := false
	for _, d := range deps {
		if d.GetName() != r.name+"-controller" && !strings.HasPrefix(d.GetName(), r.name+"-router-") {
			continue
		}
		controller = controller || d.GetName() == r.name+"-controller"
		if n, ok, _ := unstructured.NestedInt64(d.Object, "spec", "replicas"); !ok || n != 0 {
			return false, nil
		}
	}
	pods, err := r.list(ctx, "Pod")
	if err != nil {
		return false, err
	}
	for _, p := range pods {
		if strings.HasPrefix(p.GetName(), r.name+"-controller-") || strings.HasPrefix(p.GetName(), r.name+"-router-") {
			return false, nil
		}
	}
	return controller, nil
}

func (r *run) stopped(ctx context.Context) error {
	ok, err := r.quiet(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("controller and routers must remain suspended")
	}
	return nil
}

func (r *run) prepare(ctx context.Context) error {
	if err := r.scale(ctx, 0, 0); err != nil {
		return err
	}
	if err := until(ctx, "operator to suspend controller and routers", r.quiet); err != nil {
		return err
	}
	return r.restoreTrust(ctx)
}

func (r *run) ready(ctx context.Context, name string) error {
	return until(ctx, name, func(ctx context.Context) (bool, error) {
		d, err := r.get(ctx, "Deployment", name)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		gen, _, _ := unstructured.NestedInt64(d.Object, "status", "observedGeneration")
		n, _, _ := unstructured.NestedInt64(d.Object, "status", "readyReplicas")
		return gen >= d.GetGeneration() && n > 0, nil
	})
}

func (r *run) reconciled(ctx context.Context) error {
	d, err := r.get(ctx, "Deployment", r.name+"-controller")
	if err != nil {
		return err
	}
	var endpoint string
	containers, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
	for _, container := range containers {
		env, _, _ := unstructured.NestedSlice(container.(map[string]any), "env")
		for _, entry := range env {
			v := entry.(map[string]any)
			if v["name"] == "GRPC_ENDPOINT" {
				endpoint, _ = v["value"].(string)
			}
		}
	}
	if endpoint == "" {
		return fmt.Errorf("cannot determine controller GRPC_ENDPOINT")
	}
	return until(ctx, "client and exporter reconciliation to "+endpoint, func(ctx context.Context) (bool, error) {
		for _, kind := range []string{"Client", "Exporter"} {
			items, err := r.list(ctx, kind)
			if err != nil {
				return false, err
			}
			for _, o := range items {
				if r.items.find(kind, o.GetName()) != nil && value(&o, "status", "endpoint") != endpoint {
					return false, nil
				}
			}
		}
		return true, nil
	})
}

func (r *run) resume(ctx context.Context) error {
	if err := r.verifyTrust(ctx); err != nil {
		return err
	}
	js, err := r.get(ctx, "Jumpstarter", r.name)
	if err != nil {
		return err
	}
	if replicas(js, "controller", 1) == 0 {
		if err := r.verifyResources(ctx, true); err != nil {
			return err
		}
		if err := r.scale(ctx, 0, r.Routers); err != nil {
			return err
		}
	}
	for i := int64(0); i < r.Routers; i++ {
		if err := r.ready(ctx, fmt.Sprintf("%s-router-%d", r.name, i)); err != nil {
			return err
		}
	}
	if err := r.verifyTrust(ctx); err != nil {
		return err
	}
	if err := r.scale(ctx, r.Controller, r.Routers); err != nil {
		return err
	}
	if r.Controller > 0 {
		if err := r.ready(ctx, r.name+"-controller"); err != nil {
			return err
		}
		if err := r.reconciled(ctx); err != nil {
			return err
		}
		if err := r.verifyResources(ctx, false); err != nil {
			return err
		}
	}
	return r.verifyTrust(ctx)
}
