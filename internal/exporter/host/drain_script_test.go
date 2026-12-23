package host

import (
	"bytes"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/drain-fakes.sh
var drainFakes string

const (
	drainUnit = "board-01.service"
	// bootedFor is how long the fake host is up when a test starts, in seconds
	bootedFor   = 100000
	drainDropin = "/run/systemd/system/" + drainUnit + ".d/50-jumpstarter-drain.conf"
)

// drainHost is a fake exporter host that runs the drain script against testdata/drain-fakes.sh.
type drainHost struct {
	t    *testing.T
	root string
}

func newDrainHost(t *testing.T) drainHost {
	t.Helper()
	h := drainHost{t: t, root: t.TempDir()}
	for _, dir := range []string{"state", "entered", "lease", "hup", "timers"} {
		require.NoError(t, os.MkdirAll(filepath.Join(h.root, "fake", dir), 0o755))
	}
	h.write("/fake/now", strconv.Itoa(bootedFor)+"\n")
	return h
}

func (h drainHost) write(path, content string) {
	h.t.Helper()
	full := filepath.Join(h.root, path)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(h.t, os.WriteFile(full, []byte(content), 0o644))
}

// exporter adds an exporter in the given state that started upFor seconds ago and is leased for
// another leasedFor seconds.
func (h drainHost) exporter(unit, state string, upFor, leasedFor int) {
	h.t.Helper()
	h.write("/etc/jumpstarter/exporters/"+strings.TrimSuffix(unit, ".service")+".yaml", "")
	h.write("/fake/state/"+unit, state+"\n")
	h.write("/fake/entered/"+unit, strconv.Itoa(bootedFor-upFor)+"\n")
	h.write("/fake/lease/"+unit, strconv.Itoa(bootedFor+leasedFor)+"\n")
}

// run runs the script with the paths of the host moved below the root of the fake one.
func (h drainHost) run(env []string, args ...string) (string, error) {
	h.t.Helper()
	moved := strings.NewReplacer("/run/", h.root+"/run/", "/etc/", h.root+"/etc/").Replace(drainScript)
	h.write("/drain.sh", drainFakes+moved)
	cmd := exec.Command("bash", append([]string{filepath.Join(h.root, "drain.sh")}, args...)...)
	cmd.Env = append(append(os.Environ(), "FAKE_ROOT="+h.root), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}

func (h drainHost) state(unit string) string {
	h.t.Helper()
	content, err := os.ReadFile(filepath.Join(h.root, "fake/state", unit))
	require.NoError(h.t, err)
	return strings.TrimSpace(string(content))
}

// elapsed returns how long the script ran on the clock of the fake host, in seconds.
func (h drainHost) elapsed() int {
	h.t.Helper()
	content, err := os.ReadFile(filepath.Join(h.root, "fake/now"))
	require.NoError(h.t, err)
	now, err := strconv.Atoi(strings.TrimSpace(string(content)))
	require.NoError(h.t, err)
	return now - bootedFor
}

// timers returns the armed timers without the ID of the drain, with the seconds after which they fire.
func (h drainHost) timers() map[string]string {
	h.t.Helper()
	paths, err := filepath.Glob(filepath.Join(h.root, "fake/timers/*"))
	require.NoError(h.t, err)
	timers := make(map[string]string, len(paths))
	for _, path := range paths {
		after, err := os.ReadFile(path)
		require.NoError(h.t, err)
		name := strings.Split(strings.TrimPrefix(filepath.Base(path), "jumpstarter-drain-"), "-")[0]
		timers[name] = strings.TrimSpace(string(after))
	}
	return timers
}

func TestDrainHoldsIdleExportersUntilTheReboot(t *testing.T) {
	h := newDrainHost(t)
	h.exporter(drainUnit, "active", 5000, 0)
	h.exporter("stopped.service", "inactive", 5000, 0)

	stderr, err := h.run(nil, "drain", "3600")
	require.NoError(t, err, stderr)

	assert.Equal(t, "failed", h.state(drainUnit))
	assert.FileExists(t, filepath.Join(h.root, drainDropin))
	assert.NoDirExists(t, filepath.Join(h.root, "/run/systemd/system/stopped.service.d"))
	// Only the timer for a reboot that does not come is left
	assert.Equal(t, map[string]string{"release": "600"}, h.timers())
}

// The fakes only accept SIGHUP for the process that serves the lease: "jmp run" would pass it on to the
// processes that its drivers run, such as QEMU, and they die of it.
func TestDrainWaitsForTheLeaseOfAnExporter(t *testing.T) {
	for name, container := range map[string]bool{"service": false, "container": true} {
		t.Run(name, func(t *testing.T) {
			h := newDrainHost(t)
			h.exporter(drainUnit, "active", 5000, 300)
			if container {
				h.write("/etc/containers/systemd/board-01.container", "")
			}

			stderr, err := h.run(nil, "drain", "600")
			require.NoError(t, err, stderr)

			assert.Equal(t, 300, h.elapsed())
			assert.Equal(t, "failed", h.state(drainUnit))
		})
	}
}

func TestDrainRepeatsTheSignalThatAStartingExporterMissed(t *testing.T) {
	h := newDrainHost(t)
	h.exporter(drainUnit, "active", 2, 0)

	stderr, err := h.run(nil, "drain", "3600")
	require.NoError(t, err, stderr)

	assert.Equal(t, "failed", h.state(drainUnit))
}

func TestDrainThatRunsOutOfTimeReleasesTheExporters(t *testing.T) {
	h := newDrainHost(t)
	h.exporter(drainUnit, "active", 5000, 600)
	h.exporter("idle.service", "active", 5000, 0)

	stderr, err := h.run(nil, "drain", "300")

	require.Error(t, err)
	assert.Contains(t, stderr, "exporters still leased after 300s: "+drainUnit)
	assert.NoFileExists(t, filepath.Join(h.root, drainDropin))
	assert.Equal(t, "active", h.state("idle.service"), "the exporter that exited runs again")
	assert.Empty(t, h.timers())
}

func TestDrainThatFailsEarlyReleasesWhatAnEarlierDrainHeld(t *testing.T) {
	h := newDrainHost(t)
	h.exporter(drainUnit, "active", 5000, 0)
	stderr, err := h.run(nil, "drain", "3600")
	require.NoError(t, err, stderr)
	require.Equal(t, "failed", h.state(drainUnit))

	stderr, err = h.run([]string{"FAKE_INSTALL_FAILS=1"}, "drain", "3600")

	require.Error(t, err)
	assert.Contains(t, stderr, "no space left on device")
	assert.Equal(t, "active", h.state(drainUnit))
	assert.NoFileExists(t, filepath.Join(h.root, drainDropin))
}

func TestReleaseStartsTheHeldExporters(t *testing.T) {
	h := newDrainHost(t)
	h.exporter(drainUnit, "active", 5000, 0)
	h.exporter("stopped.service", "inactive", 5000, 0)
	stderr, err := h.run(nil, "drain", "3600")
	require.NoError(t, err, stderr)

	stderr, err = h.run(nil, "release")
	require.NoError(t, err, stderr)

	assert.Equal(t, "active", h.state(drainUnit))
	assert.Equal(t, "inactive", h.state("stopped.service"))
	assert.NoFileExists(t, filepath.Join(h.root, drainDropin))
}

func TestReleaseStartsTheHeldExportersWhenTheReloadFails(t *testing.T) {
	h := newDrainHost(t)
	h.exporter(drainUnit, "active", 5000, 0)
	stderr, err := h.run(nil, "drain", "3600")
	require.NoError(t, err, stderr)
	require.Equal(t, "failed", h.state(drainUnit))

	stderr, err = h.run([]string{"FAKE_RELOAD_FAILS=1"}, "release")

	require.NoError(t, err, stderr)
	assert.Contains(t, stderr, "reloading systemd failed")
	assert.Equal(t, "active", h.state(drainUnit))
}
