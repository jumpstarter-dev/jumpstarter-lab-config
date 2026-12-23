// Package restore restores one Jumpstarter namespace through its operator.
package restore

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Target struct {
	Context, Server, Namespace string
}

type Options struct {
	Target
	DryRun, Verbose, Progress bool
	IncludeUnassignedLeases   bool
	Confirm                   func(Target) error
}

const restoreReplicas = "jumpstarter.dev/restore-replicas"

type suspension struct {
	Controller int64  `json:"controller"`
	Routers    int64  `json:"routers"`
	Attempt    string `json:"attempt"`
}

type run struct {
	Options
	suspension
	c         client.Client
	js        *object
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

func replicas(js *object, component string, fallback int64) int64 {
	n, ok, _ := unstructured.NestedInt64(js.Object, "spec", component, "replicas")
	if !ok {
		return fallback
	}
	return n
}

func Run(ctx context.Context, c client.Client, b Backup, opts Options, out io.Writer) error {
	items, err := b.decode(opts.Namespace)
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
	if err := r.preflight(ctx); err != nil {
		return err
	}
	return r.runPhases(ctx)
}

func (r *run) loadTarget(ctx context.Context) error {
	if _, err := r.get(ctx, "Namespace", r.Namespace); err != nil {
		return err
	}
	all, err := r.list(ctx, kindJumpstarter)
	if err != nil {
		return err
	}
	if len(all) > 1 || len(all) == 1 && all[0].GetName() != r.name {
		return fmt.Errorf("conflicting Jumpstarter in %s", r.Namespace)
	}
	if len(all) == 1 {
		r.js = &all[0]
		if r.js.GetDeletionTimestamp() != nil {
			return fmt.Errorf("target Jumpstarter is terminating")
		}
	} else {
		r.js = clean(r.items[kindJumpstarter][0])
		unstructured.RemoveNestedField(r.js.Object, "metadata", "annotations", restoreReplicas)
		r.log("Would create Jumpstarter/%s using backup baseDomain %q", r.name, value(r.js, "spec", "baseDomain"))
	}
	r.Controller, r.Routers = replicas(r.js, "controller", 1), replicas(r.js, "routers", 3)
	if raw, ok := r.js.GetAnnotations()[restoreReplicas]; ok {
		saved := suspension{Controller: -1, Routers: -1}
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			return fmt.Errorf("invalid %s annotation on Jumpstarter/%s", restoreReplicas, r.name)
		}
		if r.Controller != 0 || (r.Routers != 0 && r.Routers != saved.Routers) {
			return fmt.Errorf("replicas changed during restore of Jumpstarter/%s", r.name)
		}
		r.log("Found an unfinished restore. Confirming will take over using the original replica counts.")
		r.suspension = saved
	}
	if min(r.Controller, r.Routers) < 0 || max(r.Controller, r.Routers) > math.MaxInt32 {
		return fmt.Errorf("invalid restore replica counts on Jumpstarter/%s", r.name)
	}
	return nil
}

func (r *run) preflight(ctx context.Context) error {
	if r.Verbose {
		r.log("Checking backup relationships, credentials and CA")
	}
	if err := r.loadTarget(ctx); err != nil {
		return err
	}
	if err := r.planResources(ctx); err != nil {
		return err
	}
	if err := r.validateTrust(); err != nil {
		return err
	}
	js := r.js
	if enabled, _, _ := unstructured.NestedBool(js.Object, "spec", "certManager", "enabled"); !enabled || value(js, "spec", "certManager", "server", "issuerRef", "name") != "" {
		return fmt.Errorf("restore requires operator-managed self-signed CA")
	}
	r.log("Jumpstarter/%s: controller=%d routers=%d", r.name, r.Controller, r.Routers)
	r.log("Restore plan: %d clients, %d exporters, %d policies, %d leases",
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
	steps := []struct {
		description string
		execute     func(context.Context) error
	}{
		{"Suspend services and restore trust", r.prepare},
		{"Restore resources and credentials", r.resources},
		{"Resume services and verify restored state", r.resume},
	}
	r.log("Preflight passed")
	if r.DryRun {
		r.section("📄 Dry run")
		for idx, step := range steps {
			r.log("[%d/%d] %s", idx+1, len(steps), step.description)
		}
		return nil
	}
	if r.Confirm == nil {
		return fmt.Errorf("restore requires target confirmation")
	}
	if err := r.Confirm(r.Target); err != nil {
		return err
	}
	for idx, step := range steps {
		_, _ = fmt.Fprintf(r.out, "\n🔄 [%d/%d] %s\n", idx+1, len(steps), step.description)
		if err := step.execute(ctx); err != nil {
			return fmt.Errorf("restore step %d failed: %w", idx+1, err)
		}
	}
	_, _ = fmt.Fprintln(r.out, "\n✅ Restore complete")
	return nil
}

func setReplicas(js *object, controller, routers int64) error {
	if err := unstructured.SetNestedField(js.Object, controller, "spec", "controller", "replicas"); err != nil {
		return err
	}
	return unstructured.SetNestedField(js.Object, routers, "spec", "routers", "replicas")
}

// Write the recovery counts and the scale change in one API operation, using
// the version checked before confirmation or at the previous handoff.
func (r *run) scale(ctx context.Context, before *object, controller, routers int64, marker string) error {
	if r.Verbose {
		r.log("Setting Jumpstarter/%s replicas: controller=%d routers=%d", r.name, controller, routers)
	}
	js := before.DeepCopy()
	if err := setReplicas(js, controller, routers); err != nil {
		return err
	}
	if marker == "" {
		unstructured.RemoveNestedField(js.Object, "metadata", "annotations", restoreReplicas)
	} else if err := unstructured.SetNestedField(js.Object, marker, "metadata", "annotations", restoreReplicas); err != nil {
		return err
	}
	var err error
	if before.GetResourceVersion() == "" {
		err = r.c.Create(ctx, js)
	} else {
		err = r.c.Patch(ctx, js, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	}
	if err != nil {
		return err
	}
	if js.GetAnnotations()[restoreReplicas] != marker || replicas(js, "controller", -1) != controller || replicas(js, "routers", -1) != routers {
		return fmt.Errorf("target Jumpstarter did not retain the requested restore state")
	}
	r.js = js
	return nil
}

func (r *run) suspend(ctx context.Context) error {
	// A confirmed retry supersedes the previous attempt, even for identical counts.
	r.Attempt = rand.Text()
	marker, err := json.Marshal(r.suspension)
	if err != nil {
		return err
	}
	return r.scale(ctx, r.js, 0, 0, string(marker))
}

func (r *run) currentTarget(ctx context.Context) (*object, error) {
	js, err := r.get(ctx, kindJumpstarter, r.name)
	if err != nil {
		return nil, err
	}
	if js.GetUID() != r.js.GetUID() || js.GetDeletionTimestamp() != nil ||
		js.GetAnnotations()[restoreReplicas] != r.js.GetAnnotations()[restoreReplicas] {
		return nil, fmt.Errorf("target Jumpstarter or restore attempt changed")
	}
	for _, component := range []string{"controller", "routers"} {
		if replicas(js, component, -1) != replicas(r.js, component, -1) {
			return nil, fmt.Errorf("target %s replica count changed; check GitOps", component)
		}
	}
	return js, nil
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

func (r *run) suspensionBlockers(ctx context.Context) (string, error) {
	js, err := r.currentTarget(ctx)
	if err != nil {
		return "", err
	}
	if js.GetAnnotations()[restoreReplicas] == "" || replicas(js, "controller", 1) != 0 || replicas(js, "routers", 3) != 0 {
		return "", fmt.Errorf("target Jumpstarter is not suspended for restore")
	}
	deps, err := r.list(ctx, "Deployment")
	if err != nil {
		return "", err
	}
	controller := false
	for _, d := range deps {
		if d.GetName() != r.name+"-controller" && !strings.HasPrefix(d.GetName(), r.name+"-router-") {
			continue
		}
		controller = controller || d.GetName() == r.name+"-controller"
		if n, ok, _ := unstructured.NestedInt64(d.Object, "spec", "replicas"); !ok || n != 0 {
			return "Deployment/" + d.GetName() + " has not scaled to zero", nil
		}
	}
	if !controller {
		return "missing Deployment/" + r.name + "-controller", nil
	}
	pods, err := r.list(ctx, "Pod")
	if err != nil {
		return "", err
	}
	var blockers []string
	for _, p := range pods {
		if !strings.HasPrefix(p.GetName(), r.name+"-controller-") && !strings.HasPrefix(p.GetName(), r.name+"-router-") {
			continue
		}
		phase := value(&p, "status", "phase")
		if phase == "Failed" || phase == "Succeeded" {
			continue
		}
		if phase == "" {
			phase = "Unknown"
		}
		blockers = append(blockers, fmt.Sprintf("Pod/%s (%s)", p.GetName(), phase))
	}
	return strings.Join(blockers, ", "), nil
}

func (r *run) stopped(ctx context.Context) error {
	blockers, err := r.suspensionBlockers(ctx)
	if err != nil {
		return err
	}
	if blockers != "" {
		return fmt.Errorf("controller and routers must remain suspended: %s", blockers)
	}
	return nil
}

func (r *run) prepare(ctx context.Context) error {
	r.section("Stopping controller and routers through the operator")
	if err := r.suspend(ctx); err != nil {
		return err
	}
	var blockers string
	err := r.until(ctx, "operator to suspend controller and routers", func(ctx context.Context) (bool, error) {
		pending, err := r.suspensionBlockers(ctx)
		if err == nil {
			blockers = pending
		}
		return pending == "", err
	})
	if err != nil {
		if blockers != "" {
			return fmt.Errorf("%w; blocked by %s", err, blockers)
		}
		return err
	}
	r.log("Controller and router pods stopped")
	r.section("Restoring CA and signing secrets")
	return r.restoreTrust(ctx)
}

func deploymentReady(d *object, want int64) bool {
	desired, _, _ := unstructured.NestedInt64(d.Object, "spec", "replicas")
	gen, _, _ := unstructured.NestedInt64(d.Object, "status", "observedGeneration")
	if desired != want || gen < d.GetGeneration() {
		return false
	}
	for _, field := range []string{"replicas", "updatedReplicas", "readyReplicas"} {
		if n, _, _ := unstructured.NestedInt64(d.Object, "status", field); n != desired {
			return false
		}
	}
	return true
}

func (r *run) ready(ctx context.Context, name string, want int64) error {
	err := r.until(ctx, "Deployment/"+name+" readiness", func(ctx context.Context) (bool, error) {
		d, err := r.get(ctx, "Deployment", name)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !metav1.IsControlledBy(d, r.js) {
			return false, fmt.Errorf("deployment %s is not managed by the target Jumpstarter", name)
		}
		// Jumpstarter currently supports only one controller for gRPC stream coordination.
		if want > 1 && deploymentReady(d, 1) {
			r.log("Operator limited Deployment/%s to one replica (requested %d)", name, want)
			return true, nil
		}
		return deploymentReady(d, want), nil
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
	r.section("Checking restored trust")
	if err := r.verifyTrust(ctx); err != nil {
		return err
	}
	r.section("Restoring services")
	js, err := r.currentTarget(ctx)
	if err != nil {
		return err
	}
	r.log("Restoring router replica count to %d while the controller is stopped", r.Routers)
	if err := r.scale(ctx, js, 0, r.Routers, js.GetAnnotations()[restoreReplicas]); err != nil {
		return err
	}
	for i := int64(0); i < r.Routers; i++ {
		if err := r.ready(ctx, fmt.Sprintf("%s-router-%d", r.name, i), 1); err != nil {
			return err
		}
	}
	if err := r.verifyTrust(ctx); err != nil {
		return err
	}
	// Router startup can take minutes. Check policy rules and stored resources
	// just before handing reconciliation back to the controller.
	if err := r.verifyResources(ctx, true); err != nil {
		return err
	}
	js, err = r.currentTarget(ctx)
	if err != nil {
		return err
	}
	r.log("Restoring controller replica count to %d", r.Controller)
	if err := r.scale(ctx, js, r.Controller, r.Routers, ""); err != nil {
		return err
	}
	if r.Controller > 0 {
		if err := r.ready(ctx, r.name+"-controller", r.Controller); err != nil {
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
