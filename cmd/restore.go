package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/restore"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func confirmRestore(cmd *cobra.Command, target restore.State) error {
	const prompt = "\nContext:   %s\nServer:    %s\nNamespace: %s\nType the context name to confirm restore: "
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), prompt, target.Context, target.Server, target.Namespace); err != nil {
		return fmt.Errorf("restore cancelled: could not display confirmation: %w", err)
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil {
		return fmt.Errorf("restore cancelled: could not read confirmation: %w", err)
	}
	if strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") != target.Context {
		return fmt.Errorf("restore cancelled: context name does not match")
	}
	return nil
}

func init() {
	var o restore.Options
	var key, extract, resume string
	cmd := &cobra.Command{
		Use:          "restore [ARCHIVE.tar.gz.enc | DIRECTORY]",
		Short:        "Restore a Jumpstarter backup or extract it offline",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			if resume != "" {
				if len(args) != 0 || extract != "" || o.Context != "" || o.Namespace != "" || cmd.Flags().Changed("state-file") {
					return fmt.Errorf("--resume uses the backup, context and namespace in the state file")
				}
				o.State, err = restore.ReadState(resume)
				if err != nil {
					return err
				}
				o.Resume, o.StateFile = true, resume
			} else {
				if len(args) != 1 {
					return fmt.Errorf("provide a backup archive, extracted directory or --resume FILE")
				}
				o.Path, err = filepath.Abs(args[0])
				if err != nil {
					return err
				}
			}
			if extract != "" && (o.DryRun || o.Phase != restore.PhaseAll) {
				return fmt.Errorf("--extract-only cannot be combined with --phase or --dry-run")
			}
			out := cmd.OutOrStdout()
			if f, ok := out.(*os.File); ok && !o.Verbose && os.Getenv("TERM") != "dumb" {
				width, _, err := term.GetSize(int(f.Fd()))
				o.Progress = err == nil && width >= 68
			}
			_, _ = fmt.Fprintf(out, "Reading backup %s\n", o.Path)
			b, err := restore.Open(cmd.Context(), o.Path, key)
			if err != nil {
				return err
			}
			if extract != "" {
				if err := b.Extract(extract); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "Extracted %d files to %s\n", len(b), extract)
				return nil
			}
			if o.Context == "" || o.Namespace == "" {
				return fmt.Errorf("--context and --namespace are required")
			}
			cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
				clientcmd.NewDefaultClientConfigLoadingRules(),
				&clientcmd.ConfigOverrides{CurrentContext: o.Context},
			).ClientConfig()
			if err != nil {
				return err
			}
			if o.Resume && o.Server != cfg.Host {
				return fmt.Errorf("checkpoint API server differs from current context")
			}
			o.Server = cfg.Host
			cfg.QPS, cfg.Burst = 30, 50
			c, err := client.New(cfg, client.Options{})
			if err != nil {
				return err
			}
			o.Confirm = func(target restore.State) error { return confirmRestore(cmd, target) }
			return restore.Run(cmd.Context(), c, b, o, out)
		},
	}
	f := cmd.Flags()
	f.StringVar(&key, "key-file", ".vault_pass", "Passphrase file for OpenSSL")
	f.StringVar(&extract, "extract-only", "", "Extract into a new directory without Kubernetes access")
	f.StringVar(&o.Context, "context", "", "Target kubeconfig context")
	f.StringVarP(&o.Namespace, "namespace", "n", "", "Backup and target namespace")
	f.StringVar(&o.StateFile, "state-file", "restore-state.yaml", "New checkpoint file")
	f.StringVar(&resume, "resume", "", "Continue from a checkpoint file")
	f.StringVar(&o.Phase, "phase", restore.PhaseAll, "all, prepare, resources or resume")
	f.BoolVar(&o.DryRun, "dry-run", false, "Validate backup and target without writing")
	f.BoolVarP(&o.Verbose, "verbose", "v", false, "Show individual resource operations instead of progress bars")
	rootCmd.AddCommand(cmd)
}
