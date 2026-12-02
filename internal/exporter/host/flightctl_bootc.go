/*
Copyright 2025. The Jumpstarter Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	jumpstarter "github.com/jumpstarter-dev/jumpstarter/controller/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/flightctl"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/instance"
)

const bootcPollInterval = 5 * time.Second

// bootcPhase is where a host stands in a bootc rollout. Every run derives it from the device and
// from the drain annotations of the exporters, so a run that stops anywhere resumes from there.
type bootcPhase int

const (
	// bootcCurrent: the device runs the image and no exporter is drained. Only files can change.
	bootcCurrent bootcPhase = iota
	// bootcRestore: the device runs the image and exporters are still drained for it.
	bootcRestore
	// bootcDrain: the device has to move to the image, or exporters are drained for another image.
	bootcDrain
)

type bootcExporter struct {
	controller *instance.Instance
	desired    *jumpstarter.Exporter
	// drainedFor is the image the exporter is drained for, empty when it is not drained.
	drainedFor string
}

// rolloutFlightctlBootc brings the device to the bootc image of the host without rebooting it under
// a lease: it drains every exporter on the host, submits the image, waits until the device runs it
// and then gives the exporters the lease eligibility that Git configures back.
func (e *ExporterHostSyncer) rolloutFlightctlBootc(ctx context.Context, client *flightctl.Client, w hostWork,
	files flightctlFiles, out *OutputBuffer) error {
	image := w.host.Spec.ContainerImage
	if w.host.BootcImageDigest() == "" {
		return fmt.Errorf("flightctl bootc rollout requires spec.containerImage pinned to a sha256 digest")
	}

	ctx, cancel := context.WithTimeout(ctx, e.bootcTimeout)
	defer cancel()

	device, err := client.FindDevice(ctx, w.host.Spec.Management.FlightCtl.DeviceSelector)
	if err != nil {
		return err
	}
	if err := requireStandaloneDevice(device); err != nil {
		return err
	}
	exporters, undrainable, err := e.bootcExporters(ctx, w)
	if err != nil {
		return err
	}

	phase := bootcPhaseOf(device, image, exporters)
	switch phase {
	case bootcCurrent:
		_, err := updateFlightctlFiles(ctx, client, device, files, e.dryRun, out)
		return err
	case bootcRestore:
		// Files that changed since the image was submitted reach the device before the exporters
		// take leases again.
		submitted, err := updateFlightctlFiles(ctx, client, device, files, e.dryRun, out)
		if err != nil {
			return err
		}
		out.MarkChanged()
		if e.dryRun {
			out.Printf("        Would restore the lease eligibility of the exporters drained for %s\n", image)
			return nil
		}
		return finishFlightctlBootc(ctx, client, device.Metadata.Name, image, exporters,
			submissionTo(device, submitted), out)
	case bootcDrain:
		if len(undrainable) > 0 {
			return fmt.Errorf("not rolling out %s: %s, so apply cannot drain every exporter on the host",
				image, strings.Join(undrainable, ", "))
		}
		return e.drainFlightctlBootc(ctx, client, w, device, files, exporters, out)
	}
	panic(fmt.Sprintf("unhandled bootc phase %d", phase))
}

// bootcPhaseOf derives the rollout phase from the device and the drain state of the exporters.
func bootcPhaseOf(device *flightctl.Device, image string, exporters []bootcExporter) bootcPhase {
	drained := false
	for _, exporter := range exporters {
		if exporter.drainedFor != "" && exporter.drainedFor != image {
			return bootcDrain
		}
		drained = drained || exporter.drainedFor != ""
	}
	switch {
	case !deviceBootedImage(device, image):
		return bootcDrain
	case drained:
		return bootcRestore
	default:
		return bootcCurrent
	}
}

// drainFlightctlBootc drains the exporters, submits the image together with the files once no
// lease or lease hook is active, and finishes the rollout.
func (e *ExporterHostSyncer) drainFlightctlBootc(ctx context.Context, client *flightctl.Client, w hostWork,
	device *flightctl.Device, files flightctlFiles, exporters []bootcExporter, out *OutputBuffer) error {
	image := w.host.Spec.ContainerImage
	config, err := bootcDeviceConfig(device, files, out)
	if err != nil {
		return err
	}
	out.MarkChanged()
	if e.dryRun {
		out.Printf("        Would drain %d exporters and update the bootc image of %s to %s\n", len(exporters), device.Metadata.Name, image)
		return nil
	}

	fmt.Printf("    %s: draining %d exporters for the bootc rollout\n", w.hostName, len(exporters))
	groups := make(map[*instance.Instance][]string)
	for _, exporter := range exporters {
		if err := exporter.controller.HoldForBootc(ctx, exporter.desired.Name, image); err != nil {
			return err
		}
		groups[exporter.controller] = append(groups[exporter.controller], exporter.desired.Name)
	}
	// The controller assigns a lease from a cached read of the exporters, so an assignment that it
	// started before the hold can still land after it. Give such an assignment time to land.
	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting for exporter leases and hooks; drained exporters stay disabled: %w", ctx.Err())
	case <-time.After(e.bootcSettle):
	}

	idle := func(ctx context.Context) (bool, error) {
		for controller, names := range groups {
			ready, err := controller.BootcDrainIdle(ctx, names, image)
			if err != nil || !ready {
				return false, err
			}
		}
		return true, nil
	}
	if err := wait.PollUntilContextCancel(ctx, bootcPollInterval, true, idle); err != nil {
		return fmt.Errorf("waiting for exporter leases and hooks; drained exporters stay disabled: %w", err)
	}

	// The device may have changed while leases were active. Rebuild the patch from a fresh read.
	selector := w.host.Spec.Management.FlightCtl.DeviceSelector
	latest, err := client.FindDevice(ctx, selector)
	if err != nil {
		return err
	}
	if latest.Metadata.Name != device.Metadata.Name {
		return fmt.Errorf("flightctl selector changed devices during bootc drain")
	}
	if err := requireStandaloneDevice(latest); err != nil {
		return err
	}
	if latest.Metadata.ResourceVersion != device.Metadata.ResourceVersion {
		config, err = bootcDeviceConfig(latest, files, nil)
		if err != nil {
			return err
		}
	}
	ready, err := idle(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("a lease appeared after draining %s; retry apply", w.hostName)
	}

	submitted := latest.OSImage() != image || config != nil
	if submitted {
		fmt.Printf("    %s: submitting %s to Flight Control\n", w.hostName, image)
		if err := client.UpdateDevice(ctx, latest, config, image); err != nil {
			return err
		}
	}
	return finishFlightctlBootc(ctx, client, latest.Metadata.Name, image, exporters,
		submissionTo(latest, submitted), out)
}

// bootcSubmission is what a device reported before this run submitted a change to it.
type bootcSubmission struct {
	// renderedVersion is the version of the spec that flightctl rendered before the change.
	renderedVersion string
	// report is the update report before the change: the agent replaces it once it reports on the change.
	report *flightctl.DeviceCondition
}

// submissionTo records the device before this run submitted a change to it, and is nil when the run
// submitted nothing. Without a change, the agent does not try again, and the report that the device
// has is the outcome.
func submissionTo(device *flightctl.Device, submitted bool) *bootcSubmission {
	if !submitted {
		return nil
	}
	return &bootcSubmission{renderedVersion: device.RenderedVersion(), report: device.UpdatingCondition()}
}

// finishFlightctlBootc waits until the device runs image and then gives the exporters drained for
// it the lease eligibility that Git configures back.
func finishFlightctlBootc(ctx context.Context, client *flightctl.Client, name, image string,
	exporters []bootcExporter, submission *bootcSubmission, out *OutputBuffer) error {
	if err := waitForBootc(ctx, client, name, image, submission); err != nil {
		return fmt.Errorf("waiting for Flight Control bootc rollout; drained exporters stay disabled: %w", err)
	}
	for _, exporter := range exporters {
		if err := exporter.controller.RestoreAfterBootc(ctx, exporter.desired, image); err != nil {
			return err
		}
	}
	out.Printf("        Flight Control device %s is online on %s; exporter lease eligibility restored\n", name, image)
	return nil
}

// bootcExporters reads the drain state of every exporter on the host, including the ones that this
// run does not sync. It also says which exporters cannot be drained, and why.
func (e *ExporterHostSyncer) bootcExporters(ctx context.Context, w hostWork) ([]bootcExporter, []string, error) {
	syncing := make(map[string]bool, len(w.instances))
	for _, exporter := range w.instances {
		syncing[exporter.Name] = true
	}
	exporters := make([]bootcExporter, 0, len(w.allInstances))
	var undrainable []string
	for _, exporter := range w.allInstances {
		// SyncExporters leaves the Exporter objects of unmanaged exporters alone, and so does the rollout
		if unmanaged, _ := exporter.IsUnmanaged(); unmanaged {
			undrainable = append(undrainable, exporter.Name+" is unmanaged")
			continue
		}
		controllerName := exporter.Spec.JumpstarterInstanceRef.Name
		controller := e.instances[controllerName]
		if controller == nil {
			undrainable = append(undrainable, exporter.Name+" has no Jumpstarter instance")
			continue
		}
		desired, err := instance.GetExporterObjectForInstance(e.cfg, exporter, controllerName)
		if err != nil {
			return nil, nil, err
		}
		drainedFor, err := controller.BootcDrainTarget(ctx, exporter.Name)
		if apierrors.IsNotFound(err) {
			// This run creates the Exporter objects of the exporters it syncs, and a dry run only says
			// it would: such an exporter is not drained yet. Other exporters have nothing to drain.
			if !e.dryRun || !syncing[exporter.Name] {
				undrainable = append(undrainable, exporter.Name+" has no Exporter object")
				continue
			}
			err = nil
		}
		if err != nil {
			return nil, nil, err
		}
		exporters = append(exporters, bootcExporter{controller: controller, desired: desired, drainedFor: drainedFor})
	}
	return exporters, undrainable, nil
}

// bootcDeviceConfig returns the config providers that the device needs, nil when it has them. The
// exporters of files that are not in the inventory may still run on the device and cannot be
// drained, so their files have to go first.
func bootcDeviceConfig(device *flightctl.Device, files flightctlFiles, out *OutputBuffer) ([]json.RawMessage, error) {
	current, others, err := flightctl.SplitConfig(device.Config())
	if err != nil {
		return nil, err
	}
	desired, retired := files.desired(current)
	if len(retired.kept) > 0 {
		return nil, fmt.Errorf("flightctl device %s has files of exporters that are not in the host inventory: %s; "+
			"an apply --prune that selects them has to remove them first",
			device.Metadata.Name, strings.Join(retired.kept, ", "))
	}
	if out != nil {
		retired.report(out)
		printFileChanges(current, desired, out)
	}
	if cmp.Equal(current, desired) {
		return nil, nil
	}
	return flightctl.JoinConfig(others, desired)
}

// deviceBootedImage reports whether image is the desired OS image of the device and the one it booted.
func deviceBootedImage(device *flightctl.Device, image string) bool {
	_, digest, _ := strings.Cut(image, "@")
	return device.OSImage() == image && device.Status.OS.ImageDigest == digest
}

// waitForBootc waits until the device booted image and is online and up to date with the submission.
// It fails when the agent reports that it gave up on an update and rolled the device back, unless
// that report predates the submission.
func waitForBootc(ctx context.Context, client *flightctl.Client, name, image string,
	submission *bootcSubmission) error {
	var earlier *flightctl.DeviceCondition
	if submission != nil {
		earlier = submission.report
	}
	return wait.PollUntilContextCancel(ctx, bootcPollInterval, true, func(ctx context.Context) (bool, error) {
		device, err := client.GetDevice(ctx, name)
		if err != nil {
			return false, err
		}
		if err := requireStandaloneDevice(device); err != nil {
			return false, err
		}
		if device.OSImage() != image {
			return false, fmt.Errorf("flightctl device %s changed its desired OS image to %q", name, device.OSImage())
		}
		if submission != nil && device.RenderedVersion() == submission.renderedVersion {
			return false, nil
		}
		if deviceBootedImage(device, image) && device.Status.Summary.Status == "Online" &&
			device.Status.Updated.Status == "UpToDate" {
			return true, nil
		}
		if message, failed := device.UpdateFailure(earlier); failed {
			return false, fmt.Errorf("flightctl device %s rolled back the update to %s: %s; "+
				"fix the cause, such as an image that does not boot, and rerun apply", name, image, message)
		}
		return false, nil
	})
}
