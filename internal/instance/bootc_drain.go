package instance

import (
	"context"
	"fmt"
	"maps"

	"github.com/jumpstarter-dev/jumpstarter/controller/api/v1alpha1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const bootcDrainAnnotation = "jumpstarter.dev/bootc-drain"

func holdExporterForBootc(exporter *v1alpha1.Exporter, target string) {
	exporter.Spec.Enabled = ptr.To(false)
	if exporter.Annotations == nil {
		exporter.Annotations = make(map[string]string)
	}
	exporter.Annotations[bootcDrainAnnotation] = target
	exporter.Labels = maps.Clone(exporter.Labels)
	if exporter.Labels == nil {
		exporter.Labels = make(map[string]string)
	}
	exporter.Labels["enabled"] = "false"
}

func (i *Instance) BootcDrainTarget(ctx context.Context, name string) (string, error) {
	exporter, err := i.getExporterByName(ctx, name)
	if err != nil {
		return "", err
	}
	return exporter.Annotations[bootcDrainAnnotation], nil
}

// HoldForBootc drains an exporter for a rollout to target: no new regular lease starts on it.
// An exporter drained for another image moves to target and stays drained, so a rollout to an
// image that does not boot is replaced by requesting another image.
func (i *Instance) HoldForBootc(ctx context.Context, name, target string) error {
	return i.changeExporter(ctx, name, func(exporter *v1alpha1.Exporter) (bool, error) {
		if exporter.Annotations[bootcDrainAnnotation] == target && !ptr.Deref(exporter.Spec.Enabled, true) &&
			exporter.Labels["enabled"] == "false" {
			return false, nil
		}
		holdExporterForBootc(exporter, target)
		return true, nil
	})
}

// RestoreAfterBootc gives an exporter drained for target the lease eligibility of desired back.
// It leaves an exporter that is not drained alone.
func (i *Instance) RestoreAfterBootc(ctx context.Context, desired *v1alpha1.Exporter, target string) error {
	return i.changeExporter(ctx, desired.Name, func(exporter *v1alpha1.Exporter) (bool, error) {
		current := exporter.Annotations[bootcDrainAnnotation]
		if current == "" {
			return false, nil
		}
		if current != target {
			return false, fmt.Errorf("exporter %s is drained for %s, not %s", desired.Name, current, target)
		}
		delete(exporter.Annotations, bootcDrainAnnotation)
		exporter.Spec.Enabled = desired.Spec.Enabled
		if label, ok := desired.Labels["enabled"]; ok {
			if exporter.Labels == nil {
				exporter.Labels = make(map[string]string)
			}
			exporter.Labels["enabled"] = label
		} else {
			delete(exporter.Labels, "enabled")
		}
		return true, nil
	})
}

// changeExporter applies change to the current exporter and stores it when change reports a
// change, reading the exporter again after a conflict.
func (i *Instance) changeExporter(ctx context.Context, name string,
	change func(*v1alpha1.Exporter) (bool, error)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		exporter, err := i.getExporterByName(ctx, name)
		if err != nil {
			return err
		}
		changed, err := change(exporter)
		if err != nil || !changed {
			return err
		}
		return i.client.Update(ctx, exporter)
	})
}

func (i *Instance) BootcDrainIdle(ctx context.Context, names []string, target string) (bool, error) {
	draining := make(map[string]bool, len(names))
	for _, name := range names {
		draining[name] = true
		exporter, err := i.getExporterByName(ctx, name)
		if err != nil {
			return false, err
		}
		if exporter.Annotations[bootcDrainAnnotation] != target || ptr.Deref(exporter.Spec.Enabled, true) {
			return false, fmt.Errorf("exporter %s is no longer drained for %s", name, target)
		}
		switch exporter.Status.ExporterStatusValue {
		case v1alpha1.ExporterStatusBeforeLeaseHook, v1alpha1.ExporterStatusLeaseReady, v1alpha1.ExporterStatusAfterLeaseHook:
			return false, nil
		}
		if exporter.Status.LeaseRef != nil {
			return false, nil
		}
	}

	leases := &v1alpha1.LeaseList{}
	if err := i.client.List(ctx, leases, client.InNamespace(i.config.Spec.Namespace)); err != nil {
		return false, err
	}
	for _, lease := range leases.Items {
		if lease.Status.Ended {
			continue
		}
		if ref := lease.Status.ExporterRef; ref != nil && draining[ref.Name] {
			return false, nil
		}
		if ref := lease.Spec.ExporterRef; lease.Spec.AllowDisabled && ref != nil && draining[ref.Name] {
			return false, nil
		}
	}
	return true, nil
}
