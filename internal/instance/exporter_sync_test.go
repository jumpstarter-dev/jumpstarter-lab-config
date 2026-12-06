package instance

import (
	"context"
	"testing"

	"github.com/jumpstarter-dev/jumpstarter/controller/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestUpdateExporterEndsALegacyBootcDrain(t *testing.T) {
	ctx := context.Background()
	desired := &v1alpha1.Exporter{
		ObjectMeta: metav1.ObjectMeta{Name: "board", Namespace: pruneTestNamespace, Labels: map[string]string{"enabled": "true"}},
		Spec:       v1alpha1.ExporterSpec{Enabled: ptr.To(true)},
	}
	// An apply from before the drain moved to the hosts left the exporter disabled for a rollout
	drained := desired.DeepCopy()
	drained.Annotations = map[string]string{legacyBootcDrainAnnotation: "quay.io/lab/bootc@sha256:abc"}
	drained.Labels["enabled"] = "false"
	drained.Spec.Enabled = ptr.To(false)
	i := newPruneTestInstance(t, false, false, drained)

	live, err := i.getExporterByName(ctx, "board")
	require.NoError(t, err)
	require.NoError(t, i.updateExporter(ctx, live, desired))

	live, err = i.getExporterByName(ctx, "board")
	require.NoError(t, err)
	assert.NotContains(t, live.Annotations, legacyBootcDrainAnnotation)
	assert.Equal(t, "true", live.Labels["enabled"])
	assert.True(t, ptr.Deref(live.Spec.Enabled, false))
}
