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
	"fmt"
	"maps"
	"regexp"
	"slices"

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
	// kept keep them: the run does not prune them.
	kept []string
}

// syncFlightctlHost renders the exporters of a host and hands their files to flightctl.
// The host is updated in one step, so one exporter that fails to render holds back the whole host.
func (e *ExporterHostSyncer) syncFlightctlHost(
	ctx context.Context, flightctlClient func() (*flightctl.Client, error), w hostWork, out *OutputBuffer,
) error {
	client, err := flightctlClient()
	if err != nil {
		return err
	}

	files := flightctlFiles{inventory: make(map[string]bool, len(w.allInstances)), prune: e.prune, filter: e.exporterFilter}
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

	management := w.host.Spec.Management.FlightCtl
	// A run that syncs none of the exporters of the host only visits it to prune, and leaves its OS alone
	if management.ManageBootc && len(w.instances) > 0 {
		return e.rolloutFlightctlBootc(ctx, client, w, files, out)
	}
	return applyFlightctlFiles(ctx, client, management.DeviceSelector, files, e.dryRun, out)
}

// applyFlightctlFiles puts the files into the spec of the selected device.
// It does not restart anything: the flightctl agent writes the files, and the hooks on the host
// decide when it is safe to restart an exporter.
func applyFlightctlFiles(
	ctx context.Context,
	client *flightctl.Client,
	selector map[string]string,
	files flightctlFiles,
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
	_, err = updateFlightctlFiles(ctx, client, device, files, dryRun, out)
	return err
}

func requireStandaloneDevice(device *flightctl.Device) error {
	if device.Metadata.Owner == "" {
		return nil
	}
	return fmt.Errorf("flightctl device %s is owned by %s: flightctl takes the spec of such a device "+
		"from the fleet template and rejects changes to the device", device.Metadata.Name, device.Metadata.Owner)
}

// updateFlightctlFiles puts the files into the spec of a standalone device and reports whether it
// submitted a change.
func updateFlightctlFiles(ctx context.Context, client *flightctl.Client, device *flightctl.Device,
	files flightctlFiles, dryRun bool, out *OutputBuffer) (bool, error) {
	current, others, err := flightctl.SplitConfig(device.Config())
	if err != nil {
		return false, err
	}

	desired, retired := files.desired(current)
	retired.report(out)
	if !printFileChanges(current, desired, out) {
		return false, nil
	}
	out.MarkChanged()

	name := device.Metadata.Name
	if dryRun {
		out.Printf("        📄 Would update flightctl device %s\n", name)
		return false, nil
	}

	config, err := flightctl.JoinConfig(others, desired)
	if err != nil {
		return false, err
	}
	if err := client.SetDeviceConfig(ctx, device, config); err != nil {
		return false, err
	}
	out.Printf("        ✅ flightctl device %s updated, its agent applies the change on its next sync\n", name)
	return true, nil
}

// desired returns the files that the device should carry instead of current, and the exporters that
// current has files of although they are not in the inventory.
func (f flightctlFiles) desired(current []flightctl.File) ([]flightctl.File, retiredExporters) {
	existing := make(map[string]flightctl.File, len(current))
	// pruning holds whether this run removes the files of each retired exporter
	pruning := make(map[string]bool)
	var remove []string
	for _, file := range current {
		existing[file.Path] = file
		name, ok := template.ExporterOfHostFile(file.Path)
		if !ok || f.inventory[name] {
			continue
		}
		pruning[name] = f.prune && (f.filter == nil || f.filter.MatchString(name))
		if pruning[name] {
			remove = append(remove, file.Path)
		}
	}

	var set []flightctl.File
	for _, exporter := range f.exporters {
		for _, file := range []template.HostFile{exporter.ContainerUnit, exporter.ServiceUnit, exporter.Config} {
			if file.Content == "" {
				remove = append(remove, file.Path)
				continue
			}
			// Git sets the content and the mode. Like a file rewritten over SSH, the file keeps its owner.
			set = append(set, flightctl.File{Path: file.Path, Content: file.Content, Mode: ptr.To(int(file.Mode)),
				User: existing[file.Path].User, Group: existing[file.Path].Group})
		}
	}
	var retired retiredExporters
	for _, name := range slices.Sorted(maps.Keys(pruning)) {
		if pruning[name] {
			retired.pruned = append(retired.pruned, name)
		} else {
			retired.kept = append(retired.kept, name)
		}
	}
	return flightctl.MergeFiles(current, set, remove), retired
}

func (r retiredExporters) report(out *OutputBuffer) {
	for _, name := range r.pruned {
		out.Printf("        🗑️ Exporter %s is no longer on this host: pruning its files\n", name)
	}
	for _, name := range r.kept {
		out.Printf("        ⚠️ Exporter %s is no longer on this host; keeping its files until an apply --prune selects it\n", name)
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
