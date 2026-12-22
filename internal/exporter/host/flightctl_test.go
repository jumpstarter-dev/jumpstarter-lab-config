package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	jmp "github.com/jumpstarter-dev/jumpstarter/controller/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	api "github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	labconfig "github.com/jumpstarter-dev/jumpstarter-lab-config/internal/config"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/flightctl"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/instance"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/templating"
)

// fakeFlightctl serves one device and records the patches it receives.
type fakeFlightctl struct {
	device  string
	patches []string
	// onPatch, when set, runs when a patch arrives.
	onPatch func()
	// afterPatch, when set, is the device served once a patch arrived.
	afterPatch string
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
			if f.onPatch != nil {
				f.onPatch()
			}
			body, _ := io.ReadAll(r.Body)
			f.patches = append(f.patches, string(body))
			if f.afterPatch != "" {
				f.device = f.afterPatch
			}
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

func TestApplyFlightctlFilesUpdatesOnlyItsOwnProvider(t *testing.T) {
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

	err := applyFlightctlFiles(context.Background(), fake.client(t), selector, files, false, out)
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

func TestApplyFlightctlFilesDoesNotShowEncodedContent(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("token: old-secret\n"))
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","resourceVersion":"7"},"spec":{"config":[
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"` + encoded + `","contentEncoding":"base64",
				"mode":384}]}]}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, applyFlightctlFiles(t.Context(), fake.client(t), selector, board01(t, "token: new\n"), false, out))

	assert.Len(t, fake.patches, 1)
	assert.Contains(t, out.buf.String(), "Changes for file: /etc/jumpstarter/exporters/board-01.yaml")
	assert.NotContains(t, out.buf.String(), encoded)
}

func TestApplyFlightctlFilesFirstDelivery(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","resourceVersion":"7"}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlFiles(context.Background(), fake.client(t), selector,
		board01(t, "token: new\n"), false, out)
	require.NoError(t, err)

	require.Len(t, fake.patches, 1)
	assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},
		{"op":"add","path":"/spec","value":{"config":[{"name":"jumpstarter-exporters","inline":[
		{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
		{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: new\n","mode":384}]}]}}]`, fake.patches[0])
	assert.Contains(t, out.buf.String(), "New file: /etc/jumpstarter/exporters/board-01.yaml")
}

func TestApplyFlightctlFilesWithoutChanges(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123"},"spec":{"config":[
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: same\n","mode":384}]}]}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlFiles(context.Background(), fake.client(t), selector,
		board01(t, "token: same\n"), false, out)
	require.NoError(t, err)

	assert.Empty(t, fake.patches)
	assert.False(t, out.hasChanges)
}

func TestApplyFlightctlFilesDryRun(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123"},"spec":{}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlFiles(context.Background(), fake.client(t), selector,
		board01(t, "token: new\n"), true, out)
	require.NoError(t, err)

	assert.Empty(t, fake.patches)
	assert.True(t, out.hasChanges)
	assert.Contains(t, out.buf.String(), "Would update flightctl device abc123")
}

func TestApplyFlightctlFilesRejectsFleetOwnedDevice(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","owner":"Fleet/lab"},"spec":{}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlFiles(context.Background(), fake.client(t), selector,
		board01(t, "token: new\n"), false, out)

	assert.ErrorContains(t, err, "is owned by Fleet/lab")
	assert.Empty(t, fake.patches)
}

func TestBootcWaitRequiresNewBootedDigestAndAppliedSpec(t *testing.T) {
	// The device reported this rollback before the rollout was submitted
	before := time.Now().Add(-time.Hour).Truncate(time.Second)
	submitted := &bootcSubmission{renderedVersion: "1", report: &flightctl.DeviceCondition{Type: "Updating",
		Reason: "Error", Message: "greenboot failed", LastTransitionTime: before}}
	for _, tc := range []struct {
		name          string
		device        testDevice
		submission    *bootcSubmission
		ready, failed bool
	}{
		{name: "old image", device: testDevice{image: newImage, booted: oldImage, health: "Online", updated: "UpToDate"}},
		{name: "still rebooting", device: testDevice{image: newImage, booted: newImage, health: "Rebooting", updated: "UpToDate"}},
		{name: "still applying", device: testDevice{image: newImage, booted: newImage, health: "Online", updated: "Updating"}},
		// Until flightctl renders the submission, the device reports on the spec before it
		{name: "submission not rendered yet", device: testDevice{image: newImage, booted: newImage, health: "Online",
			updated: "UpToDate", rendered: "1"}, submission: submitted},
		{name: "submission applied", device: testDevice{image: newImage, booted: newImage, health: "Online",
			updated: "UpToDate", rendered: "2"}, submission: submitted, ready: true},
		{name: "rolled back before the rollout", device: testDevice{image: newImage, booted: oldImage, health: "Online",
			updated: "OutOfDate", rendered: "2", conditions: rolledBack(before)}, submission: submitted},
		{name: "rolled back", device: testDevice{image: newImage, booted: oldImage, health: "Online",
			updated: "OutOfDate", rendered: "2", conditions: rolledBack(before.Add(time.Minute))}, submission: submitted,
			failed: true},
		// Only the reports of the device are compared, so its clock may be behind
		{name: "rolled back on a device whose clock is behind", device: testDevice{image: newImage, booted: oldImage,
			health: "Online", updated: "OutOfDate", rendered: "2", conditions: rolledBack(before.Add(-time.Minute))},
			submission: submitted, failed: true},
		{name: "rolled back before a run that submitted nothing", device: testDevice{image: newImage, booted: oldImage,
			health: "Online", updated: "OutOfDate", conditions: rolledBack(before)}, failed: true},
		{name: "new image applied", device: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate"},
			ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeFlightctl{device: tc.device.json()}
			client := fake.client(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := waitForBootc(ctx, client, "abc123", newImage, tc.submission)
			switch {
			case tc.ready:
				assert.NoError(t, err)
			case tc.failed:
				assert.ErrorContains(t, err, "rolled back the update")
			default:
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			}
		})
	}
}

func TestBootcRolloutRemovesExportersMissingFromHostInventoryOnlyWhenPruning(t *testing.T) {
	var device flightctl.Device
	require.NoError(t, json.Unmarshal([]byte(`{"metadata":{"name":"abc123"},"spec":{"config":[{
		"name":"jumpstarter-exporters","inline":[{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"existing"}]}]}}`), &device))
	files := board01(t, "token: secret")

	_, err := bootcDeviceConfig(&device, files, nil)
	assert.ErrorContains(t, err, "files of exporters that are not in the host inventory: board-02; "+
		"an apply --prune that selects them has to remove them first")

	files.prune = true
	files.filter = regexp.MustCompile("^board-01$")
	_, err = bootcDeviceConfig(&device, files, nil)
	assert.ErrorContains(t, err, "not in the host inventory: board-02", "the filter leaves board-02 out")

	files.filter = nil
	config, err := bootcDeviceConfig(&device, files, nil)
	require.NoError(t, err)
	require.Len(t, config, 1)
	assert.NotContains(t, string(config[0]), "board-02")
	assert.Contains(t, string(config[0]), "board-01.yaml")
}

func TestApplyFlightctlFilesPrunesExportersNoLongerOnTheHost(t *testing.T) {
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
		require.NoError(t, applyFlightctlFiles(t.Context(), fake.client(t), selector, board01(t, "token: x"), false, out))
		assert.Empty(t, fake.patches)
		assert.Contains(t, out.buf.String(),
			"Exporter board-03 is no longer on this host; keeping its files until an apply --prune selects it")
	})

	t.Run("with prune", func(t *testing.T) {
		fake := &fakeFlightctl{device: device}
		out := NewOutputBuffer("sidekick-01", 1)
		files := board01(t, "token: x")
		files.prune = true
		require.NoError(t, applyFlightctlFiles(t.Context(), fake.client(t), selector, files, false, out))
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
			require.NoError(t, applyFlightctlFiles(t.Context(), fake.client(t), selector, files, false, out))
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

// testDevice is a device that wants the OS image image and booted the image booted. flightctl rendered
// its spec as version rendered.
type testDevice struct {
	image, booted, health, updated, rendered string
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
	return fmt.Sprintf(`{"metadata":{"name":"abc123","resourceVersion":"7",`+
		`"annotations":{"device-controller/renderedVersion":%q}},"spec":{"os":{"image":%q},"config":%s},`+
		`"status":{"os":{"imageDigest":%q},"summary":{"status":%q},"updated":{"status":%q},"conditions":%s}}`,
		d.rendered, d.image, config, digest, d.health, d.updated, conditions)
}

// rolledBack is the condition of an agent that gave up on an update at the given time.
func rolledBack(at time.Time) string {
	return fmt.Sprintf(`[{"type":"Updating","status":"False","reason":"Error","message":"greenboot failed",`+
		`"lastTransitionTime":%q}]`, at.Format(time.RFC3339))
}

// bootcSyncer syncs hosts whose exporters belong to a Jumpstarter instance holding the given objects.
func bootcSyncer(t *testing.T, objects ...ctrlclient.Object) (*ExporterHostSyncer, ctrlclient.Client) {
	t.Helper()
	return bootcSyncerFor(bootcCluster(t).WithObjects(objects...).Build())
}

// bootcCluster builds the Kubernetes API of a Jumpstarter instance.
func bootcCluster(t *testing.T) *ctrlfake.ClientBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, jmp.AddToScheme(scheme))
	return ctrlfake.NewClientBuilder().WithScheme(scheme)
}

// bootcSyncerFor syncs hosts whose exporters belong to a Jumpstarter instance behind k8s.
func bootcSyncerFor(k8s ctrlclient.Client) (*ExporterHostSyncer, ctrlclient.Client) {
	lab := instance.NewInstanceWithClient(&api.JumpstarterInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "lab"},
		Spec:       api.JumpstarterInstanceSpec{Namespace: "lab"},
	}, k8s, false, false, false)
	return &ExporterHostSyncer{instances: map[string]*instance.Instance{"lab": lab}, bootcTimeout: 5 * time.Second}, k8s
}

// exporterObject is the Exporter of an enabled exporter, drained when drainedFor is set.
func exporterObject(name, drainedFor string) *jmp.Exporter {
	exporter := &jmp.Exporter{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "lab", Labels: map[string]string{"enabled": "true"}},
		Spec:       jmp.ExporterSpec{Enabled: ptr.To(true)},
	}
	if drainedFor != "" {
		exporter.Annotations = map[string]string{"jumpstarter.dev/bootc-drain": drainedFor}
		exporter.Spec.Enabled = ptr.To(false)
		exporter.Labels["enabled"] = "false"
	}
	return exporter
}

func exporterInstance(name string, annotations map[string]string) *api.ExporterInstance {
	return &api.ExporterInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
		Spec: api.ExporterInstanceSpec{
			JumpstarterInstanceRef: api.JumsptarterInstanceRef{Name: "lab"},
			Labels:                 map[string]string{"enabled": "true"},
		},
	}
}

// bootcWork is a sidekick that rolls out image through Flight Control.
func bootcWork(image string, instances ...*api.ExporterInstance) hostWork {
	return hostWork{
		host: &api.ExporterHost{Spec: api.ExporterHostSpec{
			ContainerImage: image,
			Management:     api.Management{FlightCtl: &api.FlightCtlDevice{DeviceSelector: selector, ManageBootc: true}},
		}},
		hostName:     "sidekick-01",
		allInstances: instances,
	}
}

func liveExporter(t *testing.T, k8s ctrlclient.Client, name string) *jmp.Exporter {
	t.Helper()
	var exporter jmp.Exporter
	require.NoError(t, k8s.Get(context.Background(), ctrlclient.ObjectKey{Namespace: "lab", Name: name}, &exporter))
	return &exporter
}

func assertRestored(t *testing.T, exporter *jmp.Exporter) {
	t.Helper()
	assert.NotContains(t, exporter.Annotations, "jumpstarter.dev/bootc-drain")
	assert.True(t, ptr.Deref(exporter.Spec.Enabled, false))
	assert.Equal(t, "true", exporter.Labels["enabled"])
}

func TestBootcRolloutDrainsBeforeSubmittingAndRestoresAfterBoot(t *testing.T) {
	e, k8s := bootcSyncer(t, exporterObject("board-01", ""))
	fake := &fakeFlightctl{
		device: testDevice{image: oldImage, booted: oldImage, health: "Online", updated: "UpToDate", rendered: "1"}.json(),
		afterPatch: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate", rendered: "2",
			config: board01Config}.json(),
	}
	var atPatch jmp.Exporter
	fake.onPatch = func() {
		_ = k8s.Get(context.Background(), ctrlclient.ObjectKey{Namespace: "lab", Name: "board-01"}, &atPatch)
	}

	err := e.rolloutFlightctlBootc(context.Background(), fake.client(t), bootcWork(newImage, exporterInstance("board-01", nil)),
		board01(t, "token: x"), NewOutputBuffer("sidekick-01", 1))
	require.NoError(t, err)

	assert.Equal(t, newImage, atPatch.Annotations["jumpstarter.dev/bootc-drain"], "drained before the image is submitted")
	assert.False(t, ptr.Deref(atPatch.Spec.Enabled, true))
	require.Len(t, fake.patches, 1)
	var patch []struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal([]byte(fake.patches[0]), &patch))
	require.Len(t, patch, 3)
	assert.Equal(t, "/metadata/resourceVersion", patch[0].Path)
	assert.Equal(t, "/spec/config", patch[1].Path)
	assert.Equal(t, "/spec/os/image", patch[2].Path)
	assert.JSONEq(t, `"`+newImage+`"`, string(patch[2].Value))
	assertRestored(t, liveExporter(t, k8s, "board-01"))
}

func TestBootcRolloutReplacesAnImageThatRolledBack(t *testing.T) {
	e, k8s := bootcSyncer(t, exporterObject("board-01", oldImage))
	running := "quay.io/lab/bootc@sha256:" + strings.Repeat("0", 64)
	fake := &fakeFlightctl{
		device: testDevice{image: oldImage, booted: running, health: "Online", updated: "OutOfDate", rendered: "1",
			config: board01Config, conditions: rolledBack(time.Now().Add(-time.Hour))}.json(),
		afterPatch: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate", rendered: "2",
			config: board01Config}.json(),
	}

	err := e.rolloutFlightctlBootc(context.Background(), fake.client(t), bootcWork(newImage, exporterInstance("board-01", nil)),
		board01(t, "token: x"), NewOutputBuffer("sidekick-01", 1))
	require.NoError(t, err)

	require.Len(t, fake.patches, 1)
	assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},
		{"op":"add","path":"/spec/os/image","value":"`+newImage+`"}]`, fake.patches[0])
	assertRestored(t, liveExporter(t, k8s, "board-01"))
}

func TestBootcRolloutRestoresWithoutDrainingAgain(t *testing.T) {
	// board-02 was restored before the last run stopped and is leased again
	leased := exporterObject("board-02", "")
	leased.Status.LeaseRef = &corev1.LocalObjectReference{Name: "lease"}
	e, k8s := bootcSyncer(t, exporterObject("board-01", newImage), leased)
	fake := &fakeFlightctl{
		device: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate", config: board01Config}.json(),
	}

	err := e.rolloutFlightctlBootc(context.Background(), fake.client(t),
		bootcWork(newImage, exporterInstance("board-01", nil), exporterInstance("board-02", nil)),
		board01(t, "token: x"), NewOutputBuffer("sidekick-01", 2))
	require.NoError(t, err)

	assert.Empty(t, fake.patches)
	assertRestored(t, liveExporter(t, k8s, "board-01"))
	assertRestored(t, liveExporter(t, k8s, "board-02"))
}

func TestBootcRestoreWaitsUntilFlightctlRendersChangedFiles(t *testing.T) {
	// Git changed the config of board-01 since its image was submitted
	before := testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate", rendered: "1",
		config: board01Config}
	for name, tc := range map[string]struct {
		rendered string
		restored bool
	}{
		// flightctl reports the spec before the change up to date until it renders the change
		"not rendered yet":     {rendered: "1"},
		"rendered and applied": {rendered: "2", restored: true},
	} {
		t.Run(name, func(t *testing.T) {
			e, k8s := bootcSyncer(t, exporterObject("board-01", newImage))
			e.bootcTimeout = time.Second
			after := before
			after.rendered = tc.rendered
			fake := &fakeFlightctl{device: before.json(), afterPatch: after.json()}

			err := e.rolloutFlightctlBootc(context.Background(), fake.client(t),
				bootcWork(newImage, exporterInstance("board-01", nil)), board01(t, "token: y"), NewOutputBuffer("sidekick-01", 1))

			assert.Len(t, fake.patches, 1)
			if tc.restored {
				require.NoError(t, err)
				assertRestored(t, liveExporter(t, k8s, "board-01"))
			} else {
				assert.ErrorContains(t, err, "drained exporters stay disabled")
				assert.Equal(t, newImage, liveExporter(t, k8s, "board-01").Annotations["jumpstarter.dev/bootc-drain"])
			}
		})
	}
}

func TestPruneVisitsAFlightctlHostWithoutExportersToSync(t *testing.T) {
	// The last exporter of the sidekick was removed from Git, and its files are still on the device.
	// The device also waits for an OS image that only a run syncing an exporter rolls out.
	device := testDevice{image: oldImage, booted: oldImage, health: "Online", updated: "UpToDate", rendered: "1",
		config: `[{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"token: a","mode":384},
			{"path":"/etc/motd","content":"not an exporter file"}]}]`}.json()
	host := bootcWork(newImage).host
	host.Name = "sidekick-01"
	cfg := &labconfig.Config{Loaded: &labconfig.LoadedLabConfig{ExporterHosts: map[string]*api.ExporterHost{host.Name: host}}}
	tapplier, err := templating.NewTemplateApplier(cfg, nil)
	require.NoError(t, err)

	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("prune=%t", prune), func(t *testing.T) {
			fake := &fakeFlightctl{device: device}
			e := NewExporterHostSyncer(cfg, tapplier, nil, false, prune, false, false, nil, 1, fake.login(t), nil, time.Second)

			require.NoError(t, e.SyncExporterHosts(t.Context()))

			if !prune {
				assert.Empty(t, fake.patches)
				return
			}
			require.Len(t, fake.patches, 1)
			assert.JSONEq(t, `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},
				{"op":"add","path":"/spec/config","value":[{"name":"jumpstarter-exporters","inline":[
					{"path":"/etc/motd","content":"not an exporter file"}]}]}]`, fake.patches[0])
		})
	}
}

func TestBootcRolloutDoesNotDrainAroundExportersItCannotDrain(t *testing.T) {
	for name, tc := range map[string]struct {
		board02 *api.ExporterInstance
		err     string
	}{
		"unmanaged": {
			board02: exporterInstance("board-02", map[string]string{api.UnmanagedAnnotation: "debugging"}),
			err:     "board-02 is unmanaged",
		},
		// A new exporter that an exporter filter leaves out
		"without an Exporter object": {
			board02: exporterInstance("board-02", nil),
			err:     "board-02 has no Exporter object",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, k8s := bootcSyncer(t, exporterObject("board-01", ""))
			w := bootcWork(newImage, exporterInstance("board-01", nil), tc.board02)
			w.instances = w.allInstances[:1]
			files := board01(t, "token: x")
			files.inventory["board-02"] = true

			update := &fakeFlightctl{device: testDevice{image: oldImage, booted: oldImage, health: "Online",
				updated: "UpToDate"}.json()}
			err := e.rolloutFlightctlBootc(context.Background(), update.client(t), w, files, NewOutputBuffer("sidekick-01", 2))
			assert.ErrorContains(t, err, tc.err)
			assert.Empty(t, update.patches)
			assertRestored(t, liveExporter(t, k8s, "board-01"))

			// Without an OS update to roll out, the files still reach the device
			current := &fakeFlightctl{device: testDevice{image: newImage, booted: newImage, health: "Online",
				updated: "UpToDate"}.json()}
			require.NoError(t, e.rolloutFlightctlBootc(context.Background(), current.client(t), w, files,
				NewOutputBuffer("sidekick-01", 2)))
			assert.Len(t, current.patches, 1)
		})
	}
}

func TestBootcRolloutDryRunCountsExportersItWouldCreate(t *testing.T) {
	e, _ := bootcSyncer(t)
	e.dryRun = true
	w := bootcWork(newImage, exporterInstance("board-01", nil))
	w.instances = w.allInstances
	fake := &fakeFlightctl{device: testDevice{image: oldImage, booted: oldImage, health: "Online", updated: "UpToDate"}.json()}
	out := NewOutputBuffer("sidekick-01", 1)

	require.NoError(t, e.rolloutFlightctlBootc(context.Background(), fake.client(t), w, board01(t, "token: x"), out))
	assert.Empty(t, fake.patches)
	assert.Contains(t, out.buf.String(), "Would drain 1 exporters")
}

func TestBootcDrainWaitsForALeaseThatLandsAfterTheHold(t *testing.T) {
	// The controller assigns this lease from a read of board-01 that it took before the hold
	late := &jmp.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: "lab"},
		Status:     jmp.LeaseStatus{ExporterRef: &corev1.LocalObjectReference{Name: "board-01"}},
	}
	var assign sync.Once
	k8s := bootcCluster(t).WithObjects(exporterObject("board-01", "")).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.UpdateOption) error {
			if err := c.Update(ctx, obj, opts...); err != nil {
				return err
			}
			if obj.GetAnnotations()["jumpstarter.dev/bootc-drain"] != "" {
				assign.Do(func() {
					go func() {
						time.Sleep(50 * time.Millisecond)
						_ = c.Create(context.Background(), late)
					}()
				})
			}
			return nil
		},
	}).Build()
	e, _ := bootcSyncerFor(k8s)
	e.bootcSettle = time.Second
	e.bootcTimeout = 3 * time.Second
	fake := &fakeFlightctl{device: testDevice{image: oldImage, booted: oldImage, health: "Online", updated: "UpToDate"}.json()}

	err := e.rolloutFlightctlBootc(context.Background(), fake.client(t), bootcWork(newImage, exporterInstance("board-01", nil)),
		board01(t, "token: x"), NewOutputBuffer("sidekick-01", 1))
	assert.ErrorContains(t, err, "waiting for exporter leases and hooks")
	assert.Empty(t, fake.patches)
}
