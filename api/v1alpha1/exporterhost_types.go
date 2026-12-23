/*
Copyright 2025.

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

package v1alpha1

import (
	"regexp"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ExporterHostSpec defines the desired state of ExporterHost.
type ExporterHostSpec struct {
	// LocationRef references the physical location of the exporter host.
	LocationRef LocationRef `json:"locationRef,omitempty"`

	// ContainerImage is the bootc OS image for the exporter host.
	ContainerImage string `json:"containerImage,omitempty"`

	// Addresses is a list of network addresses for the exporter host.
	Addresses []string `json:"addresses,omitempty"`

	// Power defines the power control configuration for the exporter host.
	Power Power `json:"power,omitempty"`

	// Management options for the exporter host, could be SSH access, flightctl device ids, etc..
	Management Management `json:"management,omitempty"`
}

type Management struct {
	// SSH holds the credentials that apply uses to manage this host over SSH.
	SSH *SSHCredentials `json:"ssh,omitempty"`
	// FlightCtl makes Flight Control deliver the exporter files to this host, instead of SSH.
	FlightCtl *FlightCtlDevice `json:"flightctl,omitempty"`
}

// FlightCtlDevice identifies the Flight Control device that represents an exporter host.
type FlightCtlDevice struct {
	// DeviceSelector holds labels of the host's device. It must match exactly one device.
	// Device names are key fingerprints that change when a host is reinstalled, so select the
	// device by a label, such as the alias label that the agent sets to the hostname.
	// +kubebuilder:validation:MinProperties=1
	DeviceSelector map[string]string `json:"deviceSelector"`
	// ManageBootc makes apply roll out spec.containerImage as the OS image of the device.
	ManageBootc bool `json:"manageBootc,omitempty"`
	// DrainTimeout is how long the host waits for its exporters to finish their leases before it
	// reboots into a new OS image. Set it to the longest lease that the exporters allow. When it runs
	// out, the host starts its exporters again and Flight Control fails the update. Defaults to 48h.
	// +optional
	DrainTimeout *metav1.Duration `json:"drainTimeout,omitempty"`
}

type SSHCredentials struct {
	// Host is the hostname or IP address for SSH access.
	Host string `json:"host,omitempty"`
	// User is the SSH username.
	User string `json:"user,omitempty"`
	// KeyFile is the path to the SSH private key file.
	KeyFile string `json:"keyFile,omitempty"`
	// SSHKeyData is the SSH private key data as a string.
	SSHKeyData string `json:"sshKeyData,omitempty"`
	// SSHKeyPassword is the password for encrypted SSH private keys.
	SSHKeyPassword string `json:"sshKeyPassword,omitempty"`
	// Password is the SSH password (if not using key-based auth).
	Password string `json:"password,omitempty"`
	// Port is the SSH port (default is 22).
	Port int `json:"port,omitempty"`
}

// LocationRef defines the physical location details.
type LocationRef struct {
	// Name is the name of the location (e.g., lab name).
	Name string `json:"name,omitempty"`
	// Rack is the rack identifier within the location.
	Rack string `json:"rack,omitempty"`
	// Tray is the tray identifier within the rack.
	Tray string `json:"tray,omitempty"`
}

// Power defines the power control configuration.
type Power struct {
	// SNMP defines the SNMP configuration for power control.
	SNMP SNMPPower `json:"snmp,omitempty"`
}

// SNMPPower defines SNMP specific power control parameters.
type SNMPPower struct {
	// Host is the hostname or IP address of the SNMP-enabled PDU.
	Host string `json:"host,omitempty"`
	// User is the SNMP username.
	User string `json:"user,omitempty"`
	// Password is the SNMP password.
	Password string `json:"password,omitempty"`
	// OID is the SNMP OID for controlling the power outlet.
	OID string `json:"oid,omitempty"`
	// Plug is the outlet/plug number on the PDU.
	Plug int `json:"plug,omitempty"`
}

// ExporterHostStatus defines the observed state of ExporterHost.
type ExporterHostStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ExporterHost is the Schema for the exporterhosts API.
type ExporterHost struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ExporterHostSpec   `json:"spec,omitempty"`
	Status ExporterHostStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// ExporterHostList contains a list of ExporterHost.
type ExporterHostList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ExporterHost `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ExporterHost{}, &ExporterHostList{})
}

var bootcImagePattern = regexp.MustCompile(`^\S+@(sha256:[a-f0-9]{64})$`)

// BootcImageDigest returns the pinned OS image digest, or an empty string for an unpinned image.
func (host *ExporterHost) BootcImageDigest() string {
	matches := bootcImagePattern.FindStringSubmatch(host.Spec.ContainerImage)
	if matches == nil {
		return ""
	}
	return matches[1]
}
