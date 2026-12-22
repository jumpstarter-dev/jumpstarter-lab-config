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
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	PhaseAll     = "all"
	phasePrepare = "prepare"
	phaseDone    = "done"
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
	StateFile, Phase  string
	DryRun, Resume    bool
	Verbose, Progress bool
	Confirm           func(State) error
}

type run struct {
	Options
	c         client.Client
	items     inventory
	out       io.Writer
	logMu     sync.Mutex
	barActive bool
	name      string
}

func (r *run) section(title string) {
	_, _ = fmt.Fprintf(r.out, "  %s\n", title)
}

func (r *run) log(format string, args ...any) {
	if r.out == nil {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if r.barActive {
		_, _ = fmt.Fprintln(r.out)
		r.barActive = false
	}
	_, _ = fmt.Fprintf(r.out, "    "+format+"\n", args...)
}

func (r *run) progress(label string, done, total int) {
	if total == 0 {
		r.log("%s: none", label)
		return
	}
	if !r.Progress {
		if done == total {
			r.log("%s: %d/%d (100%%)", label, done, total)
		}
		return
	}
	const width = 20
	filled := width * done / total
	_, _ = fmt.Fprintf(r.out, "\r    %-19s [%s%s] %3d%%  %d/%d", label,
		strings.Repeat("=", filled), strings.Repeat(" ", width-filled), 100*done/total, done, total)
	r.barActive = done < total
	if !r.barActive {
		_, _ = fmt.Fprintln(r.out)
	}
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
	defer func() { _ = os.Remove(f.Name()) }()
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
	if err := os.Rename(f.Name(), r.StateFile); err != nil {
		return err
	}
	// Persist completion first so a cleanup failure never leaves a resumable phase.
	if r.Next == phaseDone {
		if err := os.Remove(r.StateFile); err != nil {
			r.log("Warning: could not remove completed checkpoint: %v", err)
		}
	}
	return nil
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
	r := &run{Options: opts, c: c, items: items, out: out, name: items[kindJumpstarter][0].GetName()}
	_, _ = fmt.Fprintf(out, "Target: %s/%s\n", r.Context, r.Namespace)
	r.section("🔍 Preflight")
	defer func() {
		if r.barActive {
			_, _ = fmt.Fprintln(out)
		}
	}()
	if err := r.preflight(ctx, digest); err != nil {
		return err
	}
	return r.runPhases(ctx)
}

func (r *run) preflight(ctx context.Context, digest string) error {
	if r.Verbose {
		r.log("Checking backup relationships, credentials and CA")
	}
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
	all, err := r.list(ctx, kindJumpstarter)
	if err != nil {
		return err
	}
	if len(all) > 1 || len(all) == 1 && all[0].GetName() != r.name {
		return fmt.Errorf("conflicting Jumpstarter in %s", r.Namespace)
	}
	js := r.items[kindJumpstarter][0]
	if len(all) == 1 {
		js = &all[0]
		if js.GetDeletionTimestamp() != nil {
			return fmt.Errorf("target Jumpstarter is terminating")
		}
	} else if r.Resume && (r.Existed || r.Next != phasePrepare) {
		return fmt.Errorf("target Jumpstarter disappeared")
	} else {
		js = clean(js)
		r.log("Would create Jumpstarter/%s using backup baseDomain %q", r.name, value(js, "spec", "baseDomain"))
	}
	if !r.Resume {
		r.Existed = len(all) == 1
		r.Controller, r.Routers = replicas(js, "controller", 1), replicas(js, "routers", 3)
		r.Next = phasePrepare
	}
	if enabled, _, _ := unstructured.NestedBool(js.Object, "spec", "certManager", "enabled"); !enabled || value(js, "spec", "certManager", "server", "issuerRef", "name") != "" {
		return fmt.Errorf("restore requires operator-managed self-signed CA")
	}
	r.log("Jumpstarter/%s: controller=%d routers=%d", r.name, r.Controller, r.Routers)
	r.log("Backup: %d clients, %d exporters, %d policies, %d leases",
		len(r.items[kindClient]), len(r.items[kindExporter]), len(r.items[kindExporterAccessPolicy]), len(r.items[kindLease]))
	if r.Verbose {
		r.log("Checking Argo CD sync, operator ownership and CA configuration")
	}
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
			return fmt.Errorf("deployment %s is not managed by the target Jumpstarter", dep.GetName())
		}
	}
	return nil
}

func (r *run) runPhases(ctx context.Context) error {
	phases := []string{phasePrepare, "resources", "resume", phaseDone}
	steps := []struct {
		description string
		execute     func(context.Context) error
	}{
		{"Suspend services and restore trust", r.prepare},
		{"Restore resources and credentials", r.resources},
		{"Resume services and verify restored state", r.resume},
	}
	start := slices.Index(phases, r.Next)
	if start < 0 || (r.Phase != PhaseAll && r.Phase != r.Next) {
		return fmt.Errorf("expected phase %s, got %s", r.Next, r.Phase)
	}
	if start == len(steps) {
		return fmt.Errorf("restore already completed")
	}
	r.log("Preflight passed")
	if r.DryRun {
		r.section("📄 Dry run")
		for idx := start; idx < len(steps); idx++ {
			r.log("[%d/%d] %s", idx+1, len(steps), steps[idx].description)
			if r.Phase != PhaseAll {
				break
			}
		}
		return nil
	}
	if r.Confirm == nil {
		return fmt.Errorf("restore requires target confirmation")
	}
	if err := r.Confirm(r.State); err != nil {
		return err
	}
	if err := r.save(); err != nil {
		return err
	}
	r.log("Checkpoint: %s", r.StateFile)
	for idx := start; idx < len(steps); idx++ {
		_, _ = fmt.Fprintf(r.out, "\n🔄 [%d/%d] %s\n", idx+1, len(steps), steps[idx].description)
		if err := steps[idx].execute(ctx); err != nil {
			return fmt.Errorf("%s failed; checkpoint %s: %w", r.Next, r.StateFile, err)
		}
		r.Next = phases[idx+1]
		if err := r.save(); err != nil {
			return err
		}
		if r.Phase != PhaseAll {
			break
		}
	}
	if r.Next == phaseDone {
		_, _ = fmt.Fprintln(r.out, "\n✅ Restore complete")
	} else {
		_, _ = fmt.Fprintf(r.out, "\n⏸️  Next phase: %s. Continue with --resume %s\n", r.Next, r.StateFile)
	}
	return nil
}

func setReplicas(js *object, controller, routers int64) error {
	if err := unstructured.SetNestedField(js.Object, controller, "spec", "controller", "replicas"); err != nil {
		return err
	}
	return unstructured.SetNestedField(js.Object, routers, "spec", "routers", "replicas")
}

func (r *run) scale(ctx context.Context, controller, routers int64) error {
	if r.Verbose {
		r.log("Setting Jumpstarter/%s replicas: controller=%d routers=%d", r.name, controller, routers)
	}
	js, err := r.get(ctx, kindJumpstarter, r.name)
	if apierrors.IsNotFound(err) && !r.Existed && r.Next == phasePrepare {
		js = clean(r.items[kindJumpstarter][0])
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

func (r *run) until(ctx context.Context, what string, check func(context.Context) (bool, error)) error {
	start := time.Now()
	var next time.Duration
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 4*time.Minute, true, func(ctx context.Context) (bool, error) {
		done, err := check(ctx)
		if elapsed := time.Since(start); !done && err == nil && elapsed >= next {
			if elapsed >= 10*time.Second || r.Verbose {
				r.log("Waiting for %s (%s elapsed, 4m timeout)", what, elapsed.Round(time.Second))
			}
			next = elapsed + 10*time.Second
		}
		return done, err
	})
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", what, err)
	}
	if next > 0 && r.Verbose {
		r.log("Finished waiting for %s after %s", what, time.Since(start).Round(time.Second))
	}
	return nil
}

func (r *run) quiet(ctx context.Context) (bool, error) {
	js, err := r.get(ctx, kindJumpstarter, r.name)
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
	r.section("Stopping controller and routers through the operator")
	if err := r.scale(ctx, 0, 0); err != nil {
		return err
	}
	if err := r.until(ctx, "operator to suspend controller and routers", r.quiet); err != nil {
		return err
	}
	r.log("Controller and router pods stopped")
	r.section("Restoring CA and signing secrets")
	return r.restoreTrust(ctx)
}

func (r *run) ready(ctx context.Context, name string) error {
	err := r.until(ctx, "Deployment/"+name+" readiness", func(ctx context.Context) (bool, error) {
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
	if err == nil {
		r.log("Deployment/%s is ready", name)
	}
	return err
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
	if r.Verbose {
		r.log("Checking status.endpoint against Deployment/%s GRPC_ENDPOINT: %s", d.GetName(), endpoint)
	}
	for _, kind := range []string{kindClient, kindExporter} {
		previous := map[string]int{}
		for _, src := range r.items[kind] {
			if old := value(src, "status", "endpoint"); old != endpoint {
				previous[old]++
			}
		}
		for old, n := range previous {
			if old == "" {
				old = "(unset)"
			}
			r.log("%s endpoints (%d): %s → %s", kind, n, old, endpoint)
		}
	}
	last := -1
	total := len(r.items[kindClient]) + len(r.items[kindExporter])
	return r.until(ctx, "client and exporter reconciliation to "+endpoint, func(ctx context.Context) (bool, error) {
		matched := 0
		for _, kind := range []string{kindClient, kindExporter} {
			items, err := r.list(ctx, kind)
			if err != nil {
				return false, err
			}
			for _, o := range items {
				if r.items.find(kind, o.GetName()) != nil && value(&o, "status", "endpoint") == endpoint {
					matched++
				}
			}
		}
		if matched != last {
			r.progress("Endpoints", matched, total)
			last = matched
		}
		if matched == total {
			r.log("All %d client and exporter endpoints match %s", total, endpoint)
			return true, nil
		}
		return false, nil
	})
}

func (r *run) resume(ctx context.Context) error {
	r.section("Checking restored trust and resource state")
	if err := r.verifyTrust(ctx); err != nil {
		return err
	}
	js, err := r.get(ctx, kindJumpstarter, r.name)
	if err != nil {
		return err
	}
	if replicas(js, "controller", 1) == 0 {
		if err := r.verifyResources(ctx, true); err != nil {
			return err
		}
	}
	r.section("Restoring services")
	if replicas(js, "controller", 1) == 0 {
		r.log("Restoring router replica count to %d while the controller is stopped", r.Routers)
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
	r.log("Restoring controller replica count to %d", r.Controller)
	if err := r.scale(ctx, r.Controller, r.Routers); err != nil {
		return err
	}
	if r.Controller > 0 {
		if err := r.ready(ctx, r.name+"-controller"); err != nil {
			return err
		}
		r.section("Checking endpoint reconciliation and credentials")
		if err := r.reconciled(ctx); err != nil {
			return err
		}
		if err := r.verifyResources(ctx, false); err != nil {
			return err
		}
	} else {
		r.log("Controller was suspended before restore; skipping endpoint reconciliation")
	}
	return r.verifyTrust(ctx)
}
