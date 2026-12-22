package ssh

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/container"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/exporter/template"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// BootcStatus represents the status of bootc upgrade
type BootcStatus int

const (
	BOOTC_UP_TO_DATE BootcStatus = iota
	BOOTC_UPDATING
	BOOTC_WILL_UPDATE
	BOOTC_NOT_MANAGED
)

const (
	noValuePlaceholder = "<no value>"
	systemdStateActive = "active"
)

type HostManager interface {
	Status() (string, error)
	NeedsUpdate() (bool, error)
	Diff() (string, error)
	Apply(exporterConfig *v1alpha1.ExporterConfigTemplate, dryRun, forceRestart bool) error
	RunHostCommand(command string) (*CommandResult, error)
	GetBootcStatus() BootcStatus
	HandleBootcUpgrade(dryRun bool) error
	SetWriter(w io.Writer)
	Close() error
}

// CommandResult represents the result of running a command via SSH
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type SSHHostManager struct {
	ExporterHost *v1alpha1.ExporterHost `json:"exporterHost,omitempty"`
	sshClient    *ssh.Client
	sftpClient   *sftp.Client
	mutex        *sync.Mutex
	writer       io.Writer
}

func NewSSHHostManager(exporterHost *v1alpha1.ExporterHost) (*SSHHostManager, error) {
	if exporterHost.Spec.Management.SSH == nil {
		return nil, fmt.Errorf("ExporterHost %q has no management.ssh", exporterHost.Name)
	}

	sshHm := &SSHHostManager{
		ExporterHost: exporterHost,
		mutex:        &sync.Mutex{},
		sshClient:    nil,
		sftpClient:   nil,
		writer:       os.Stdout,
	}

	sshClient, err := sshHm.createSshClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create SSH client for %q: %w", exporterHost.Name, err)
	}

	sftpClient, err := sftp.NewClient(sshClient)
	if err != nil {
		_ = sshClient.Close() // Close SSH client if SFTP client creation fails
		return nil, fmt.Errorf("failed to create SFTP client for %q: %w", exporterHost.Name, err)
	}

	sshHm.sshClient = sshClient
	sshHm.sftpClient = sftpClient
	return sshHm, nil
}

func (m *SSHHostManager) Status() (string, error) {
	result, err := m.runCommand("ls -la")
	if err != nil {
		return "", fmt.Errorf("failed to run status command for %q: %w", m.ExporterHost.Name, err)
	}

	// For now, return a simple status based on exit code
	if result.ExitCode == 0 {
		return "ok", nil
	}
	return fmt.Sprintf("error (exit code: %d)", result.ExitCode), nil
}

// runCommand executes a command on the remote host and returns the result
func (m *SSHHostManager) runCommand(command string) (*CommandResult, error) {
	if m.sshClient == nil {
		return nil, fmt.Errorf("sshClient is not initialized")
	}
	session, err := m.sshClient.NewSession()
	if err != nil {
		return nil, fmt.Errorf("failed to create SSH session for %q: %w", m.ExporterHost.Name, err)
	}
	defer func() {
		_ = session.Close() // nolint:errcheck
	}()

	stdout, err := session.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe for %q: %w", m.ExporterHost.Name, err)
	}

	stderr, err := session.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe for %q: %w", m.ExporterHost.Name, err)
	}

	// Capture stdout and stderr
	var stdoutBytes, stderrBytes []byte
	var stdoutErr, stderrErr error
	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		stdoutBytes, stdoutErr = io.ReadAll(stdout)
	}()
	go func() {
		defer wg.Done()
		stderrBytes, stderrErr = io.ReadAll(stderr)
	}()

	// Run the command
	err = session.Run(command)

	// Wait for stdout and stderr to be read
	wg.Wait()

	// Check for errors in reading stdout/stderr
	if stdoutErr != nil {
		return nil, fmt.Errorf("failed to read stdout for %q: %w", m.ExporterHost.Name, stdoutErr)
	}
	if stderrErr != nil {
		return nil, fmt.Errorf("failed to read stderr for %q: %w", m.ExporterHost.Name, stderrErr)
	}

	// Get exit code
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*ssh.ExitError); ok {
			exitCode = exitErr.ExitStatus()
		} else {
			// If it's not an exit error, return the error
			return nil, fmt.Errorf("failed to run command for %q: %w", m.ExporterHost.Name, err)
		}
	}
	err = nil

	if exitCode != 0 {
		err = fmt.Errorf("failed to run command for %q: %q", m.ExporterHost.Name, string(stderrBytes))
	}

	return &CommandResult{
		Stdout:   string(stdoutBytes),
		Stderr:   string(stderrBytes),
		ExitCode: exitCode,
	}, err
}

func (m *SSHHostManager) NeedsUpdate() (bool, error) {
	return false, nil
}

func (m *SSHHostManager) Diff() (string, error) {
	return "Not implemented yet", nil
}

func (m *SSHHostManager) Apply(exporterConfig *v1alpha1.ExporterConfigTemplate, dryRun, forceRestart bool) error {
	files, err := template.HostFiles(exporterConfig)
	if err != nil {
		return err
	}

	svcName := files.ExporterName

	changedContainer, err := m.reconcileFile(files.ContainerUnit.Path, files.ContainerUnit.Content, dryRun)
	if err != nil {
		return fmt.Errorf("failed to reconcile container systemd file: %w", err)
	}

	changedService, err := m.reconcileFile(files.ServiceUnit.Path, files.ServiceUnit.Content, dryRun)
	if err != nil {
		return fmt.Errorf("failed to reconcile service systemd file: %w", err)
	}

	changedExporterConfig, err := m.reconcileFile(files.Config.Path, files.Config.Content, dryRun)
	if err != nil {
		return fmt.Errorf("failed to reconcile exporter config file: %w", err)
	}

	if m.GetBootcStatus() == BOOTC_UPDATING {
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "        📄 Bootc upgrade in progress, would skip exporter service restarts/container updates\n")
		} else {
			_, _ = fmt.Fprintf(m.writer, "        ⚠️ Bootc upgrade in progress, skipping exporter service restarts/container updates\n")
		}
		return nil
	}

	changed := changedExporterConfig || changedContainer || changedService
	if changed && !dryRun {
		if _, err := m.runCommand("systemctl daemon-reload"); err != nil {
			return fmt.Errorf("failed to reload systemd: %w", err)
		}
		if changedService {
			if _, err := m.runCommand(fmt.Sprintf("systemctl enable %q", svcName)); err != nil {
				return fmt.Errorf("failed to enable exporter: %w", err)
			}
		}
	}
	return m.syncService(exporterConfig, changed, dryRun, forceRestart)
}

func (m *SSHHostManager) syncService(exporterConfig *v1alpha1.ExporterConfigTemplate, changed, dryRun, forceRestart bool) error {
	svcName := exporterConfig.Spec.ExporterMetadata.Name
	if forceRestart {
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "        📄 Would restart %s immediately without waiting for leases\n", svcName)
			return nil
		}
		if _, err := m.runCommand(fmt.Sprintf("systemctl restart %q", svcName)); err != nil {
			return fmt.Errorf("failed to force restart %s: %w", svcName, err)
		}
		_, _ = fmt.Fprintf(m.writer, "        ✅ Service %s restarted immediately\n", svcName)
		return nil
	}

	restartGracefully := func(serviceName string, dryRun bool) {
		if !dryRun {
			_, enableErr := m.runCommand(fmt.Sprintf("command -v podman >/dev/null 2>&1 && podman kill -s SIGHUP %q || systemctl kill -s SIGHUP %q", serviceName, serviceName))
			if enableErr != nil {
				_, _ = fmt.Fprintf(m.writer, "        ❌ Failed to signal %s: %v\n", serviceName, enableErr)
			} else {
				_, _ = fmt.Fprintf(m.writer, "        ✅ %s signalled to restart when not leased\n", serviceName)
			}
		} else {
			_, _ = fmt.Fprintf(m.writer, "        📄 Would trigger restart of %s\n", serviceName)
		}
	}

	if changed {
		if !dryRun {
			statusResult, _ := m.runCommand("systemctl is-active " + fmt.Sprintf("%q", svcName))
			serviceRunning := statusResult != nil && statusResult.ExitCode == 0 && strings.TrimSpace(statusResult.Stdout) == systemdStateActive

			if serviceRunning {
				restartGracefully(svcName, dryRun)
			} else {
				_, startErr := m.runCommand("systemctl start " + fmt.Sprintf("%q", svcName))
				if startErr != nil {
					_, _ = fmt.Fprintf(m.writer, "        ❌ Failed to start service %s: %v\n", svcName, startErr)
				} else {
					_, _ = fmt.Fprintf(m.writer, "        ✅ Service %s started\n", svcName)
				}
			}
		} else {
			_, _ = fmt.Fprintf(m.writer, "        📄 Would reload systemd and start/restart %s\n", svcName)
		}
	} else {
		// Check if service is running and start if needed
		statusResult, err := m.runCommand("systemctl is-active " + fmt.Sprintf("%q", svcName))
		serviceRunning := err == nil && strings.TrimSpace(statusResult.Stdout) == systemdStateActive

		if !serviceRunning {
			_, _ = fmt.Fprintf(m.writer, "        ⚠️ Service %s is not running...\n", svcName)
			if !dryRun {
				_, enableErr := m.runCommand("systemctl restart " + fmt.Sprintf("%q", svcName))
				if enableErr != nil {
					_, _ = fmt.Fprintf(m.writer, "        ❌ Failed to restart service %s: %v\n", svcName, enableErr)
				} else {
					_, _ = fmt.Fprintf(m.writer, "        ✅ Service %s restarted\n", svcName)
				}
			} else {
				_, _ = fmt.Fprintf(m.writer, "        📄 Would restart service %s\n", svcName)
			}
		} else {
			// Only check container version if service is running
			err = m.checkContainerVersion(exporterConfig, svcName, dryRun, restartGracefully)
			if err != nil {
				return fmt.Errorf("container version check failed: %w", err)
			}
		}
	}

	return nil
}

// checkContainerVersion checks if container needs updating using detailed version comparison
func (m *SSHHostManager) checkContainerVersion(exporterConfig *v1alpha1.ExporterConfigTemplate, svcName string, dryRun bool, restartService func(string, bool)) error {
	// Only check version for container-based exporters
	if exporterConfig.Spec.SystemdContainerTemplate == "" {
		return nil
	}

	// Check detailed version comparison (if we have container image info)
	if exporterConfig.Spec.ContainerImage != "" {
		return m.checkDetailedContainerVersion(exporterConfig.Spec.ContainerImage, svcName, dryRun, restartService)
	}

	// No container image specified, nothing to check
	return nil
}

// checkDetailedContainerVersion performs detailed version comparison using skopeo and podman inspect
func (m *SSHHostManager) checkDetailedContainerVersion(containerImage, svcName string, dryRun bool, restartService func(string, bool)) error {
	// Get expected version from registry
	expectedLabels, err := container.GetImageLabelsFromRegistry(containerImage)
	if err != nil {
		_, _ = fmt.Fprintf(m.writer, "        ⚠️ Could not check container version: %v\n", err)
		return nil // Don't fail the entire operation, just skip version check
	}

	if expectedLabels.IsEmpty() {
		_, _ = fmt.Fprintf(m.writer, "        ℹ️ No version info available for image %s\n", containerImage)
		return nil // Don't fail, just skip version check
	}

	// Get running container version
	runningLabels, err := m.getRunningContainerLabels(svcName)
	if err != nil {
		_, _ = fmt.Fprintf(m.writer, "        ⚠️ Could not check running container version: %v\n", err)
		return nil // Container might not be running yet, which is fine
	}

	// Compare versions
	if expectedLabels.Matches(runningLabels) {
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "        ✅ Exporter container image running latest version\n")
		}
		// In non-dry-run mode, print nothing for matching versions as requested
	} else {
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "        🔄 Would restart service for container update (running: %s, latest: %s)\n",
				runningLabels.String(), expectedLabels.String())
		} else {
			_, _ = fmt.Fprintf(m.writer, "        🔄 Restarting service for container update (running: %s, latest: %s)\n",
				runningLabels.String(), expectedLabels.String())
			restartService(svcName, dryRun)
		}
	}

	return nil
}

// getRunningContainerLabels gets container labels from running container
func (m *SSHHostManager) getRunningContainerLabels(serviceName string) (*container.ImageLabels, error) {
	// Try jumpstarter labels first, then fall back to OCI standard labels
	result, err := m.runCommand(fmt.Sprintf("podman inspect --format '{{index .Config.Labels \"jumpstarter.version\"}} {{index .Config.Labels \"jumpstarter.revision\"}} {{index .Config.Labels \"org.opencontainers.image.version\"}} {{index .Config.Labels \"org.opencontainers.image.revision\"}}' %s", serviceName))
	if err != nil {
		return nil, fmt.Errorf("failed to inspect container %s: %w", serviceName, err)
	}

	parts := strings.Fields(strings.TrimSpace(result.Stdout))
	// Pad with empty strings if we got fewer parts
	for len(parts) < 4 {
		parts = append(parts, "")
	}

	jumpstarterVersion := parts[0]  // jumpstarter.version
	jumpstarterRevision := parts[1] // jumpstarter.revision
	ociVersion := parts[2]          // org.opencontainers.image.version
	ociRevision := parts[3]         // org.opencontainers.image.revision

	// Clean up "<no value>" to empty string
	if jumpstarterVersion == noValuePlaceholder {
		jumpstarterVersion = ""
	}
	if jumpstarterRevision == noValuePlaceholder {
		jumpstarterRevision = ""
	}
	if ociVersion == noValuePlaceholder {
		ociVersion = ""
	}
	if ociRevision == noValuePlaceholder {
		ociRevision = ""
	}

	// Use jumpstarter labels if both exist, otherwise fall back to OCI labels
	var version, revision string
	if jumpstarterVersion != "" && jumpstarterRevision != "" {
		version = jumpstarterVersion
		revision = jumpstarterRevision
	} else {
		version = ociVersion
		revision = ociRevision
	}

	// Return labels even if only partially available (version OR revision can be empty)
	return &container.ImageLabels{
		Version:  version,
		Revision: revision,
	}, nil
}

// RunHostCommand implements the HostManager interface by exposing runCommand
func (m *SSHHostManager) RunHostCommand(command string) (*CommandResult, error) {
	return m.runCommand(command)
}

// sanitizeDiff removes sensitive information from diff output
func sanitizeDiff(diff string) string {
	// Regex patterns to match sensitive fields
	patterns := []struct {
		pattern     string
		replacement string
	}{
		// Match patterns like "token: value", "password: value", etc.
		{`(?i)(token|password|key|secret|api_key|auth_token|bearer_token|access_token|refresh_token|client_secret|private_key|passphrase|credential)(\s*[:=]\s*)([^\s\n]+)`, `${1}${2}<TOKEN>`},
		// Match patterns like "TOKEN=value", "PASSWORD=value", etc.
		{`(?i)(TOKEN|PASSWORD|KEY|SECRET|API_KEY|AUTH_TOKEN|BEARER_TOKEN|ACCESS_TOKEN|REFRESH_TOKEN|CLIENT_SECRET|PRIVATE_KEY|PASSPHRASE|CREDENTIAL)(\s*=\s*)([^\s\n]+)`, `${1}${2}<TOKEN>`},
		// Match patterns in double quotes like "token": "value"
		{`(?i)(")(token|password|key|secret|api_key|auth_token|bearer_token|access_token|refresh_token|client_secret|private_key|passphrase|credential)("\s*[:=]\s*")([^"]+)(")`, `${1}${2}${3}<TOKEN>${5}`},
		// Match patterns in single quotes like 'token': 'value'
		{`(?i)(')(token|password|key|secret|api_key|auth_token|bearer_token|access_token|refresh_token|client_secret|private_key|passphrase|credential)('\s*[:=]\s*')([^']+)(')`, `${1}${2}${3}<TOKEN>${5}`},
	}

	result := redactNested(diff)
	for _, p := range patterns {
		re := regexp.MustCompile(p.pattern)
		result = re.ReplaceAllString(result, p.replacement)
	}

	return result
}

// sensitiveKey matches the line of a key whose value is sensitive, such as "token:" or "- api_key:".
var sensitiveKey = regexp.MustCompile(`(?i)^\s*(?:-\s+)?["']?[\w.-]*(token|password|key|secret|passphrase|credential)["']?\s*:`)

// redactNested hides the lines nested under a sensitive key, such as the lines of a YAML block
// scalar after "token: |-", of a plain scalar folded over several lines or of a sequence. The
// patterns of sanitizeDiff only see the line of the key.
func redactNested(text string) string {
	lines := strings.Split(text, "\n")
	keyColumn := -1
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		indent := len(line) - len(trimmed)
		key, item := sequenceItem(trimmed)
		// YAML lets the items of a sequence start at the column of their key
		if keyColumn >= 0 && (trimmed == "" || indent > keyColumn || (indent == keyColumn && item)) {
			if trimmed != "" {
				lines[i] = line[:indent] + "<TOKEN>"
			}
			continue
		}
		keyColumn = -1
		if sensitiveKey.MatchString(line) {
			// The key of "- token:" starts after its dash
			keyColumn = len(line) - len(key)
		}
	}
	return strings.Join(lines, "\n")
}

// sequenceItem returns what follows the dash of a sequence item, or the trimmed line itself when it
// is not one.
func sequenceItem(trimmed string) (string, bool) {
	rest, ok := strings.CutPrefix(trimmed, "-")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return trimmed, false
	}
	return strings.TrimLeft(rest, " \t"), true
}

// ContentDiff returns the diff between two versions of a file, with sensitive values redacted.
// It redacts before diffing: cmp.Diff can split a long line into pieces that the patterns no
// longer match. The diff is empty when only redacted values differ.
func ContentDiff(existing, desired string) string {
	return cmp.Diff(sanitizeDiff(existing), sanitizeDiff(desired))
}

func (m *SSHHostManager) reconcileFile(path string, content string, dryRun bool) (bool, error) {
	// Check if file exists and read its content
	file, err := m.sftpClient.Open(path)
	if err != nil {
		// File doesn't exist
		if content == "" {
			// File doesn't exist and content is empty - nothing to do
			return false, nil
		}

		// File doesn't exist and content is not empty - create it
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "            📄 Would create file: %s\n", path)
			return true, nil
		}

		// Create parent directories if needed
		parentDir := filepath.Dir(path)
		if parentDir != "/" && parentDir != "." {
			err = m.sftpClient.MkdirAll(parentDir)
			if err != nil {
				return false, fmt.Errorf("failed to create parent directories for %s: %w", path, err)
			}
		}

		// Create the file
		newFile, err := m.sftpClient.Create(path)
		if err != nil {
			return false, fmt.Errorf("failed to create file %s: %w", path, err)
		}
		defer func() {
			_ = newFile.Close() // nolint:errcheck
		}()

		_, err = newFile.Write([]byte(content))
		if err != nil {
			return false, fmt.Errorf("failed to write content to %s: %w", path, err)
		}

		_, _ = fmt.Fprintf(m.writer, "            📄 Created file: %s\n", path)
		return true, nil
	}

	// File exists, read its content
	existingContent, err := io.ReadAll(file)
	_ = file.Close() // nolint:errcheck
	if err != nil {
		_, _ = fmt.Fprintf(m.writer, "Failed to read existing file %s: %v\n", path, err)
		return false, fmt.Errorf("failed to read existing file %s: %w", path, err)
	}

	// If content is empty, delete the file
	if content == "" {
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "            🗑️ Would delete file: %s\n", path)
			return true, nil
		}
		err = m.sftpClient.Remove(path)
		if err != nil {
			return false, fmt.Errorf("failed to delete file %s: %w", path, err)
		}
		_, _ = fmt.Fprintf(m.writer, "            🗑️  Deleted file: %s\n", path)
		return true, nil
	}

	// Check if content matches
	if string(existingContent) == content {
		// Content matches, no change needed
		return false, nil
	}

	// Content doesn't match, show diff and update the file
	_, _ = fmt.Fprintf(m.writer, "            📄 Changes for file: %s\n", path)
	if diff := ContentDiff(string(existingContent), content); diff != "" {
		_, _ = fmt.Fprintf(m.writer, "            Diff (-existing +new):\n%s\n", diff)
	}

	if dryRun {
		_, _ = fmt.Fprintf(m.writer, "            ✏️ Would update file: %s\n", path)
		return true, nil
	}

	updateFile, err := m.sftpClient.OpenFile(path, os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return false, fmt.Errorf("failed to open file %s for writing: %w", path, err)
	}
	defer func() {
		_ = updateFile.Close() // nolint:errcheck
	}()

	_, err = updateFile.Write([]byte(content))
	if err != nil {
		_, _ = fmt.Fprintf(m.writer, "Failed to write updated content to %s: %v\n", path, err)
		return false, fmt.Errorf("failed to write updated content to %s: %w", path, err)
	}

	_, _ = fmt.Fprintf(m.writer, "            ✏️ Updated file: %s\n", path)
	return true, nil
}

// GetBootcStatus checks the bootc status and returns the appropriate BootcStatus enum
func (m *SSHHostManager) GetBootcStatus() BootcStatus {
	// Check if bootc upgrade service is already running
	statusCmd, _ := m.RunHostCommand("systemctl is-active bootc-fetch-apply-updates.service bootc-fetch-apply-updates.timer")
	if statusCmd != nil {
		statuses := strings.Fields(statusCmd.Stdout)
		if len(statuses) == 2 &&
			(statuses[0] == systemdStateActive || statuses[0] == "activating" ||
				statuses[1] == systemdStateActive || statuses[1] == "activating") {
			return BOOTC_UPDATING
		}
	}

	// Check booted image
	bootcStdout, err := m.RunHostCommand("[ -f /run/ostree-booted ] && bootc upgrade --check")
	if err == nil && bootcStdout != nil && bootcStdout.ExitCode == 0 && bootcStdout.Stdout != "" {
		if strings.HasPrefix(bootcStdout.Stdout, "No changes") {
			return BOOTC_UP_TO_DATE
		} else {
			return BOOTC_WILL_UPDATE
		}
	}

	return BOOTC_NOT_MANAGED
}

// HandleBootcUpgrade handles bootc upgrade checking and execution
func (m *SSHHostManager) HandleBootcUpgrade(dryRun bool) error {
	status := m.GetBootcStatus()

	switch status {
	case BOOTC_UPDATING:
		_, _ = fmt.Fprintf(m.writer, "    ⚠️  Bootc upgrade in progress\n")
	case BOOTC_UP_TO_DATE:
		_, _ = fmt.Fprintf(m.writer, "    ✅ Bootc image is up to date\n")
	case BOOTC_WILL_UPDATE:
		if dryRun {
			_, _ = fmt.Fprintf(m.writer, "    📄 Would upgrade bootc image\n")
		} else {
			// Trigger bootc upgrade timer now. Assuming it uses manual activation (e.g. OnActiveSec=0, RandomizedDelaySec=1h, RemainAfterElapse=false)
			_, err := m.RunHostCommand("systemctl restart bootc-fetch-apply-updates.timer")
			if err != nil {
				return fmt.Errorf("error triggering bootc upgrade service: %w", err)
			}
			_, _ = fmt.Fprintf(m.writer, "    ✅ Bootc upgrade started\n")
			return nil
		}
	case BOOTC_NOT_MANAGED:
		_, _ = fmt.Fprintf(m.writer, "    ℹ️ Not a bootc managed host\n")
	}
	return nil
}

func (m *SSHHostManager) createSshClient() (*ssh.Client, error) {

	port := 22

	if m.ExporterHost.Spec.Management.SSH.Port != 0 {
		port = m.ExporterHost.Spec.Management.SSH.Port
	}

	// Create SSH client authentication methods
	auth := []ssh.AuthMethod{}
	if m.ExporterHost.Spec.Management.SSH.KeyFile != "" {
		key, err := os.ReadFile(m.ExporterHost.Spec.Management.SSH.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read SSH key file: %w", err)
		}
		var signer ssh.Signer
		if m.ExporterHost.Spec.Management.SSH.SSHKeyPassword != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(m.ExporterHost.Spec.Management.SSH.SSHKeyPassword))
			if err != nil {
				return nil, fmt.Errorf("failed to parse encrypted SSH private key from file: %w", err)
			}
		} else {
			signer, err = ssh.ParsePrivateKey(key)
			if err != nil {
				return nil, fmt.Errorf("failed to parse SSH private key from file: %w", err)
			}
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}

	if m.ExporterHost.Spec.Management.SSH.SSHKeyData != "" {
		var signer ssh.Signer
		var err error
		if m.ExporterHost.Spec.Management.SSH.SSHKeyPassword != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(m.ExporterHost.Spec.Management.SSH.SSHKeyData), []byte(m.ExporterHost.Spec.Management.SSH.SSHKeyPassword))
			if err != nil {
				return nil, fmt.Errorf("failed to parse encrypted SSH private key from sshKeyData: %w", err)
			}
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(m.ExporterHost.Spec.Management.SSH.SSHKeyData))
			if err != nil {
				return nil, fmt.Errorf("failed to parse SSH private key from sshKeyData: %w", err)
			}
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}

	if m.ExporterHost.Spec.Management.SSH.Password != "" {
		auth = append(auth, ssh.Password(m.ExporterHost.Spec.Management.SSH.Password))
	}

	// Check if SSH agent is running and use it if available
	agentSocket := os.Getenv("SSH_AUTH_SOCK")
	if agentSocket != "" {
		// Connect to the agent's socket.
		conn, err := net.Dial("unix", agentSocket)
		if err != nil {
			log.Printf("Failed to connect to SSH agent: %v", err)
		} else {
			defer conn.Close() // nolint:errcheck

			// Create a new agent client.
			agentClient := agent.NewClient(conn)

			auth = append(auth, ssh.PublicKeysCallback(agentClient.Signers))
		}
	}

	config := &ssh.ClientConfig{
		User:            m.ExporterHost.Spec.Management.SSH.User,
		Auth:            auth,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // Use a secure callback in production
		Timeout:         15 * time.Second,
	}

	client, err := ssh.Dial("tcp", fmt.Sprintf("%s:%d", m.ExporterHost.Spec.Management.SSH.Host, port), config)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to SSH host %s:%d: %w", m.ExporterHost.Spec.Management.SSH.Host, port, err)
	}
	return client, nil

}

func (m *SSHHostManager) Close() error {
	var sftpCloseError error = nil
	var sshCloseError error = nil
	if m.sftpClient != nil {
		sftpCloseError = m.sftpClient.Close()
	}
	if m.sshClient != nil {
		sshCloseError = m.sshClient.Close()
	}
	if sshCloseError != nil {
		return sshCloseError
	}

	if sftpCloseError != nil {
		return sftpCloseError
	}

	return nil
}

// SetWriter sets the output writer for this SSH host manager.
// By default, output goes to os.Stdout.
func (m *SSHHostManager) SetWriter(w io.Writer) {
	m.writer = w
}
