package workload

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// Workload types locked by docs/spec/data-model-spec.md §3.5.
// M3 supports TypeBinary and TypeSystemdService; M4 adds TypeDockerCompose and TypeSystemdTimer.
const (
	TypeBinary         = "binary"
	TypeSystemdService = "systemd_service"
	TypeDockerCompose  = "docker_compose"
	TypeSystemdTimer   = "systemd_timer"
)

// Workload desired_state values defined in docs/spec/data-model-spec.md §4.2.
const (
	DesiredStateRunning  = "running"
	DesiredStateStopped  = "stopped"
	DesiredStateEnabled  = "enabled"
	DesiredStateDisabled = "disabled"
)

// Workload observed_state values defined in docs/spec/data-model-spec.md §4.2.
const (
	ObservedStateUnknown       = "unknown"
	ObservedStateDeploying     = "deploying"
	ObservedStateRunning       = "running"
	ObservedStateStopped       = "stopped"
	ObservedStateFailed        = "failed"
	ObservedStateEnabled       = "enabled"
	ObservedStateDisabled      = "disabled"
	ObservedStateRemoving      = "removing"
	ObservedStateServerOffline = "server_offline"
)

// Default configuration values for M3 workloads.
const (
	DefaultDesiredState   = DesiredStateRunning
	DefaultRestartPolicy  = "on-failure"
	DefaultConfigFileMode = "0644"
)

// Workload represents a managed workload configuration and its API DTO representation.
// Per product specification, Env is stored in plaintext and returned on authenticated API responses,
// and empty Env always serializes as {} rather than null.
type Workload struct {
	ID                string            `json:"id"`
	ServerID          string            `json:"server_id"`
	Slug              string            `json:"slug"`
	Name              string            `json:"name"`
	Description       string            `json:"description"`
	Type              string            `json:"type"`
	Spec              json.RawMessage   `json:"spec"`
	Env               map[string]string `json:"env"`
	ConfigRevision    int               `json:"config_revision"`
	DeployedRevision  int               `json:"deployed_revision"`
	HasPendingChanges bool              `json:"has_pending_changes"`
	DesiredState      string            `json:"desired_state"`
	ObservedState     string            `json:"observed_state"`
	LastSyncedAt      *string           `json:"last_synced_at"`
	CreatedAt         string            `json:"created_at"`
	UpdatedAt         string            `json:"updated_at"`
}

// ConfigFile describes a configuration file rendered relative to <workload_dir>.
type ConfigFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Mode    string `json:"mode"`
}

// BinarySpec is the normalized type-specific configuration for TypeBinary workloads.
type BinarySpec struct {
	ArtifactID    string       `json:"artifact_id"`
	Args          []string     `json:"args,omitempty"`
	WorkingDir    string       `json:"working_dir,omitempty"`
	RunUser       string       `json:"run_user,omitempty"`
	RestartPolicy string       `json:"restart_policy"`
	ConfigFiles   []ConfigFile `json:"config_files,omitempty"`
}

// SystemdServiceSpec is the normalized type-specific configuration for TypeSystemdService workloads.
type SystemdServiceSpec struct {
	ExecStart        string            `json:"exec_start"`
	WorkingDir       string            `json:"working_dir,omitempty"`
	RunUser          string            `json:"run_user,omitempty"`
	RestartPolicy    string            `json:"restart_policy"`
	ExtraUnitOptions map[string]string `json:"extra_unit_options,omitempty"`
}

// CreateInput holds parameters for creating a new workload configuration.
type CreateInput struct {
	ServerID     string            `json:"server_id"`
	Slug         string            `json:"slug"`
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Type         string            `json:"type"`
	Spec         json.RawMessage   `json:"spec"`
	Env          map[string]string `json:"env"`
	DesiredState *string           `json:"desired_state"`
}

// PatchInput holds partial update fields for an existing workload configuration.
// Immutable fields (server_id, slug, type) are intentionally absent and rejected on JSON decode.
type PatchInput struct {
	Name         *string            `json:"name"`
	Description  *string            `json:"description"`
	Spec         *json.RawMessage   `json:"spec"`
	Env          *map[string]string `json:"env"`
	DesiredState *string            `json:"desired_state"`
}

// ListFilter narrows workload listing queries.
type ListFilter struct {
	ServerID string
	Type     string
}

// ManagedUnitName returns the StackPier-managed systemd service unit name for slug.
func ManagedUnitName(slug string) string {
	return "stackpier-" + slug + ".service"
}

// WorkloadDir returns the exclusive remote directory for a workload under managedRoot.
func WorkloadDir(managedRoot, slug string) string {
	return path.Join(managedRoot, "workloads", slug)
}

// DecodeBinarySpec parses a stored or normalized BinarySpec JSON payload.
func DecodeBinarySpec(raw json.RawMessage) (BinarySpec, error) {
	spec, err := parseAndValidateBinarySpec(raw)
	if err != nil {
		return BinarySpec{}, err
	}
	return spec, nil
}

// DecodeSystemdServiceSpec parses a stored or normalized SystemdServiceSpec JSON payload.
func DecodeSystemdServiceSpec(raw json.RawMessage) (SystemdServiceSpec, error) {
	spec, err := parseAndValidateSystemdServiceSpec(raw)
	if err != nil {
		return SystemdServiceSpec{}, err
	}
	return spec, nil
}

// UnmarshalJSON strictly decodes CreateInput, disallowing unknown fields and explicit JSON nulls.
func (c *CreateInput) UnmarshalJSON(data []byte) error {
	type alias CreateInput
	var aux alias
	rawFields, err := decodeStrictObjectNoNull(data, "", &aux)
	if err != nil {
		return err
	}
	if rawEnv, ok := rawFields["env"]; ok {
		if err := validateStrictStringMapJSON(rawEnv, "env"); err != nil {
			return err
		}
		if aux.Env == nil {
			aux.Env = make(map[string]string)
		}
	}
	*c = CreateInput(aux)
	return nil
}

// UnmarshalJSON strictly decodes PatchInput, disallowing unknown/immutable fields and explicit JSON nulls.
func (p *PatchInput) UnmarshalJSON(data []byte) error {
	type alias PatchInput
	var aux alias
	rawFields, err := decodeStrictObjectNoNull(data, "", &aux)
	if err != nil {
		return err
	}
	if rawEnv, ok := rawFields["env"]; ok {
		if err := validateStrictStringMapJSON(rawEnv, "env"); err != nil {
			return err
		}
		if aux.Env == nil {
			empty := make(map[string]string)
			aux.Env = &empty
		}
	}
	*p = PatchInput(aux)
	return nil
}

func decodeStrictObjectNoNull(data []byte, fieldPrefix string, dst any) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, validationError(fieldPrefix, "required", fmt.Sprintf("%s must not be empty", fieldLabel(fieldPrefix)))
	}
	if bytes.Equal(trimmed, []byte("null")) {
		reason := "null_value"
		if fieldPrefix == "" {
			reason = "null_body"
		}
		return nil, validationError(fieldPrefix, reason, fmt.Sprintf("%s must not be null", fieldLabel(fieldPrefix)))
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return nil, mapSpecJSONError(err, fieldPrefix)
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, validationError(fieldPrefix, "trailing_data", fmt.Sprintf("%s must contain a single JSON object", fieldLabel(fieldPrefix)))
	}

	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawFields); err != nil {
		return nil, mapSpecJSONError(err, fieldPrefix)
	}

	keys := make([]string, 0, len(rawFields))
	for k := range rawFields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if bytes.Equal(bytes.TrimSpace(rawFields[k]), []byte("null")) {
			fullField := joinFieldPath(fieldPrefix, k)
			return nil, validationError(fullField, "null_value", fmt.Sprintf("%s must not be null", fullField))
		}
	}

	return rawFields, nil
}

func validateStrictStringMapJSON(raw json.RawMessage, fieldPath string) error {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return validationError(fieldPath, "null_value", fmt.Sprintf("%s must not be null", fieldPath))
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return validationError(fieldPath, "invalid_type", fmt.Sprintf("%s must be a JSON object of strings", fieldPath))
	}
	keys := make([]string, 0, len(rawMap))
	for k := range rawMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := bytes.TrimSpace(rawMap[k])
		if bytes.Equal(val, []byte("null")) {
			entryField := joinFieldPath(fieldPath, k)
			return validationError(entryField, "null_value", fmt.Sprintf("%s must not be null", entryField))
		}
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			entryField := joinFieldPath(fieldPath, k)
			return validationError(entryField, "invalid_type", fmt.Sprintf("%s must be a string", entryField))
		}
	}
	return nil
}

func joinFieldPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	if name == "" {
		return prefix
	}
	return prefix + "." + name
}

func fieldLabel(fieldPath string) string {
	if strings.TrimSpace(fieldPath) == "" {
		return "request body"
	}
	return fieldPath
}
