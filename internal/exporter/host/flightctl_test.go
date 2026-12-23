package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	api "github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	labconfig "github.com/jumpstarter-dev/jumpstarter-lab-config/internal/config"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/flightctl"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/templating"
)

// fakeFlightctl serves one device and records the patches it receives.
type fakeFlightctl struct {
	device  string
	patches []string
}

func (f *fakeFlightctl) client(t *testing.T) *flightctl.Client {
	t.Helper()
	client, err := flightctl.NewClientFromConfigFile(f.login(t))
	require.NoError(t, err)
	return client
}

// login starts the fake and returns the path of a flightctl login for it.
func (f *fakeFlightctl) login(t *testing.T) string {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			body, _ := io.ReadAll(r.Body)
			f.patches = append(f.patches, string(body))
			return
		}
		if r.URL.Path == "/api/v1/devices" {
			_, _ = io.WriteString(w, `{"items":[`+f.device+`]}`)
		} else {
			_, _ = io.WriteString(w, f.device)
		}
	}))
	t.Cleanup(server.Close)

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	config, err := yaml.Marshal(map[string]any{
		"service":        map[string]any{"server": server.URL, "certificate-authority-data": caPEM},
		"authentication": map[string]any{"access-token": "test-token"},
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "client.yaml")
	require.NoError(t, os.WriteFile(path, config, 0o600))
	return path
}

// board01 are the files of a host whose one exporter is a container exporter with the given config.
func board01(t *testing.T, config string) flightctlFiles {
	t.Helper()
	files, err := template.HostFiles(&api.ExporterConfigTemplate{Spec: api.ExporterConfigTemplateSpec{
		ExporterMetadata:         api.ExporterMeta{Name: "board-01"},
		ConfigTemplate:           config,
		SystemdContainerTemplate: "[Container]\n",
	}})
	require.NoError(t, err)
	return flightctlFiles{exporters: []template.ExporterHostFiles{files}, inventory: map[string]bool{"board-01": true}}
}

var selector = map[string]string{"host": "sidekick-01"}

func TestApplyFlightctlDeviceUpdatesOnlyItsOwnProvider(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","resourceVersion":"7"},"spec":{"os":{"image":"quay.io/lab/os:1"},"config":[
		{"name":"site","gitRef":{"repository":"site","path":"/lab","targetRevision":"main"}},
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: old\n","mode":384,
				"user":"jumpstarter","group":"jumpstarter"},
			{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"dG9rZW46IG90aGVyCg==","contentEncoding":"base64",
				"mode":384,"user":"jumpstarter","group":"jumpstarter"},
			{"path":"/etc/systemd/system/board-01.service","content":"[Service]\n","mode":420}]}]}}`}
	out := NewOutputBuffer("sidekick-01", 1)
	// board-02 is on the host, but this run does not sync it
	files := board01(t, "token: new\n")
	files.inventory["board-02"] = true

	err := applyFlightctlDevice(context.Background(), fake.client(t), selector, files, "", false, out)
	require.NoError(t, err)

	require.Len(t, fake.patches, 1)
	var patch []struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal([]byte(fake.patches[0]), &patch))
	require.Len(t, patch, 2)
	assert.Equal(t, "test", patch[0].Op)
	assert.Equal(t, "/metadata/resourceVersion", patch[0].Path)
	assert.JSONEq(t, `"7"`, string(patch[0].Value))
	assert.Equal(t, "add", patch[1].Op)
	assert.Equal(t, "/spec/config", patch[1].Path)
	var config []json.RawMessage
	require.NoError(t, json.Unmarshal(patch[1].Value, &config))
	require.Len(t, config, 2)
	assert.JSONEq(t, `{"name":"site","gitRef":{"repository":"site","path":"/lab","targetRevision":"main"}}`,
		string(config[0]))
	assert.JSONEq(t, `{"name":"jumpstarter-exporters","inline":[
		{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
		{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: new\n","mode":384,
			"user":"jumpstarter","group":"jumpstarter"},
		{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"dG9rZW46IG90aGVyCg==","contentEncoding":"base64",
			"mode":384,"user":"jumpstarter","group":"jumpstarter"}]}`,
		string(config[1]))

	output := out.buf.String()
	assert.True(t, out.hasChanges)
	assert.Contains(t, output, "Changes for file: /etc/jumpstarter/exporters/board-01.yaml")
	assert.Contains(t, output, "Removed file: /etc/systemd/system/board-01.service")
	assert.NotContains(t, output, "board-02")
	assert.NotContains(t, output, "token: new", "the diff must not show the token")
}

func TestApplyFlightctlDeviceDoesNotShowEncodedContent(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("token: old-secret\n"))
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","resourceVersion":"7"},"spec":{"config":[
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"` + encoded + `","contentEncoding":"base64",
				"mode":384}]}]}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: new\n"), "", false, out))

	assert.Len(t, fake.patches, 1)
	assert.Contains(t, out.buf.String(), "Changes for file: /etc/jumpstarter/exporters/board-01.yaml")
	assert.NotContains(t, out.buf.String(), encoded)
}

func TestApplyFlightctlDeviceFirstDelivery(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","resourceVersion":"7"}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlDevice(context.Background(), fake.client(t), selector, board01(t, "token: new\n"), "", false, out)
	require.NoError(t, err)

	require.Len(t, fake.patches, 1)
	assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},
		{"op":"add","path":"/spec","value":{"config":[{"name":"jumpstarter-exporters","inline":[
		{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
		{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: new\n","mode":384}]}]}}]`, fake.patches[0])
	assert.Contains(t, out.buf.String(), "New file: /etc/jumpstarter/exporters/board-01.yaml")
}

func TestApplyFlightctlDeviceWithoutChanges(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123"},"spec":{"config":[
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: same\n","mode":384}]}]}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlDevice(context.Background(), fake.client(t), selector, board01(t, "token: same\n"), "", false, out)
	require.NoError(t, err)

	assert.Empty(t, fake.patches)
	assert.False(t, out.hasChanges)
}

func TestApplyFlightctlDeviceDryRun(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123"},"spec":{}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlDevice(context.Background(), fake.client(t), selector, board01(t, "token: new\n"), "", true, out)
	require.NoError(t, err)

	assert.Empty(t, fake.patches)
	assert.True(t, out.hasChanges)
	assert.Contains(t, out.buf.String(), "Would update flightctl device abc123")
}

func TestApplyFlightctlDeviceRejectsFleetOwnedDevice(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","owner":"Fleet/lab"},"spec":{}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlDevice(context.Background(), fake.client(t), selector, board01(t, "token: new\n"), "", false, out)

	assert.ErrorContains(t, err, "is owned by Fleet/lab")
	assert.Empty(t, fake.patches)
}

func TestApplyFlightctlDevicePrunesExportersNoLongerOnTheHost(t *testing.T) {
	device := `{"metadata":{"name":"abc123","resourceVersion":"7"},"spec":{"config":[
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: x","mode":384},
			{"path":"/etc/containers/systemd/board-03.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-03.yaml","content":"token: retired","mode":384},
			{"path":"/etc/motd","content":"not an exporter file"}]}]}}`

	t.Run("without prune", func(t *testing.T) {
		fake := &fakeFlightctl{device: device}
		out := NewOutputBuffer("sidekick-01", 1)
		require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: x"), "", false, out))
		assert.Empty(t, fake.patches)
		assert.Contains(t, out.buf.String(),
			"Exporter board-03 is no longer on this host; keeping its files until an apply --prune selects it")
	})

	t.Run("with prune", func(t *testing.T) {
		fake := &fakeFlightctl{device: device}
		out := NewOutputBuffer("sidekick-01", 1)
		files := board01(t, "token: x")
		files.prune = true
		require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, files, "", false, out))
		require.Len(t, fake.patches, 1)
		assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},
			{"op":"add","path":"/spec/config","value":[{"name":"jumpstarter-exporters","inline":[
				{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
				{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: x","mode":384},
				{"path":"/etc/motd","content":"not an exporter file"}]}]}]`, fake.patches[0])
		assert.Contains(t, out.buf.String(), "Exporter board-03 is no longer on this host: pruning its files")
	})

	// Like the pruning of Exporter objects, an exporter filter limits what goes
	t.Run("with prune and an exporter filter", func(t *testing.T) {
		for filter, pruned := range map[string]bool{"^board-0[13]$": true, "^board-01$": false} {
			fake := &fakeFlightctl{device: device}
			out := NewOutputBuffer("sidekick-01", 1)
			files := board01(t, "token: x")
			files.prune = true
			files.filter = regexp.MustCompile(filter)
			require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, files, "", false, out))
			if pruned {
				require.Len(t, fake.patches, 1, filter)
				assert.NotContains(t, fake.patches[0], "board-03", filter)
				assert.Contains(t, out.buf.String(), "Exporter board-03 is no longer on this host: pruning its files")
			} else {
				assert.Empty(t, fake.patches, filter)
				assert.Contains(t, out.buf.String(),
					"Exporter board-03 is no longer on this host; keeping its files until an apply --prune selects it")
			}
		}
	})
}

var (
	oldImage = "quay.io/lab/bootc@sha256:" + strings.Repeat("a", 64)
	newImage = "quay.io/lab/bootc@sha256:" + strings.Repeat("b", 64)
)

// board01Config is the config provider that holds the files of board01(t, "token: x").
const board01Config = `[{"name":"jumpstarter-exporters","inline":[
	{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
	{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: x","mode":384}]}]`

// testDevice is a device that wants the OS image image and booted the image booted.
type testDevice struct {
	image, booted string
	// config and conditions are JSON arrays, none when empty.
	config, conditions string
}

func (d testDevice) json() string {
	_, digest, _ := strings.Cut(d.booted, "@")
	config, conditions := d.config, d.conditions
	if config == "" {
		config = "[]"
	}
	if conditions == "" {
		conditions = "[]"
	}
	return fmt.Sprintf(`{"metadata":{"name":"abc123","resourceVersion":"7"},"spec":{"os":{"image":%q},"config":%s},`+
		`"status":{"os":{"imageDigest":%q},"conditions":%s}}`, d.image, config, digest, conditions)
}

// patchedFiles returns the paths of the exporter files that a patch puts into the spec of a device.
func patchedFiles(t *testing.T, patch string) []string {
	t.Helper()
	var ops []struct {
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal([]byte(patch), &ops))
	for _, op := range ops {
		if op.Path != "/spec/config" {
			continue
		}
		var config []json.RawMessage
		require.NoError(t, json.Unmarshal(op.Value, &config))
		files, _, err := flightctl.SplitConfig(config)
		require.NoError(t, err)
		paths := make([]string, 0, len(files))
		for _, file := range files {
			paths = append(paths, file.Path)
		}
		return paths
	}
	return nil
}

func TestDrainHostFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		device       api.FlightCtlDevice
		run, timeout string
	}{
		"default": {run: "/usr/bin/bash /etc/jumpstarter/drain-exporters.sh drain 172800", timeout: "172920s"},
		"configured": {device: api.FlightCtlDevice{DrainTimeout: &metav1.Duration{Duration: 4 * time.Hour}},
			run: "/usr/bin/bash /etc/jumpstarter/drain-exporters.sh drain 14400", timeout: "14520s"},
	} {
		t.Run(name, func(t *testing.T) {
			files := drainHostFiles(&tc.device)
			require.Len(t, files, 2)
			script, hook := files[0], files[1]
			assert.Equal(t, "/etc/jumpstarter/drain-exporters.sh", script.Path)
			assert.Equal(t, fs.FileMode(0o755), script.Mode)
			assert.Equal(t, drainScript, script.Content)

			assert.Equal(t, "/etc/flightctl/hooks.d/beforerebooting/50-jumpstarter-drain.yaml", hook.Path)
			// The agent reads the hook as a strict list of actions, and fails the update on a malformed one
			var actions []map[string]string
			require.NoError(t, yaml.UnmarshalStrict([]byte(hook.Content), &actions))
			assert.Equal(t, []map[string]string{{"run": tc.run, "timeout": tc.timeout}}, actions)
		})
	}
}

func TestBootcRolloutSubmitsTheImageWithTheFiles(t *testing.T) {
	fake := &fakeFlightctl{device: testDevice{image: oldImage, booted: oldImage}.json()}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: x"), newImage, false, out))

	// One patch, so the files that the agent writes before it reboots include the drain hook of this update
	require.Len(t, fake.patches, 1)
	assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},
		{"op":"add","path":"/spec/config","value":`+board01Config+`},
		{"op":"add","path":"/spec/os/image","value":"`+newImage+`"}]`, fake.patches[0])
	assert.Contains(t, out.buf.String(), "New OS image: "+newImage)
	assert.True(t, out.hasChanges)
}

func TestBootcRolloutDryRun(t *testing.T) {
	fake := &fakeFlightctl{device: testDevice{image: oldImage, booted: oldImage, config: board01Config}.json()}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: x"), newImage, true, out))

	assert.Empty(t, fake.patches)
	assert.Contains(t, out.buf.String(), "New OS image: "+newImage)
	assert.Contains(t, out.buf.String(), "Would update flightctl device abc123")
}

func TestBootcRolloutReportsAnImageThatIsNotBootedYet(t *testing.T) {
	for name, tc := range map[string]struct{ conditions, report string }{
		// The agent does not report while the drain runs, so its last report is from before the drain
		"draining": {
			conditions: `[{"type":"Updating","status":"True","reason":"ApplyingUpdate","message":"Device is applying renderedVersion: 3"}]`,
			report:     "Last update report: ApplyingUpdate: Device is applying renderedVersion: 3",
		},
		"rolled back": {
			conditions: `[{"type":"Updating","status":"False","reason":"Error","message":"exporters still leased after 14400s"}]`,
			report:     "Last update report: Error: exporters still leased after 14400s",
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeFlightctl{device: testDevice{image: newImage, booted: oldImage, config: board01Config,
				conditions: tc.conditions}.json()}
			out := NewOutputBuffer("sidekick-01", 1)

			require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: y"), newImage,
				false, out))

			// The image is in the spec already: only the changed files go
			require.Len(t, fake.patches, 1)
			assert.NotContains(t, fake.patches[0], "/spec/os")
			assert.Contains(t, out.buf.String(), "flightctl device abc123 has not booted "+newImage+" yet")
			assert.Contains(t, out.buf.String(), tc.report)
		})
	}
}

func TestPendingImageShowsForAHostWithoutChanges(t *testing.T) {
	fake := &fakeFlightctl{device: testDevice{image: newImage, booted: oldImage, config: board01Config,
		conditions: `[{"type":"Updating","status":"False","reason":"Error","message":"rollback completed"}]`}.json()}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: x"), newImage, false, out))

	assert.Empty(t, fake.patches)
	assert.False(t, out.hasChanges)
	var printed strings.Builder
	(&SyncPrinter{out: &printed}).FlushBuffer(out)
	assert.Contains(t, printed.String(), "sidekick-01 (1 instances, no changes)")
	assert.Contains(t, printed.String(), "flightctl device abc123 has not booted "+newImage+" yet")
	assert.Contains(t, printed.String(), "Last update report: Error: rollback completed")
}

func TestBootcRolloutHoldsPruningUntilTheImageIsBooted(t *testing.T) {
	// board-03 is no longer in the inventory and may still run on the device
	config := `[{"name":"jumpstarter-exporters","inline":[
		{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
		{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: x","mode":384},
		{"path":"/etc/jumpstarter/exporters/board-03.yaml","content":"token: retired","mode":384}]}]`
	const held = "Exporter board-03 is no longer on this host; keeping its files until the device runs its new OS image"

	for name, tc := range map[string]struct {
		device testDevice
		// image is the OS image that the run rolls out, none for a run that only visits to prune
		image string
		// submitsImage tells whether the run puts image into the spec of the device
		submitsImage bool
		// pruned tells whether the run removes the files of board-03
		pruned bool
		report string
	}{
		"new image": {
			device: testDevice{image: oldImage, booted: oldImage}, image: newImage, submitsImage: true, report: held,
		},
		"image not booted yet": {
			device: testDevice{image: newImage, booted: oldImage}, image: newImage, report: held,
		},
		"image not booted yet, visit to prune": {
			device: testDevice{image: newImage, booted: oldImage}, report: held,
		},
		"image booted": {
			device: testDevice{image: newImage, booted: newImage}, image: newImage, pruned: true,
			report: "Exporter board-03 is no longer on this host: pruning its files",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc.device.config = config
			fake := &fakeFlightctl{device: tc.device.json()}
			out := NewOutputBuffer("sidekick-01", 1)
			files := board01(t, "token: x")
			files.prune = true

			require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, files, tc.image, false, out))

			switch {
			case tc.pruned:
				require.Len(t, fake.patches, 1)
				assert.Equal(t, []string{"/etc/containers/systemd/board-01.container", "/etc/jumpstarter/exporters/board-01.yaml"},
					patchedFiles(t, fake.patches[0]))
			case tc.submitsImage:
				// The files stay as they are, those of board-03 included
				require.Len(t, fake.patches, 1)
				assert.Nil(t, patchedFiles(t, fake.patches[0]))
				assert.Contains(t, fake.patches[0], `"path":"/spec/os/image"`)
			default:
				assert.Empty(t, fake.patches)
			}
			assert.Contains(t, out.buf.String(), tc.report)
		})
	}
}

func TestBootcRolloutWithTheImageBooted(t *testing.T) {
	fake := &fakeFlightctl{device: testDevice{image: newImage, booted: newImage, config: board01Config}.json()}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, applyFlightctlDevice(t.Context(), fake.client(t), selector, board01(t, "token: x"), newImage, false, out))

	assert.Empty(t, fake.patches)
	assert.False(t, out.hasChanges)
	assert.Empty(t, out.buf.String())
}

func TestPruneVisitsAFlightctlHostWithoutExportersToSync(t *testing.T) {
	// The last exporter of the sidekick was removed from Git, and its files are still on the device.
	// The device also waits for an OS image that only a run syncing an exporter rolls out.
	device := testDevice{image: oldImage, booted: oldImage,
		config: `[{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"token: a","mode":384},
			{"path":"/etc/motd","content":"not an exporter file"}]}]`}.json()
	host := &api.ExporterHost{
		ObjectMeta: metav1.ObjectMeta{Name: "sidekick-01"},
		Spec: api.ExporterHostSpec{
			ContainerImage: newImage,
			Management:     api.Management{FlightCtl: &api.FlightCtlDevice{DeviceSelector: selector, ManageBootc: true}},
		},
	}
	cfg := &labconfig.Config{Loaded: &labconfig.LoadedLabConfig{ExporterHosts: map[string]*api.ExporterHost{host.Name: host}}}
	tapplier, err := templating.NewTemplateApplier(cfg, nil)
	require.NoError(t, err)

	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("prune=%t", prune), func(t *testing.T) {
			fake := &fakeFlightctl{device: device}
			e := NewExporterHostSyncer(cfg, tapplier, nil, false, prune, false, false, nil, 1, fake.login(t))

			require.NoError(t, e.SyncExporterHosts(t.Context()))

			if !prune {
				assert.Empty(t, fake.patches)
				return
			}
			require.Len(t, fake.patches, 1)
			assert.NotContains(t, fake.patches[0], "/spec/os")
			// A visit delivers the drain hook too
			assert.Equal(t, []string{"/etc/flightctl/hooks.d/beforerebooting/50-jumpstarter-drain.yaml",
				"/etc/jumpstarter/drain-exporters.sh", "/etc/motd"}, patchedFiles(t, fake.patches[0]))
		})
	}
}
