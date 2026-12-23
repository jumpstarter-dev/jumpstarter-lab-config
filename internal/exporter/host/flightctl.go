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
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/google/go-cmp/cmp"
	"k8s.io/utils/ptr"

	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/flightctl"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/ssh"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
)

// flightctlFiles are the exporter files that apply puts into the spec of a device.
type flightctlFiles struct {
	// exporters holds the files of the exporters that this run syncs.
	exporters []template.ExporterHostFiles
	// host holds the files that the host needs whatever exporters it carries, such as the drain hook.
	host []template.HostFile
	// inventory holds the names of every exporter on the host, including the ones this run skips.
	inventory map[string]bool
	// prune removes the files of exporters that are not in the inventory.
	prune bool
	// filter, when set, limits pruning to the exporters it matches, like the pruning of Exporter objects.
	filter *regexp.Regexp
}

// retiredExporters are the exporters whose files a device carries although they are not in the
// inventory of the host.
type retiredExporters struct {
	// pruned lose their files in this run.
	pruned []string
	// held would be pruned, and keep their files until the device runs its new OS image.
	held []string
	// kept keep them: the run does not prune them.
	kept []string
}

// retirement is what a run does with the files of an exporter that is not in the inventory.
type retirement int

const (
	// keepRetired leaves the files: the run does not prune the exporter.
	keepRetired retirement = iota
	// holdRetired leaves the files while the device is to reboot into a new OS image. The exporter may
	// still run, and the drain before the reboot only reaches the exporters whose files are on the host.
	// Pruning it after the reboot stops it the way any pruning does.
	holdRetired
	pruneRetired
)

// syncFlightctlHost renders the exporters of a host and hands their files to flightctl.
// The host is updated in one step, so one exporter that fails to render holds back the whole host.
func (e *ExporterHostSyncer) syncFlightctlHost(
	ctx context.Context, flightctlClient func() (*flightctl.Client, error), w hostWork, out *OutputBuffer,
) error {
	client, err := flightctlClient()
	if err != nil {
		return err
	}

	management := w.host.Spec.Management.FlightCtl
	files := flightctlFiles{host: drainHostFiles(management), inventory: make(map[string]bool, len(w.allInstances)),
		prune: e.prune, filter: e.exporterFilter}
	for _, exporterInstance := range w.instances {
		tcfg, err := e.renderExporterInstance(exporterInstance, out)
		if err != nil {
			return err
		}
		exporterFiles, err := template.HostFiles(tcfg)
		if err != nil {
			return fmt.Errorf("ExporterInstance:%s: %w", exporterInstance.Name, err)
		}
		files.exporters = append(files.exporters, exporterFiles)
	}
	for _, exporterInstance := range w.allInstances {
		// apply puts files on the host only for an exporter with a config template
		if !exporterInstance.HasConfigTemplate() {
			continue
		}
		name, err := template.ServiceName(e.cfg, exporterInstance)
		if err != nil {
			return fmt.Errorf("ExporterInstance:%s: %w", exporterInstance.Name, err)
		}
		files.inventory[name] = true
	}

	// A run that syncs none of the exporters of the host only visits it to prune, and leaves its OS alone
	image := ""
	if management.ManageBootc && len(w.instances) > 0 {
		image = w.host.Spec.ContainerImage
	}
	return applyFlightctlDevice(ctx, client, management.DeviceSelector, files, image, e.dryRun, out)
}

func requireStandaloneDevice(device *flightctl.Device) error {
	if device.Metadata.Owner == "" {
		return nil
	}
	return fmt.Errorf("flightctl device %s is owned by %s: flightctl takes the spec of such a device "+
		"from the fleet template and rejects changes to the device", device.Metadata.Name, device.Metadata.Owner)
}

// applyFlightctlDevice puts the files, and image unless it is empty, into the spec of the selected
// device in one update. It neither restarts nor reboots anything: the flightctl agent writes the files
// and the hooks on the host decide when it is safe to restart an exporter. Before the agent reboots
// into a new image, the drain hook among the files waits until the exporters are not leased.
func applyFlightctlDevice(
	ctx context.Context,
	client *flightctl.Client,
	selector map[string]string,
	files flightctlFiles,
	image string,
	dryRun bool,
	out *OutputBuffer,
) error {
	device, err := client.FindDevice(ctx, selector)
	if err != nil {
		return err
	}
	if err := requireStandaloneDevice(device); err != nil {
		return err
	}
	current, others, err := flightctl.SplitConfig(device.Config())
	if err != nil {
		return err
	}

	// newImage is the OS image to submit, empty when the device already has image in its spec
	newImage := ""
	if image != "" && device.OSImage() != image {
		newImage = image
	}
	desired, retired := files.desired(current, newImage != "" || osUpdatePending(device))
	retired.report(out)
	filesChanged := printFileChanges(current, desired, out)
	if newImage != "" {
		out.Printf("            💿 New OS image: %s\n", newImage)
	} else if image != "" && osUpdatePending(device) {
		reportPendingImage(device, out)
	}
	if !filesChanged && newImage == "" {
		return nil
	}
	out.MarkChanged()

	name := device.Metadata.Name
	if dryRun {
		out.Printf("        📄 Would update flightctl device %s\n", name)
		return nil
	}

	var config []json.RawMessage
	if filesChanged {
		if config, err = flightctl.JoinConfig(others, desired); err != nil {
			return err
		}
	}
	if err := client.UpdateDevice(ctx, device, config, newImage); err != nil {
		return err
	}
	out.Printf("        ✅ flightctl device %s updated, its agent applies the change on its next sync\n", name)
	return nil
}

// osUpdatePending reports whether the spec of the device pins an OS image by digest that the device
// has not booted. An image that is not pinned cannot be compared with what the device booted.
func osUpdatePending(device *flightctl.Device) bool {
	_, digest, pinned := strings.Cut(device.OSImage(), "@")
	return pinned && device.Status.OS.ImageDigest != digest
}

// reportPendingImage says that the device has not booted the image in its spec yet, and what its
// agent last reported about the update. The agent drains the exporters before it reboots, which
// takes as long as their leases, and it does not report while the drain runs.
func reportPendingImage(device *flightctl.Device, out *OutputBuffer) {
	out.Noticef("        ⏳ flightctl device %s has not booted %s yet\n", device.Metadata.Name, device.OSImage())
	if condition := device.UpdatingCondition(); condition != nil {
		out.Noticef("            Last update report: %s: %s\n", condition.Reason, condition.Message)
	}
}

// desired returns the files that the device should carry instead of current, and the exporters that
// current has files of although they are not in the inventory. osUpdate tells whether the device is
// to reboot into a new OS image.
func (f flightctlFiles) desired(current []flightctl.File, osUpdate bool) ([]flightctl.File, retiredExporters) {
	existing := make(map[string]flightctl.File, len(current))
	retiring := make(map[string]retirement)
	var remove []string
	for _, file := range current {
		existing[file.Path] = file
		name, ok := template.ExporterOfHostFile(file.Path)
		if !ok || f.inventory[name] {
			continue
		}
		switch {
		case !f.prune || (f.filter != nil && !f.filter.MatchString(name)):
			retiring[name] = keepRetired
		case osUpdate:
			retiring[name] = holdRetired
		default:
			retiring[name] = pruneRetired
			remove = append(remove, file.Path)
		}
	}

	wanted := slices.Clone(f.host)
	for _, exporter := range f.exporters {
		wanted = append(wanted, exporter.ContainerUnit, exporter.ServiceUnit, exporter.Config)
	}
	var set []flightctl.File
	for _, file := range wanted {
		if file.Content == "" {
			remove = append(remove, file.Path)
			continue
		}
		// Git sets the content and the mode. Like a file rewritten over SSH, the file keeps its owner.
		set = append(set, flightctl.File{Path: file.Path, Content: file.Content, Mode: ptr.To(int(file.Mode)),
			User: existing[file.Path].User, Group: existing[file.Path].Group})
	}
	var retired retiredExporters
	for _, name := range slices.Sorted(maps.Keys(retiring)) {
		switch retiring[name] {
		case keepRetired:
			retired.kept = append(retired.kept, name)
		case holdRetired:
			retired.held = append(retired.held, name)
		case pruneRetired:
			retired.pruned = append(retired.pruned, name)
		}
	}
	return flightctl.MergeFiles(current, set, remove), retired
}

func (r retiredExporters) report(out *OutputBuffer) {
	for _, name := range r.pruned {
		out.Printf("        🗑️ Exporter %s is no longer on this host: pruning its files\n", name)
	}
	for _, name := range r.held {
		out.Noticef("        ⏸️ Exporter %s is no longer on this host; keeping its files until the device runs its new OS image, "+
			"so that the drain before the reboot reaches it\n", name)
	}
	for _, name := range r.kept {
		out.Noticef("        ⚠️ Exporter %s is no longer on this host; keeping its files until an apply --prune selects it\n", name)
	}
}

// printFileChanges describes how desired differs from current and reports whether it does.
func printFileChanges(current, desired []flightctl.File, out *OutputBuffer) bool {
	currentByPath := make(map[string]flightctl.File, len(current))
	for _, file := range current {
		currentByPath[file.Path] = file
	}

	changed := false
	for _, file := range desired {
		existing, exists := currentByPath[file.Path]
		delete(currentByPath, file.Path)
		switch {
		case !exists:
			out.Printf("            📄 New file: %s\n", file.Path)
			changed = true
		case !cmp.Equal(existing, file):
			out.Printf("            ✏️ Changes for file: %s\n", file.Path)
			// The redaction reads plain text only, so encoded content is never shown. The diff is
			// empty when only a redacted value or file metadata changed.
			if existing.Plain() && file.Plain() {
				if diff := ssh.ContentDiff(existing.Content, file.Content); diff != "" {
					out.Printf("            Diff (-existing +new):\n%s\n", diff)
				}
			}
			changed = true
		}
	}
	// What is left of current is no longer desired
	for _, file := range current {
		if _, removed := currentByPath[file.Path]; removed {
			out.Printf("            🗑️ Removed file: %s\n", file.Path)
			changed = true
		}
	}
	return changed
}
