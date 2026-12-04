package instance

import (
	"context"
	"testing"

	"github.com/jumpstarter-dev/jumpstarter/controller/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestBootcDrainWaitsForEveryExporterAndItsLeaseHook(t *testing.T) {
	ctx := context.Background()
	first := &v1alpha1.Exporter{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: pruneTestNamespace}}
	second := &v1alpha1.Exporter{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: pruneTestNamespace}}
	lease := &v1alpha1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "active", Namespace: pruneTestNamespace},
		Status:     v1alpha1.LeaseStatus{ExporterRef: &corev1.LocalObjectReference{Name: "second"}},
	}
	i := newPruneTestInstance(t, false, false, first, second, lease)
	const target = "target"
	names := []string{"first", "second"}

	for _, name := range names {
		require.NoError(t, i.HoldForBootc(ctx, name, target))
	}
	idle, err := i.BootcDrainIdle(ctx, names, target)
	require.NoError(t, err)
	assert.False(t, idle)

	require.NoError(t, i.client.Delete(ctx, lease))
	second, err = i.getExporterByName(ctx, "second")
	require.NoError(t, err)
	second.Status.ExporterStatusValue = v1alpha1.ExporterStatusAfterLeaseHook
	require.NoError(t, i.client.Update(ctx, second))

	idle, err = i.BootcDrainIdle(ctx, names, target)
	require.NoError(t, err)
	assert.False(t, idle)

	second.Status.ExporterStatusValue = v1alpha1.ExporterStatusAvailable
	require.NoError(t, i.client.Update(ctx, second))
	idle, err = i.BootcDrainIdle(ctx, names, target)
	require.NoError(t, err)
	assert.True(t, idle)

	override := &v1alpha1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "override", Namespace: pruneTestNamespace},
		Spec: v1alpha1.LeaseSpec{
			ExporterRef:   &corev1.LocalObjectReference{Name: "first"},
			AllowDisabled: true,
		},
	}
	require.NoError(t, i.client.Create(ctx, override))
	idle, err = i.BootcDrainIdle(ctx, names, target)
	require.NoError(t, err)
	assert.False(t, idle)
}

func TestBootcDrainSurvivesNormalSyncAndRestoresGitEligibility(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			ctx := context.Background()
			desired := &v1alpha1.Exporter{
				ObjectMeta: metav1.ObjectMeta{Name: "board", Namespace: pruneTestNamespace, Labels: map[string]string{}},
				Spec:       v1alpha1.ExporterSpec{Enabled: ptr.To(enabled)},
			}
			if enabled {
				desired.Labels["enabled"] = "true"
			}
			i := newPruneTestInstance(t, false, true, desired.DeepCopy())

			require.NoError(t, i.HoldForBootc(ctx, "board", "target"))
			live, err := i.getExporterByName(ctx, "board")
			require.NoError(t, err)
			desired.Labels["updated"] = "true"

			require.NoError(t, i.updateExporter(ctx, live, desired))
			live, err = i.getExporterByName(ctx, "board")
			require.NoError(t, err)
			assert.Equal(t, "target", live.Annotations[bootcDrainAnnotation])
			assert.Equal(t, "false", live.Labels["enabled"])
			assert.False(t, ptr.Deref(live.Spec.Enabled, true))

			// Requesting another image moves the drain to it
			require.NoError(t, i.HoldForBootc(ctx, "board", "other"))
			live, err = i.getExporterByName(ctx, "board")
			require.NoError(t, err)
			assert.Equal(t, "other", live.Annotations[bootcDrainAnnotation])
			assert.False(t, ptr.Deref(live.Spec.Enabled, true))

			require.ErrorContains(t, i.deleteExporter(ctx, "board"), "held for a bootc rollout")
			require.ErrorContains(t, i.RestoreAfterBootc(ctx, desired, "target"), "drained for other")
			require.NoError(t, i.RestoreAfterBootc(ctx, desired, "other"))

			live, err = i.getExporterByName(ctx, "board")
			require.NoError(t, err)
			assert.NotContains(t, live.Annotations, bootcDrainAnnotation)
			assert.Equal(t, desired.Labels, live.Labels)
			assert.Equal(t, desired.Spec.Enabled, live.Spec.Enabled)
		})
	}
}
