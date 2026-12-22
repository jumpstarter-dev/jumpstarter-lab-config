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

package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/spf13/cobra"

	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/config"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/config_lint"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/host"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/instance"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/templating"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/unmanaged"
)

var applyCmd = &cobra.Command{
	Use:   "apply [config-file]",
	Short: "Apply configuration changes",
	Long: `Apply configuration changes to the jumpstarter controllers. ` +
		`Use --dry-run to verify changes before applying.`,
	Args:         cobra.MaximumNArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		forceRestart, _ := cmd.Flags().GetBool("force-restart")
		prune, _ := cmd.Flags().GetBool("prune")
		vaultPassFile, _ := cmd.Flags().GetString("vault-password-file")
		debugConfigs, _ := cmd.Flags().GetBool("debug-configs")
		filterClients, _ := cmd.Flags().GetString("filter-clients")
		filterExporters, _ := cmd.Flags().GetString("filter-exporters")
		printCredentials, _ := cmd.Flags().GetBool("print-exporter-credentials")
		parallel, _ := cmd.Flags().GetInt("parallel")
		flightctlConfig, _ := cmd.Flags().GetString("flightctl-config")
		bootcTimeout, _ := cmd.Flags().GetDuration("bootc-rollout-timeout")
		if bootcTimeout <= 0 {
			return fmt.Errorf("--bootc-rollout-timeout must be positive")
		}

		// Determine config file path
		configFilePath := defaultConfigFile
		if len(args) > 0 {
			configFilePath = args[0]
		}

		// Load the configuration file
		cfg, err := config.LoadConfig(configFilePath, vaultPassFile)
		if err != nil {
			return fmt.Errorf("error loading config file %s: %w", configFilePath, err)
		}

		config_lint.Validate(cfg)
		unmanagedSummary := unmanaged.ProcessUnmanagedExporters(cfg, dryRun, time.Now)

		tapplier, err := templating.NewTemplateApplier(cfg, nil)
		if err != nil {
			return fmt.Errorf("error creating template applier %w", err)
		}

		// Compile client filter regexp if provided
		var clientFilter *regexp.Regexp
		if filterClients != "" {
			clientFilter, err = regexp.Compile(filterClients)
			if err != nil {
				return fmt.Errorf("invalid client filter regexp '%s': %w", filterClients, err)
			}
		}

		// Compile exporter filter regexp if provided
		var exporterFilter *regexp.Regexp
		if filterExporters != "" {
			exporterFilter, err = regexp.Compile(filterExporters)
			if err != nil {
				return fmt.Errorf("invalid exporter filter regexp '%s': %w", filterExporters, err)
			}
		}

		if dryRun {
			fmt.Println("Dry run: Would apply changes to:")
			fmt.Println()
		} else {
			fmt.Println("Applying changes:")
			fmt.Println()
		}
		// create a serviceParametersMap to store the service parameters for the exporters in the jumpstarter instances
		serviceParametersMap := make(map[string]template.ServiceParameters)
		instances := make(map[string]*instance.Instance)

		for _, inst := range cfg.Loaded.JumpstarterInstances {
			instanceCopy := inst.DeepCopy()
			err = tapplier.Apply(instanceCopy)
			if err != nil {
				return fmt.Errorf("error applying template for %s: %w", inst.Name, err)
			}
			instanceClient, err := instance.NewInstance(instanceCopy, instanceCopy.Spec.Kubeconfig, dryRun, prune,
				printCredentials)
			if err != nil {
				return fmt.Errorf("error creating instance for %s: %w", inst.Name, err)
			}

			instances[inst.Name] = instanceClient

			if err := instanceClient.SyncClients(context.Background(), cfg, clientFilter); err != nil {
				return fmt.Errorf("error syncing clients for %s: %w", inst.Name, err)
			}

			if err := instanceClient.SyncPolicies(context.Background(), cfg); err != nil {
				return fmt.Errorf("error syncing policies for %s: %w", inst.Name, err)
			}

			instanceServiceParametersMap, err := instanceClient.SyncExporters(
				context.Background(),
				cfg,
				exporterFilter,
				unmanagedSummary.Exporters,
			)
			if err != nil {
				return fmt.Errorf("error syncing exporters for %s: %w", inst.Name, err)
			} else {
				// merge instanceServiceParametersMap into serviceParametersMap
				for k, v := range instanceServiceParametersMap {
					serviceParametersMap[k] = v
				}
			}
		}

		exporterHostSyncer := host.NewExporterHostSyncer(cfg, tapplier, serviceParametersMap, dryRun, prune, debugConfigs,
			forceRestart, exporterFilter, parallel, flightctlConfig, instances, bootcTimeout)

		err = exporterHostSyncer.SyncExporterHosts(cmd.Context())
		if err != nil {
			return fmt.Errorf("error syncing exporter hosts: %w", err)
		}

		if unmanagedSummary.Count() > 0 {
			if unmanagedSummary.OldestDays > 0 {
				_, _ = fmt.Fprintf(
					os.Stderr,
					"\n⚠️  Warning: %d exporter(s) are unmanaged (oldest: %d day(s)). "+
						"They were skipped for sync.\n",
					unmanagedSummary.Count(), unmanagedSummary.OldestDays,
				)
			} else {
				_, _ = fmt.Fprintf(
					os.Stderr,
					"\n⚠️  Warning: %d exporter(s) are unmanaged. They were skipped for sync.\n",
					unmanagedSummary.Count(),
				)
			}
		}

		return nil
	},
}

func init() {
	// Add flags to apply command
	applyCmd.Flags().Bool("dry-run", false, "Show what would be applied without making changes")
	applyCmd.Flags().Bool("force-restart", false,
		"Restart selected SSH-managed exporters immediately, even if unchanged (interrupts active leases)")
	applyCmd.Flags().Bool("prune", false, "Delete resources that are no longer defined in configuration")
	applyCmd.Flags().String("vault-password-file", "", "Path to the vault password file for decrypting variables")
	applyCmd.Flags().Bool("debug-configs", false, "Show debug configs")
	applyCmd.Flags().String("filter-clients", "", "Regexp pattern to filter clients by name")
	applyCmd.Flags().String("filter-exporters", "", "Regexp pattern to filter exporters by name")
	applyCmd.Flags().Bool("print-exporter-credentials", false, "Print connection details for exporters")
	applyCmd.Flags().Int("parallel", 10, "Number of hosts to process in parallel during ssh operation (0 for sequential)")
	applyCmd.Flags().Duration("bootc-rollout-timeout", time.Hour,
		"Maximum time per Flight Control host for draining and updating bootc")
	applyCmd.Flags().String("flightctl-config", "",
		"Path to the flightctl client config written by 'flightctl login' (default: where the flightctl CLI keeps it)")

	rootCmd.AddCommand(applyCmd)
}
