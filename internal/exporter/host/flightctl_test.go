package host

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	"sigs.k8s.io/yaml"

	api "github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/flightctl"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/instance"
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

	client, err := flightctl.NewClientFromConfigFile(path)
	require.NoError(t, err)
	return client
}

// board01 is a container exporter with the given exporter config.
func board01(t *testing.T, config string) []template.ExporterHostFiles {
	t.Helper()
	files, err := template.HostFiles(&api.ExporterConfigTemplate{Spec: api.ExporterConfigTemplateSpec{
		ExporterMetadata:         api.ExporterMeta{Name: "board-01"},
		ConfigTemplate:           config,
		SystemdContainerTemplate: "[Container]\n",
	}})
	require.NoError(t, err)
	return []template.ExporterHostFiles{files}
}

var selector = map[string]string{"host": "sidekick-01"}

func TestApplyFlightctlFilesUpdatesOnlyItsOwnProvider(t *testing.T) {
	fake := &fakeFlightctl{device: `{"metadata":{"name":"abc123","resourceVersion":"7"},"spec":{"os":{"image":"quay.io/lab/os:1"},"config":[
		{"name":"site","gitRef":{"repository":"site","path":"/lab","targetRevision":"main"}},
		{"name":"jumpstarter-exporters","inline":[
			{"path":"/etc/containers/systemd/board-01.container","content":"[Container]\n","mode":420},
			{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: old\n","mode":384},
			{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"dG9rZW46IG90aGVyCg==","contentEncoding":"base64",
				"mode":384,"user":"jumpstarter","group":"jumpstarter"},
			{"path":"/etc/systemd/system/board-01.service","content":"[Service]\n","mode":420}]}]}}`}
	out := NewOutputBuffer("sidekick-01", 1)

	err := applyFlightctlFiles(context.Background(), fake.client(t), selector,
		board01(t, "token: new\n"), false, out)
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
		{"path":"/etc/jumpstarter/exporters/board-01.yaml","content":"token: new\n","mode":384},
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
	since := time.Now()
	for _, tc := range []struct {
		name          string
		device        testDevice
		ready, failed bool
	}{
		{name: "old image", device: testDevice{image: newImage, booted: oldImage, health: "Online", updated: "UpToDate"}},
		{name: "still rebooting", device: testDevice{image: newImage, booted: newImage, health: "Rebooting", updated: "UpToDate"}},
		{name: "still applying", device: testDevice{image: newImage, booted: newImage, health: "Online", updated: "Updating"}},
		{name: "rolled back before the rollout", device: testDevice{image: newImage, booted: oldImage, health: "Online",
			updated: "OutOfDate", conditions: rolledBack(since.Add(-time.Minute))}},
		{name: "rolled back", device: testDevice{image: newImage, booted: oldImage, health: "Online",
			updated: "OutOfDate", conditions: rolledBack(since.Add(time.Minute))}, failed: true},
		{name: "new image applied", device: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate"},
			ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeFlightctl{device: tc.device.json()}
			client := fake.client(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := waitForBootc(ctx, client, "abc123", newImage, since)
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

func TestBootcRolloutRejectsExporterMissingFromHostInventory(t *testing.T) {
	var device flightctl.Device
	require.NoError(t, json.Unmarshal([]byte(`{"metadata":{"name":"abc123"},"spec":{"config":[{
		"name":"jumpstarter-exporters","inline":[{"path":"/etc/jumpstarter/exporters/board-02.yaml","content":"existing"}]}]}}`), &device))
	exporters := []bootcExporter{{desired: &jmp.Exporter{ObjectMeta: metav1.ObjectMeta{Name: "board-01"}}}}
	_, err := bootcDeviceConfig(&device, board01(t, "token: secret"), exporters, nil)
	assert.ErrorContains(t, err, "board-02.yaml absent from the host inventory")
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
	image, booted, health, updated string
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
		`"status":{"os":{"imageDigest":%q},"summary":{"status":%q},"updated":{"status":%q},"conditions":%s}}`,
		d.image, config, digest, d.health, d.updated, conditions)
}

// rolledBack is the condition of an agent that gave up on an update at the given time.
func rolledBack(at time.Time) string {
	return fmt.Sprintf(`[{"type":"Updating","status":"False","reason":"Error","message":"greenboot failed",`+
		`"lastTransitionTime":%q}]`, at.Format(time.RFC3339))
}

// bootcSyncer syncs hosts whose exporters belong to a Jumpstarter instance holding the given objects.
func bootcSyncer(t *testing.T, objects ...ctrlclient.Object) (*ExporterHostSyncer, ctrlclient.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, jmp.AddToScheme(scheme))
	k8s := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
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
		device:     testDevice{image: oldImage, booted: oldImage, health: "Online", updated: "UpToDate"}.json(),
		afterPatch: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate", config: board01Config}.json(),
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
		device: testDevice{image: oldImage, booted: running, health: "Online", updated: "OutOfDate", config: board01Config,
			conditions: rolledBack(time.Now().Add(-time.Hour))}.json(),
		afterPatch: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate", config: board01Config}.json(),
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

func TestBootcRolloutDoesNotDrainAroundUnmanagedExporters(t *testing.T) {
	e, k8s := bootcSyncer(t, exporterObject("board-01", ""))
	w := bootcWork(newImage, exporterInstance("board-01", nil),
		exporterInstance("board-02", map[string]string{api.UnmanagedAnnotation: "debugging"}))

	update := &fakeFlightctl{device: testDevice{image: oldImage, booted: oldImage, health: "Online", updated: "UpToDate"}.json()}
	err := e.rolloutFlightctlBootc(context.Background(), update.client(t), w, board01(t, "token: x"),
		NewOutputBuffer("sidekick-01", 2))
	assert.ErrorContains(t, err, "board-02 is unmanaged")
	assert.Empty(t, update.patches)
	assertRestored(t, liveExporter(t, k8s, "board-01"))

	// Without an OS update to roll out, the files still reach the device
	current := &fakeFlightctl{device: testDevice{image: newImage, booted: newImage, health: "Online", updated: "UpToDate"}.json()}
	require.NoError(t, e.rolloutFlightctlBootc(context.Background(), current.client(t), w, board01(t, "token: x"),
		NewOutputBuffer("sidekick-01", 2)))
	assert.Len(t, current.patches, 1)
}
