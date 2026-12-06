package config_lint

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alphaConfig "github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/config"
)

func TestValidateTemplates(t *testing.T) {
	tests := []struct {
		name                    string
		exporterInstances       map[string]*v1alphaConfig.ExporterInstance
		exporterConfigTemplates map[string]*v1alphaConfig.ExporterConfigTemplate
		expectedErrors          map[string]int // map of error keys to expected count
	}{
		{
			name: "exporter instance without config template - should pass",
			exporterInstances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter-no-template": {
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-exporter-no-template",
					},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Username: "test-user",
						JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
							Name: "test-instance",
						},
						// No ConfigTemplateRef
					},
				},
			},
			exporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
			expectedErrors:          map[string]int{},
		},
		{
			name: "exporter instance with config template but no template defined - should fail",
			exporterInstances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter-with-template": {
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-exporter-with-template",
					},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Username: "test-user",
						JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
							Name: "test-instance",
						},
						ConfigTemplateRef: v1alphaConfig.ConfigTemplateRef{
							Name: "missing-template",
						},
					},
				},
			},
			exporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
			expectedErrors:          map[string]int{"test-exporter-with-template": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a test config
			cfg := &config.Config{
				Loaded: &config.LoadedLabConfig{
					ExporterInstances:       tt.exporterInstances,
					ExporterConfigTemplates: tt.exporterConfigTemplates,
				},
			}

			// Call the function under test
			errorsByItem := validateTemplates(cfg)

			// Verify the expected errors
			for expectedKey, expectedCount := range tt.expectedErrors {
				errors, exists := errorsByItem[expectedKey]
				assert.True(t, exists, "Expected error key %s to exist", expectedKey)
				assert.Len(t, errors, expectedCount, "Expected %d errors for key %s, got %d", expectedCount, expectedKey, len(errors))
			}

			// Verify no unexpected errors
			for actualKey := range errorsByItem {
				_, expected := tt.expectedErrors[actualKey]
				assert.True(t, expected, "Unexpected error key %s found", actualKey)
			}
		})
	}
}

func TestValidateTemplates_HasConfigTemplateUsage(t *testing.T) {
	t.Run("validates that HasConfigTemplate method is used correctly", func(t *testing.T) {
		// Create exporter instances with different template configurations
		exporterWithTemplate := &v1alphaConfig.ExporterInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: "exporter-with-template",
			},
			Spec: v1alphaConfig.ExporterInstanceSpec{
				Username: "test-user",
				JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
					Name: "test-instance",
				},
				ConfigTemplateRef: v1alphaConfig.ConfigTemplateRef{
					Name: "some-template",
				},
			},
		}

		exporterWithoutTemplate := &v1alphaConfig.ExporterInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: "exporter-without-template",
			},
			Spec: v1alphaConfig.ExporterInstanceSpec{
				Username: "test-user",
				JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
					Name: "test-instance",
				},
				// No ConfigTemplateRef
			},
		}

		// Test that the lint function processes only the exporter with template
		cfg := &config.Config{
			Loaded: &config.LoadedLabConfig{
				ExporterInstances: map[string]*v1alphaConfig.ExporterInstance{
					"exporter-with-template":    exporterWithTemplate,
					"exporter-without-template": exporterWithoutTemplate,
				},
				ExporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
			},
		}

		errorsByItem := validateTemplates(cfg)

		// Only the exporter with template should have errors (since template is missing)
		assert.Contains(t, errorsByItem, "exporter-with-template", "Expected error for exporter with template")
		assert.NotContains(t, errorsByItem, "exporter-without-template", "Should not have error for exporter without template")
	})
}

func TestValidateTemplates_EdgeCases(t *testing.T) {
	t.Run("empty config", func(t *testing.T) {
		cfg := &config.Config{
			Loaded: &config.LoadedLabConfig{
				ExporterInstances:       map[string]*v1alphaConfig.ExporterInstance{},
				ExporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
			},
		}

		errorsByItem := validateTemplates(cfg)
		assert.Empty(t, errorsByItem, "Empty config should not produce errors")
	})

	t.Run("config with nil fields", func(t *testing.T) {
		cfg := &config.Config{
			Loaded: &config.LoadedLabConfig{
				ExporterInstances:       nil,
				ExporterConfigTemplates: nil,
			},
		}

		// This should handle nil maps gracefully
		errorsByItem := validateTemplates(cfg)
		assert.NotNil(t, errorsByItem, "Should return non-nil error map")
		assert.Empty(t, errorsByItem, "Should not produce errors for nil maps")
	})
}

func TestLint(t *testing.T) {
	t.Run("integration test with lint function", func(t *testing.T) {
		// Create a test config with both template and non-template exporters
		cfg := &config.Config{
			Loaded: &config.LoadedLabConfig{
				ExporterInstances: map[string]*v1alphaConfig.ExporterInstance{
					"valid-exporter-no-template": {
						ObjectMeta: metav1.ObjectMeta{
							Name: "valid-exporter-no-template",
						},
						Spec: v1alphaConfig.ExporterInstanceSpec{
							Username: "test-user",
							JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
								Name: "test-instance",
							},
							// No ConfigTemplateRef
						},
					},
					"invalid-exporter-with-template": {
						ObjectMeta: metav1.ObjectMeta{
							Name: "invalid-exporter-with-template",
						},
						Spec: v1alphaConfig.ExporterInstanceSpec{
							Username: "test-user",
							JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
								Name: "test-instance",
							},
							ConfigTemplateRef: v1alphaConfig.ConfigTemplateRef{
								Name: "missing-template",
							},
						},
					},
				},
				ExporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
			},
		}

		// Run the full lint process
		errorsByItem := Lint(cfg)

		// Check that we get errors for the invalid exporter but not the valid one
		validExporterErrors, hasValidExporterError := errorsByItem["valid-exporter-no-template"]
		invalidExporterErrors, hasInvalidExporterError := errorsByItem["invalid-exporter-with-template"]

		assert.False(t, hasValidExporterError || len(validExporterErrors) > 0, "Should not have errors for valid exporter without template")
		assert.True(t, hasInvalidExporterError && len(invalidExporterErrors) > 0, "Should have errors for invalid exporter with missing template")
	})
}

func TestValidateTemplates_SkipsUnmanagedExporters(t *testing.T) {
	cfg := &config.Config{
		Loaded: &config.LoadedLabConfig{
			ExporterInstances: map[string]*v1alphaConfig.ExporterInstance{
				"unmanaged-exporter": {
					ObjectMeta: metav1.ObjectMeta{
						Name: "unmanaged-exporter",
						Annotations: map[string]string{
							v1alphaConfig.UnmanagedAnnotation: "2026-02-01",
						},
					},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						ConfigTemplateRef: v1alphaConfig.ConfigTemplateRef{
							Name: "missing-template",
						},
					},
				},
			},
			ExporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
		},
	}

	errorsByItem := validateTemplates(cfg)
	assert.Empty(t, errorsByItem)
}

func TestValidateReferences_SkipsUnmanagedExporters(t *testing.T) {
	cfg := &config.Config{
		Loaded: &config.LoadedLabConfig{
			ExporterInstances: map[string]*v1alphaConfig.ExporterInstance{
				"unmanaged-exporter": {
					ObjectMeta: metav1.ObjectMeta{
						Name: "unmanaged-exporter",
						Annotations: map[string]string{
							v1alphaConfig.UnmanagedAnnotation: "2026-02-01",
						},
					},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						DutLocationRef: v1alphaConfig.DutLocationRef{
							Name: "missing-location",
						},
						ExporterHostRef: v1alphaConfig.ExporterHostRef{
							Name: "missing-host",
						},
						JumpstarterInstanceRef: v1alphaConfig.JumsptarterInstanceRef{
							Name: "missing-jumpstarter-instance",
						},
						ConfigTemplateRef: v1alphaConfig.ConfigTemplateRef{
							Name: "missing-template",
						},
					},
				},
			},
			PhysicalLocations:       map[string]*v1alphaConfig.PhysicalLocation{},
			ExporterHosts:           map[string]*v1alphaConfig.ExporterHost{},
			JumpstarterInstances:    map[string]*v1alphaConfig.JumpstarterInstance{},
			ExporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
			SourceFiles: map[string]map[string]string{
				"ExporterInstance": {
					"unmanaged-exporter": "test-exporter.yaml",
				},
			},
		},
	}

	errorsByFile := validateReferences(cfg)
	assert.Empty(t, errorsByFile)
}

func TestValidateExporterHostManagement(t *testing.T) {
	selector := map[string]string{"host": "sidekick"}
	cfg := &config.Config{
		Loaded: &config.LoadedLabConfig{
			ExporterHosts: map[string]*v1alphaConfig.ExporterHost{
				"no-selector": {Spec: v1alphaConfig.ExporterHostSpec{
					Management: v1alphaConfig.Management{FlightCtl: &v1alphaConfig.FlightCtlDevice{}},
				}},
				"also-ssh": {Spec: v1alphaConfig.ExporterHostSpec{
					Management: v1alphaConfig.Management{
						SSH:       &v1alphaConfig.SSHCredentials{Host: "also-ssh"},
						FlightCtl: &v1alphaConfig.FlightCtlDevice{DeviceSelector: selector},
					},
				}},
				"flightctl": {Spec: v1alphaConfig.ExporterHostSpec{
					Management: v1alphaConfig.Management{FlightCtl: &v1alphaConfig.FlightCtlDevice{DeviceSelector: selector,
						DrainTimeout: &metav1.Duration{Duration: time.Hour}}},
				}},
				"no-drain-time": {Spec: v1alphaConfig.ExporterHostSpec{
					Management: v1alphaConfig.Management{FlightCtl: &v1alphaConfig.FlightCtlDevice{DeviceSelector: selector,
						DrainTimeout: &metav1.Duration{Duration: time.Millisecond}}},
				}},
				"ssh": {Spec: v1alphaConfig.ExporterHostSpec{
					Management: v1alphaConfig.Management{SSH: &v1alphaConfig.SSHCredentials{Host: "ssh"}},
				}},
			},
			SourceFiles: map[string]map[string]string{
				"ExporterHost": {
					"no-selector": "no-selector.yaml", "also-ssh": "also-ssh.yaml",
					"flightctl": "flightctl.yaml", "no-drain-time": "no-drain-time.yaml", "ssh": "ssh.yaml",
				},
			},
		},
	}

	errorsByFile := validateExporterHostManagement(cfg)

	assert.Len(t, errorsByFile, 3)
	assert.ErrorContains(t, errorsByFile["no-selector.yaml"][0], "deviceSelector needs at least one label")
	assert.ErrorContains(t, errorsByFile["no-drain-time.yaml"][0], "drainTimeout must be at least 1s")
	assert.ErrorContains(t, errorsByFile["also-ssh.yaml"][0], "management.ssh and management.flightctl are mutually exclusive")
}

func TestValidateEnabledConsistency(t *testing.T) {
	tests := []struct {
		name           string
		instances      map[string]*v1alphaConfig.ExporterInstance
		expectErrors   bool
		expectedCount  int
		errorSubstring string
	}{
		{
			name: "labels.enabled=false with spec.enabled nil (defaults true) - should fail",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						// Enabled is nil, defaults to true
						Labels: map[string]string{"enabled": "false"},
					},
				},
			},
			expectErrors:   true,
			expectedCount:  1,
			errorSubstring: "labels.enabled=\"false\" but spec.enabled is true",
		},
		{
			name: "labels.enabled=true with spec.enabled=false - should fail",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Enabled: ptr.To(false),
						Labels:  map[string]string{"enabled": "true"},
					},
				},
			},
			expectErrors:   true,
			expectedCount:  1,
			errorSubstring: "labels.enabled=\"true\" but spec.enabled is false",
		},
		{
			name: "labels.enabled=false with spec.enabled=false - consistent, should pass",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Enabled: ptr.To(false),
						Labels:  map[string]string{"enabled": "false"},
					},
				},
			},
			expectErrors: false,
		},
		{
			name: "labels.enabled=true with spec.enabled nil (defaults true) - consistent, should pass",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						// Enabled is nil, defaults to true
						Labels: map[string]string{"enabled": "true"},
					},
				},
			},
			expectErrors: false,
		},
		{
			name: "labels.enabled=true with spec.enabled=true - consistent, should pass",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Enabled: ptr.To(true),
						Labels:  map[string]string{"enabled": "true"},
					},
				},
			},
			expectErrors: false,
		},
		{
			name: "no labels.enabled set - should pass (no check needed)",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Labels: map[string]string{"app": "test"},
					},
				},
			},
			expectErrors: false,
		},
		{
			name: "no labels at all - should pass",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"test-exporter": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-exporter"},
					Spec:       v1alphaConfig.ExporterInstanceSpec{},
				},
			},
			expectErrors: false,
		},
		{
			name: "unmanaged exporter with mismatch - should be skipped",
			instances: map[string]*v1alphaConfig.ExporterInstance{
				"unmanaged-exporter": {
					ObjectMeta: metav1.ObjectMeta{
						Name: "unmanaged-exporter",
						Annotations: map[string]string{
							v1alphaConfig.UnmanagedAnnotation: "2026-02-01",
						},
					},
					Spec: v1alphaConfig.ExporterInstanceSpec{
						Enabled: ptr.To(false),
						Labels:  map[string]string{"enabled": "true"},
					},
				},
			},
			expectErrors: false,
		},
		{
			name:         "nil instance in map - should be skipped",
			instances:    map[string]*v1alphaConfig.ExporterInstance{"nil-instance": nil},
			expectErrors: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				Loaded: &config.LoadedLabConfig{
					ExporterInstances:       tt.instances,
					ExporterConfigTemplates: map[string]*v1alphaConfig.ExporterConfigTemplate{},
					SourceFiles: map[string]map[string]string{
						"ExporterInstance": {
							"test-exporter":      "test-exporter.yaml",
							"unmanaged-exporter": "unmanaged-exporter.yaml",
						},
					},
				},
			}

			errorsByFile := validateEnabledConsistency(cfg)

			if tt.expectErrors {
				totalErrors := 0
				for _, errs := range errorsByFile {
					totalErrors += len(errs)
				}
				assert.Equal(t, tt.expectedCount, totalErrors, "Expected %d error(s)", tt.expectedCount)
				if tt.errorSubstring != "" {
					found := false
					for _, errs := range errorsByFile {
						for _, err := range errs {
							if strings.Contains(err.Error(), tt.errorSubstring) {
								found = true
							}
						}
					}
					assert.True(t, found, "Expected error containing %q", tt.errorSubstring)
				}
			} else {
				assert.Empty(t, errorsByFile, "Expected no errors")
			}
		})
	}
}
