package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// Server connection status enum values defined in docs/spec/data-model-spec.md §4.1.
const (
	StatusUnknown      = "unknown"
	StatusOnline       = "online"
	StatusOffline      = "offline"
	StatusRootRequired = "root_required"
)

// Default and boundary configuration constants for server records.
const (
	DefaultPort               = 22
	DefaultManagedRoot        = "/opt/stackpier"
	DefaultMonitorIntervalSec = 30
	DefaultProbeTimeoutSec    = 10
	MinMonitorIntervalSec     = 5
	MinPort                   = 1
	MaxPort                   = 65535
)

// Capabilities records the remote host feature flags discovered during Probe.
type Capabilities struct {
	Systemd       bool `json:"systemd"`
	DockerCompose bool `json:"docker_compose"`
}

// Server represents a managed Linux server record and its API DTO representation.
// SSH credentials are accepted through CreateInput and PatchInput only.
// Keep them available for remote operations but out of all server responses.
type Server struct {
	Deletion              *DeletionProgress `json:"deletion,omitempty"`
	observationGeneration int64
	ID                    string       `json:"id"`
	Name                  string       `json:"name"`
	Host                  string       `json:"host"`
	Port                  int          `json:"port"`
	Username              string       `json:"username"`
	AuthType              string       `json:"auth_type"`
	SSHSecret             string       `json:"-"`
	SSHPassphrase         string       `json:"-"`
	HostKeyFingerprint    string       `json:"host_key_fingerprint"`
	UseSudo               bool         `json:"-"`
	ManagedRoot           string       `json:"managed_root"`
	BackupCacheRoot       string       `json:"backup_cache_root"`
	BackupLocalStream     bool         `json:"backup_local_stream"`
	MonitorEnabled        bool         `json:"monitor_enabled"`
	MonitorIntervalSec    int          `json:"monitor_interval_sec"`
	Status                string       `json:"status"`
	LastError             string       `json:"last_error"`
	OSInfo                string       `json:"os_info"`
	Arch                  string       `json:"arch"`
	CPUCores              int          `json:"cpu_cores"`
	MemoryTotalBytes      int64        `json:"memory_total_bytes"`
	Capabilities          Capabilities `json:"capabilities"`
	LastSeenAt            *string      `json:"last_seen_at"`
	CreatedAt             string       `json:"created_at"`
	UpdatedAt             string       `json:"updated_at"`
}

// CreateInput holds parameters for creating a new server record.
// Optional fields use pointers so explicit invalid values (e.g. port: 0 or
// managed_root: "") are rejected rather than silently defaulted.
type CreateInput struct {
	Name               string  `json:"name"`
	Host               string  `json:"host"`
	Port               *int    `json:"port"`
	Username           string  `json:"username"`
	AuthType           string  `json:"auth_type"`
	SSHSecret          string  `json:"ssh_secret"`
	SSHPassphrase      string  `json:"ssh_passphrase"`
	UseSudo            *bool   `json:"use_sudo"`
	ManagedRoot        *string `json:"managed_root"`
	BackupCacheRoot    *string `json:"backup_cache_root"`
	BackupLocalStream  *bool   `json:"backup_local_stream"`
	MonitorEnabled     *bool   `json:"monitor_enabled"`
	MonitorIntervalSec *int    `json:"monitor_interval_sec"`
}

// PatchInput holds partial update fields for an existing server record.
// Nil pointer fields preserve their existing stored values.
type PatchInput struct {
	Name               *string `json:"name"`
	Host               *string `json:"host"`
	Port               *int    `json:"port"`
	Username           *string `json:"username"`
	AuthType           *string `json:"auth_type"`
	SSHSecret          *string `json:"ssh_secret"`
	SSHPassphrase      *string `json:"ssh_passphrase"`
	UseSudo            *bool   `json:"use_sudo"`
	ManagedRoot        *string `json:"managed_root"`
	BackupCacheRoot    *string `json:"backup_cache_root"`
	BackupLocalStream  *bool   `json:"backup_local_stream"`
	MonitorEnabled     *bool   `json:"monitor_enabled"`
	MonitorIntervalSec *int    `json:"monitor_interval_sec"`
}

// ProbeUpdate carries host metadata and capability flags persisted after a successful probe.
type ProbeUpdate struct {
	OSInfo           string
	Arch             string
	CPUCores         int
	MemoryTotalBytes int64
	Capabilities     Capabilities
	LastSeenAt       string
	UpdatedAt        string
}

// UnmarshalJSON strictly decodes CreateInput, disallowing unknown fields and explicit JSON null values.
func (c *CreateInput) UnmarshalJSON(data []byte) error {
	type alias CreateInput
	var aux alias
	if err := decodeStrictNoNull(data, &aux); err != nil {
		return err
	}
	*c = CreateInput(aux)
	return nil
}

// UnmarshalJSON strictly decodes PatchInput, disallowing unknown fields and explicit JSON null values.
func (p *PatchInput) UnmarshalJSON(data []byte) error {
	type alias PatchInput
	var aux alias
	if err := decodeStrictNoNull(data, &aux); err != nil {
		return err
	}
	*p = PatchInput(aux)
	return nil
}

func decodeStrictNoNull(data []byte, dst any) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return validationError("", "null_body", "request body must not be null")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}

	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawFields); err != nil {
		return err
	}

	keys := make([]string, 0, len(rawFields))
	for k := range rawFields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if bytes.Equal(bytes.TrimSpace(rawFields[k]), []byte("null")) {
			return validationError(k, "null_value", fmt.Sprintf("%s must not be null", k))
		}
	}
	return nil
}
