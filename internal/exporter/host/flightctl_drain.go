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
	_ "embed"
	"fmt"
	"time"

	api "github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
)

// drainScript drains the exporters of a host before the Flight Control agent reboots it into a new
// OS image. The drain runs on the host and ends with the reboot, so nothing has to undo it later.
//
//go:embed drain-exporters.sh
var drainScript string

const (
	drainScriptPath = "/etc/jumpstarter/drain-exporters.sh"
	// The agent runs the hooks in this directory once it has staged a new OS image, right before it
	// reboots. It reads them only then, so a hook that arrives together with the image already runs.
	drainHookPath = "/etc/flightctl/hooks.d/beforerebooting/50-jumpstarter-drain.yaml"
	// defaultDrainTimeout covers the longest lease that the example access policies allow.
	defaultDrainTimeout = 48 * time.Hour
	// drainHookGrace is how much longer than the drain the agent lets the hook run. The agent kills a
	// hook that runs out of time, so the drain gives up first and starts the exporters again.
	drainHookGrace = 2 * time.Minute
)

// drainHostFiles are the files that make a Flight Control host drain its exporters before it reboots
// into a new OS image.
func drainHostFiles(device *api.FlightCtlDevice) []template.HostFile {
	timeout := defaultDrainTimeout
	if device.DrainTimeout != nil {
		timeout = device.DrainTimeout.Duration
	}
	seconds := int64(timeout / time.Second)
	// The agent runs the command without a shell, and skips a hook whose command it cannot find.
	// Through bash, a missing script fails the hook instead, and with it the update.
	hook := fmt.Sprintf("# Written by jumpstarter-lab-config: drain the exporters before rebooting into a new OS image\n"+
		"- run: /usr/bin/bash %s drain %d\n  timeout: %ds\n",
		drainScriptPath, seconds, seconds+int64(drainHookGrace/time.Second))
	return []template.HostFile{
		{Path: drainScriptPath, Content: drainScript, Mode: 0o755},
		{Path: drainHookPath, Content: hook, Mode: 0o644},
	}
}
