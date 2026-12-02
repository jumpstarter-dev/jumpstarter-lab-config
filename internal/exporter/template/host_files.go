package template

import (
	"fmt"
	"io/fs"
	"path"
	"strings"

	v1alpha1 "github.com/jumpstarter-dev/jumpstarter-lab-config/api/v1alpha1"
	"github.com/jumpstarter-dev/jumpstarter-lab-config/internal/config"
)

// HostFile is a file an exporter needs on its host. Empty Content means the file must not exist.
type HostFile struct {
	Path    string
	Content string
	// Mode is the permission mode the file needs. Only the flightctl backend applies it:
	// over SSH a file keeps the mode it was created with.
	Mode fs.FileMode
}

// ExporterHostFiles are the files that carry one exporter on its host.
type ExporterHostFiles struct {
	// ExporterName is the exporter and systemd unit name.
	ExporterName  string
	ContainerUnit HostFile
	ServiceUnit   HostFile
	Config        HostFile
}

// HostFiles returns where a rendered exporter template lives on the exporter host.
func HostFiles(exporterConfig *v1alpha1.ExporterConfigTemplate) (ExporterHostFiles, error) {
	spec := exporterConfig.Spec
	if spec.SystemdContainerTemplate != "" && spec.SystemdServiceTemplate != "" {
		return ExporterHostFiles{}, fmt.Errorf(
			"both SystemdContainerTemplate and SystemdServiceTemplate specified - only one should be used")
	}

	name := spec.ExporterMetadata.Name
	return ExporterHostFiles{
		ExporterName: name,
		ContainerUnit: HostFile{
			Path:    "/etc/containers/systemd/" + name + ".container",
			Content: spec.SystemdContainerTemplate,
			Mode:    0o644,
		},
		ServiceUnit: HostFile{
			Path:    "/etc/systemd/system/" + name + ".service",
			Content: spec.SystemdServiceTemplate,
			Mode:    0o644,
		},
		Config: HostFile{
			Path:    "/etc/jumpstarter/exporters/" + name + ".yaml",
			Content: spec.ConfigTemplate,
			// The exporter config holds the exporter token
			Mode: 0o600,
		},
	}, nil
}

// ExporterOfHostFile returns the exporter that a file at filePath belongs to, when HostFiles puts
// files of exporters there.
func ExporterOfHostFile(filePath string) (string, bool) {
	name := strings.TrimSuffix(path.Base(filePath), path.Ext(filePath))
	// Without templates for both kinds of unit, HostFiles does not fail
	files, _ := HostFiles(&v1alpha1.ExporterConfigTemplate{Spec: v1alpha1.ExporterConfigTemplateSpec{
		ExporterMetadata: v1alpha1.ExporterMeta{Name: name},
	}})
	for _, file := range []HostFile{files.ContainerUnit, files.ServiceUnit, files.Config} {
		if file.Path == filePath {
			return name, true
		}
	}
	return "", false
}

// ServiceName returns the name of the exporter on its host: the name of its systemd unit and its files.
func ServiceName(cfg *config.Config, exporterInstance *v1alpha1.ExporterInstance) (string, error) {
	et, err := NewExporterInstanceTemplater(cfg, exporterInstance)
	if err != nil {
		return "", err
	}
	rendered, err := et.RenderTemplateConfig()
	if err != nil {
		return "", err
	}
	return rendered.Spec.ExporterMetadata.Name, nil
}
