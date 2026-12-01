package server

// Server connection status enum values defined in docs/spec/data-model-spec.md §4.1.
const (
	StatusUnknown = "unknown"
	StatusOnline  = "online"
	StatusOffline = "offline"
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
	Sudo          bool `json:"sudo"`
	Systemd       bool `json:"systemd"`
	DockerCompose bool `json:"docker_compose"`
}

// Server represents a managed Linux server record and its API DTO representation.
// Per product specification, SSHSecret and SSHPassphrase are stored in plaintext
// and returned on authenticated API responses, but must never be written to logs
// or error details.
type Server struct {
	ID                 string       `json:"id"`
	Name               string       `json:"name"`
	Host               string       `json:"host"`
	Port               int          `json:"port"`
	Username           string       `json:"username"`
	AuthType           string       `json:"auth_type"`
	SSHSecret          string       `json:"ssh_secret"`
	SSHPassphrase      string       `json:"ssh_passphrase"`
	HostKeyFingerprint string       `json:"host_key_fingerprint"`
	UseSudo            bool         `json:"use_sudo"`
	ManagedRoot        string       `json:"managed_root"`
	MonitorEnabled     bool         `json:"monitor_enabled"`
	MonitorIntervalSec int          `json:"monitor_interval_sec"`
	Status             string       `json:"status"`
	LastError          string       `json:"last_error"`
	OSInfo             string       `json:"os_info"`
	Arch               string       `json:"arch"`
	CPUCores           int          `json:"cpu_cores"`
	MemoryTotalBytes   int64        `json:"memory_total_bytes"`
	Capabilities       Capabilities `json:"capabilities"`
	LastSeenAt         *string      `json:"last_seen_at"`
	CreatedAt          string       `json:"created_at"`
	UpdatedAt          string       `json:"updated_at"`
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
