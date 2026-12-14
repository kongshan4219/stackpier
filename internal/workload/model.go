package workload

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"sort"
	"strings"
)

// Workload types locked by docs/spec/data-model-spec.md §3.5.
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

// Systemd timer schedule_type values defined in docs/spec/remote-runtime-spec.md §3.4.
const (
	ScheduleTypeOnCalendar = "on_calendar"
	ScheduleTypeCron       = "cron"
)

// Default configuration values for workloads.
const (
	DefaultDesiredState   = DesiredStateRunning
	DefaultRestartPolicy  = "on-failure"
	DefaultConfigFileMode = "0644"
)

// Workload represents a managed workload configuration and its API DTO representation.
// Per product specification, Env is stored in plaintext and returned on authenticated API responses,
// and empty Env always serializes as {} rather than null.
type Workload struct {
	ID                string `json:"id"`
	ProjectStatus     `json:"-"`
	ServerID          string            `json:"server_id"`
	Slug              string            `json:"slug"`
	Name              string            `json:"name"`
	Description       string            `json:"description"`
	Type              string            `json:"type"`
	Spec              json.RawMessage   `json:"spec"`
	Env               map[string]string `json:"env"`
	DataMappings      DataMappings      `json:"data_mappings"`
	ConfigRevision    int               `json:"config_revision"`
	DeployedRevision  int               `json:"deployed_revision"`
	HasPendingChanges bool              `json:"has_pending_changes"`
	DesiredState      string            `json:"desired_state"`
	ObservedState     string            `json:"observed_state"`
	LastSyncedAt      *string           `json:"last_synced_at"`
	CreatedAt         string            `json:"created_at"`
	UpdatedAt         string            `json:"updated_at"`
}

// MarshalJSON exposes the protocol fields alongside the original API aliases.
func (w Workload) MarshalJSON() ([]byte, error) {
	type legacy Workload
	if w.TemplateName != "" {
		return w.marshalProject()
	}
	return json.Marshal(struct {
		legacy
		SpecJSON json.RawMessage   `json:"spec_json"`
		EnvJSON  map[string]string `json:"env_json"`
	}{legacy(w), w.Spec, w.Env})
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

// DockerComposeSpec is the normalized type-specific configuration for TypeDockerCompose workloads.
type DockerComposeSpec struct {
	ComposeYAML  string `json:"compose_yaml"`
	PullBeforeUp bool   `json:"pull_before_up"`
}

// SystemdTimerSpec is the normalized type-specific configuration for TypeSystemdTimer workloads.
type SystemdTimerSpec struct {
	ExecStart     string `json:"exec_start,omitempty"`
	ScriptContent string `json:"script_content,omitempty"`
	ScheduleType  string `json:"schedule_type"`
	Schedule      string `json:"schedule"`
	Persistent    bool   `json:"persistent"`
	WorkingDir    string `json:"working_dir,omitempty"`
	RunUser       string `json:"run_user,omitempty"`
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
	DataMappings *DataMappings     `json:"data_mappings"`
	DesiredState *string           `json:"desired_state"`
}

// PatchInput holds partial update fields for an existing workload configuration.
// Immutable fields (server_id, slug, type) are intentionally absent and rejected on JSON decode.
type PatchInput struct {
	Name         *string            `json:"name"`
	Description  *string            `json:"description"`
	Spec         *json.RawMessage   `json:"spec"`
	Env          *map[string]string `json:"env"`
	DataMappings *DataMappings      `json:"data_mappings"`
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

// DecodeDockerComposeSpec parses a stored or normalized DockerComposeSpec JSON payload.
func DecodeDockerComposeSpec(raw json.RawMessage) (DockerComposeSpec, error) {
	spec, err := parseAndValidateDockerComposeSpec(raw)
	if err != nil {
		return DockerComposeSpec{}, err
	}
	return spec, nil
}

// DecodeSystemdTimerSpec parses a stored or normalized SystemdTimerSpec JSON payload.
func DecodeSystemdTimerSpec(raw json.RawMessage) (SystemdTimerSpec, error) {
	spec, err := parseAndValidateSystemdTimerSpec(raw)
	if err != nil {
		return SystemdTimerSpec{}, err
	}
	return spec, nil
}

type rawCreateInput struct {
	SpecJSON     json.RawMessage `json:"spec_json"`
	EnvJSON      json.RawMessage `json:"env_json"`
	ServerID     string          `json:"server_id"`
	Slug         string          `json:"slug"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Type         string          `json:"type"`
	Spec         json.RawMessage `json:"spec"`
	Env          json.RawMessage `json:"env"`
	DataMappings json.RawMessage `json:"data_mappings"`
	DesiredState *string         `json:"desired_state"`
}

type rawPatchInput struct {
	SpecJSON     *json.RawMessage `json:"spec_json"`
	EnvJSON      json.RawMessage  `json:"env_json"`
	Name         *string          `json:"name"`
	Description  *string          `json:"description"`
	Spec         *json.RawMessage `json:"spec"`
	Env          json.RawMessage  `json:"env"`
	DataMappings json.RawMessage  `json:"data_mappings"`
	DesiredState *string          `json:"desired_state"`
}

// UnmarshalJSON strictly decodes CreateInput, disallowing unknown/case-variant fields and explicit JSON nulls.
func (c *CreateInput) UnmarshalJSON(data []byte) error {
	var raw rawCreateInput
	rawFields, err := decodeStrictObjectNoNull(data, "", &raw)
	if err != nil {
		return err
	}
	if err := normalizeWorkloadAliases(rawFields); err != nil {
		return err
	}
	if raw.SpecJSON != nil {
		raw.Spec = raw.SpecJSON
	}
	var env map[string]string
	if rawEnv, ok := rawFields["env"]; ok {
		env, err = decodeStrictStringMapJSON(rawEnv, "env")
		if err != nil {
			return err
		}
	}
	var dmPtr *DataMappings
	if rawDM, ok := rawFields["data_mappings"]; ok {
		dm, err := decodeStrictDataMappingsJSON(rawDM, "data_mappings")
		if err != nil {
			return err
		}
		dmPtr = &dm
	}
	*c = CreateInput{
		ServerID:     raw.ServerID,
		Slug:         raw.Slug,
		Name:         raw.Name,
		Description:  raw.Description,
		Type:         raw.Type,
		Spec:         raw.Spec,
		Env:          env,
		DataMappings: dmPtr,
		DesiredState: raw.DesiredState,
	}
	return nil
}

// UnmarshalJSON strictly decodes PatchInput, disallowing unknown/immutable/case-variant fields and explicit JSON nulls.
func (p *PatchInput) UnmarshalJSON(data []byte) error {
	var raw rawPatchInput
	rawFields, err := decodeStrictObjectNoNull(data, "", &raw)
	if err != nil {
		return err
	}
	if err := normalizeWorkloadAliases(rawFields); err != nil {
		return err
	}
	if raw.SpecJSON != nil {
		raw.Spec = raw.SpecJSON
	}
	var envPtr *map[string]string
	if rawEnv, ok := rawFields["env"]; ok {
		envMap, err := decodeStrictStringMapJSON(rawEnv, "env")
		if err != nil {
			return err
		}
		envPtr = &envMap
	}
	var dmPtr *DataMappings
	if rawDM, ok := rawFields["data_mappings"]; ok {
		dm, err := decodeStrictDataMappingsJSON(rawDM, "data_mappings")
		if err != nil {
			return err
		}
		dmPtr = &dm
	}
	*p = PatchInput{
		Name:         raw.Name,
		Description:  raw.Description,
		Spec:         raw.Spec,
		Env:          envPtr,
		DataMappings: dmPtr,
		DesiredState: raw.DesiredState,
	}
	return nil
}

func normalizeWorkloadAliases(fields map[string]json.RawMessage) error {
	for _, key := range []string{"spec", "env"} {
		if value, ok := fields[key+"_json"]; ok {
			if _, dup := fields[key]; dup {
				return validationError(key, "conflicting_fields", key+" and "+key+"_json cannot be supplied together")
			}
			fields[key] = value
		}
	}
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

	var rawFields map[string]json.RawMessage
	rawDec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := rawDec.Decode(&rawFields); err != nil {
		return nil, mapSpecJSONError(err, fieldPrefix)
	}
	var trailing json.RawMessage
	if err := rawDec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, validationError(fieldPrefix, "trailing_data", fmt.Sprintf("%s must contain a single JSON object", fieldLabel(fieldPrefix)))
	}

	keys := make([]string, 0, len(rawFields))
	for k := range rawFields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Enforce exact case-sensitive JSON tag key matching before decoding into dst so Go's
	// case-insensitive encoding/json struct matching cannot bypass field-specific checks.
	if allowed := exactJSONFieldNames(dst); allowed != nil {
		for _, k := range keys {
			if _, ok := allowed[k]; !ok {
				fullField := joinFieldPath(fieldPrefix, k)
				return nil, validationError(fullField, "unknown_field", fmt.Sprintf("unknown field %q", fullField))
			}
		}
	}

	for _, k := range keys {
		if bytes.Equal(bytes.TrimSpace(rawFields[k]), []byte("null")) {
			fullField := joinFieldPath(fieldPrefix, k)
			return nil, validationError(fullField, "null_value", fmt.Sprintf("%s must not be null", fullField))
		}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return nil, mapSpecJSONError(err, fieldPrefix)
	}
	var trailingDst json.RawMessage
	if err := dec.Decode(&trailingDst); !errors.Is(err, io.EOF) {
		return nil, validationError(fieldPrefix, "trailing_data", fmt.Sprintf("%s must contain a single JSON object", fieldLabel(fieldPrefix)))
	}

	return rawFields, nil
}

func exactJSONFieldNames(dst any) map[string]struct{} {
	t := reflect.TypeOf(dst)
	if t == nil {
		return nil
	}
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	allowed := make(map[string]struct{}, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "" {
			name = f.Name
		}
		allowed[name] = struct{}{}
	}
	return allowed
}

func decodeStrictStringMapJSON(raw json.RawMessage, fieldPath string) (map[string]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, validationError(fieldPath, "null_value", fmt.Sprintf("%s must not be null", fieldPath))
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return nil, validationError(fieldPath, "invalid_type", fmt.Sprintf("%s must be a JSON object of strings", fieldPath))
	}
	keys := make([]string, 0, len(rawMap))
	for k := range rawMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(rawMap))
	for _, k := range keys {
		val := bytes.TrimSpace(rawMap[k])
		if bytes.Equal(val, []byte("null")) {
			entryField := joinFieldPath(fieldPath, k)
			return nil, validationError(entryField, "null_value", fmt.Sprintf("%s must not be null", entryField))
		}
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			entryField := joinFieldPath(fieldPath, k)
			return nil, validationError(entryField, "invalid_type", fmt.Sprintf("%s must be a string", entryField))
		}
		out[k] = s
	}
	return out, nil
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
