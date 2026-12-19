package inventory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	ExpectedAPIVersion = "chaos.ar-imms/v1"
	ExpectedKind       = "Inventory"

	KindHost      = "host"
	KindContainer = "container"
	KindService   = "service"

	DriverLocal = "local"
	DriverSSH   = "ssh"
)

// Labels holds scalar key=value labels plus an optional tags list parsed from YAML.
type Labels struct {
	Values map[string]string `json:"values,omitempty"`
	Tags   []string          `json:"tags,omitempty"`
}

// UnmarshalYAML supports scalar labels alongside `tags: [...]` in a single YAML mapping.
func (l *Labels) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("labels must be a YAML mapping")
	}
	l.Values = make(map[string]string)
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		valNode := value.Content[i+1]
		if key == "tags" && valNode.Kind == yaml.SequenceNode {
			for _, item := range valNode.Content {
				l.Tags = append(l.Tags, item.Value)
			}
			continue
		}
		if valNode.Kind != yaml.ScalarNode {
			return fmt.Errorf("label %q must be a scalar string (only 'tags' may be a list)", key)
		}
		l.Values[key] = valNode.Value
	}
	return nil
}

// MarshalYAML renders Labels back to a flat YAML mapping.
func (l Labels) MarshalYAML() (any, error) {
	out := make(map[string]any, len(l.Values)+1)
	for k, v := range l.Values {
		out[k] = v
	}
	if len(l.Tags) > 0 {
		out["tags"] = l.Tags
	}
	return out, nil
}

// Metadata identifies an Inventory document.
type Metadata struct {
	Name string `yaml:"name"`
}

// Inventory declares hosts, containers, and infrastructure services.
type Inventory struct {
	APIVersion string      `yaml:"apiVersion"`
	Kind       string      `yaml:"kind"`
	Metadata   Metadata    `yaml:"metadata"`
	StateDir   string      `yaml:"state_dir,omitempty"`
	Hosts      []Host      `yaml:"hosts"`
	Containers []Container `yaml:"containers,omitempty"`
	Services   []Service   `yaml:"services,omitempty"`

	SHA256 string `yaml:"-" json:"-"`
}

// Host represents a local or SSH-accessible physical/VM host.
type Host struct {
	Name       string           `yaml:"name"`
	NodeID     string           `yaml:"node_id,omitempty" json:"node_id,omitempty"`
	Connection ConnectionConfig `yaml:"connection"`
	Agent      AgentConfig      `yaml:"agent,omitempty"`
	Labels     Labels           `yaml:"labels"`
	Telemetry  TelemetryConfig  `yaml:"telemetry,omitempty"`
}

// ConnectionConfig describes how to execute commands on a host.
type ConnectionConfig struct {
	Driver       string `yaml:"driver"`
	Address      string `yaml:"address,omitempty"`
	User         string `yaml:"user,omitempty"`
	IdentityFile string `yaml:"identity_file,omitempty"`
	KnownHosts   string `yaml:"known_hosts,omitempty"`
}

// AgentConfig locates the chaos-runner binary on a host.
type AgentConfig struct {
	Path string `yaml:"path,omitempty"`
}

// TelemetryConfig stores host-specific observability labels.
type TelemetryConfig struct {
	PrometheusHostLabel string `yaml:"prometheus_host_label,omitempty"`
}

// Container declares a Docker container running on a Host.
type Container struct {
	Name      string            `yaml:"name"`
	Host      string            `yaml:"host"`
	Resolve   ResolveSpec       `yaml:"resolve"`
	Labels    Labels            `yaml:"labels"`
	Endpoints map[string]string `yaml:"endpoints,omitempty"`
	Network   *NetworkRef       `yaml:"network,omitempty"`
}

// ResolveSpec identifies a running container via Docker Compose labels or explicit name.
type ResolveSpec struct {
	ComposeProject string `yaml:"compose_project,omitempty" json:"compose_project,omitempty"`
	ComposeService string `yaml:"compose_service,omitempty" json:"compose_service,omitempty"`
	ContainerName  string `yaml:"container_name,omitempty" json:"container_name,omitempty"`
}

// NetworkRef associates a container with a network proxy service (e.g. Toxiproxy).
type NetworkRef struct {
	Proxy     string `yaml:"proxy" json:"proxy"`
	ProxyName string `yaml:"proxy_name" json:"proxy_name"`
}

// Service declares an auxiliary service (e.g. Toxiproxy) running on a Host.
type Service struct {
	Name      string            `yaml:"name"`
	Host      string            `yaml:"host"`
	Labels    Labels            `yaml:"labels"`
	Endpoints map[string]string `yaml:"endpoints,omitempty"`
}

// TargetRef is a resolved node passed to Fault implementations and recorded in Handles.
type TargetRef struct {
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Host        string            `json:"host"`
	NodeID      string            `json:"node_id,omitempty"`
	ContainerID string            `json:"container_id,omitempty"`
	Resolve     *ResolveSpec      `json:"resolve,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Tags        []string          `json:"tags,omitempty"`
	Endpoints   map[string]string `json:"endpoints,omitempty"`
	Network     *NetworkRef       `json:"network,omitempty"`
}

// LoadFile reads, parses, hashes, and validates an Inventory YAML file.
func LoadFile(path string) (*Inventory, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read inventory %s: %w", path, err)
	}
	return Parse(raw)
}

// Parse unmarshals raw YAML bytes into an Inventory and validates it.
func Parse(raw []byte) (*Inventory, error) {
	var inv Inventory
	if err := yaml.Unmarshal(raw, &inv); err != nil {
		return nil, fmt.Errorf("parse inventory: %w", err)
	}
	sum := sha256.Sum256(raw)
	inv.SHA256 = hex.EncodeToString(sum[:])
	if inv.StateDir == "" {
		inv.StateDir = ".chaos/state"
	}
	for i := range inv.Hosts {
		if inv.Hosts[i].Labels.Values == nil {
			inv.Hosts[i].Labels.Values = make(map[string]string)
		}
		if inv.Hosts[i].Connection.Driver == DriverLocal &&
			strings.EqualFold(inv.Hosts[i].Labels.Values["os"], "auto") {
			inv.Hosts[i].Labels.Values["os"] = runtime.GOOS
		}
	}
	if err := inv.Validate(); err != nil {
		return nil, err
	}
	return &inv, nil
}

// Validate checks structural integrity, host references, and SSH security settings.
func (inv *Inventory) Validate() error {
	if inv.APIVersion != ExpectedAPIVersion {
		return fmt.Errorf("apiVersion=%q, want %q", inv.APIVersion, ExpectedAPIVersion)
	}
	if inv.Kind != ExpectedKind {
		return fmt.Errorf("kind=%q, want %q", inv.Kind, ExpectedKind)
	}
	if strings.TrimSpace(inv.Metadata.Name) == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if len(inv.Hosts) == 0 {
		return fmt.Errorf("inventory must define at least one host")
	}

	hostNames := make(map[string]struct{}, len(inv.Hosts))
	for _, h := range inv.Hosts {
		if strings.TrimSpace(h.Name) == "" {
			return fmt.Errorf("host name is required")
		}
		if _, dup := hostNames[h.Name]; dup {
			return fmt.Errorf("duplicate host name %q", h.Name)
		}
		hostNames[h.Name] = struct{}{}

		switch h.Connection.Driver {
		case DriverLocal:
		case DriverSSH:
			if strings.TrimSpace(h.Connection.Address) == "" {
				return fmt.Errorf("host %q: ssh connection.address is required", h.Name)
			}
			if strings.TrimSpace(h.Connection.User) == "" {
				return fmt.Errorf("host %q: ssh connection.user is required", h.Name)
			}
			if strings.TrimSpace(h.Connection.KnownHosts) == "" {
				return fmt.Errorf("host %q: ssh connection.known_hosts is required for strict host key checking", h.Name)
			}
		default:
			return fmt.Errorf("host %q: unknown connection driver %q", h.Name, h.Connection.Driver)
		}
	}

	svcNames := make(map[string]struct{}, len(inv.Services))
	for _, s := range inv.Services {
		if strings.TrimSpace(s.Name) == "" {
			return fmt.Errorf("service name is required")
		}
		if _, dup := svcNames[s.Name]; dup {
			return fmt.Errorf("duplicate service name %q", s.Name)
		}
		svcNames[s.Name] = struct{}{}
		if _, ok := hostNames[s.Host]; !ok {
			return fmt.Errorf("service %q references unknown host %q", s.Name, s.Host)
		}
	}

	contNames := make(map[string]struct{}, len(inv.Containers))
	for _, c := range inv.Containers {
		if strings.TrimSpace(c.Name) == "" {
			return fmt.Errorf("container name is required")
		}
		if _, dup := contNames[c.Name]; dup {
			return fmt.Errorf("duplicate container name %q", c.Name)
		}
		contNames[c.Name] = struct{}{}
		if _, ok := hostNames[c.Host]; !ok {
			return fmt.Errorf("container %q references unknown host %q", c.Name, c.Host)
		}
		if c.Resolve.ContainerName == "" && (c.Resolve.ComposeProject == "" || c.Resolve.ComposeService == "") {
			return fmt.Errorf("container %q: resolve requires compose_project+compose_service or container_name", c.Name)
		}
		if c.Network != nil && c.Network.Proxy != "" {
			if _, ok := svcNames[c.Network.Proxy]; !ok {
				return fmt.Errorf("container %q references unknown proxy service %q", c.Name, c.Network.Proxy)
			}
		}
	}
	return nil
}

// HostByName returns the Host with name if present.
func (inv *Inventory) HostByName(name string) (Host, bool) {
	for _, h := range inv.Hosts {
		if h.Name == name {
			return h, true
		}
	}
	return Host{}, false
}

// ServiceByName returns the Service with name if present.
func (inv *Inventory) ServiceByName(name string) (Service, bool) {
	for _, s := range inv.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}
