package workload

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

var (
	slugPattern           = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	envKeyPattern         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	workingDirPattern     = regexp.MustCompile(`^[A-Za-z0-9/_.-]+$`)
	configFilePathPattern = regexp.MustCompile(`^[A-Za-z0-9/_.-]+$`)
	runUserPattern        = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	octalFileModePattern  = regexp.MustCompile(`^0?[0-7]{3}$`)
)

var allowedRestartPolicies = map[string]struct{}{
	"no":          {},
	"on-success":  {},
	"on-failure":  {},
	"on-abnormal": {},
	"on-watchdog": {},
	"on-abort":    {},
	"always":      {},
}

// allowedExtraUnitOptions maps whitelisted systemd_service extra_unit_options keys
// to their target systemd unit section ("Unit" or "Service").
// Managed directives (Description, ExecStart*, ExecStop*, ExecReload, WorkingDirectory,
// User, Group, Environment, EnvironmentFile, Restart, WantedBy, etc.) are intentionally excluded.
var allowedExtraUnitOptions = map[string]string{
	"After":                 "Unit",
	"Wants":                 "Unit",
	"Requires":              "Unit",
	"RestartSec":            "Service",
	"StartLimitIntervalSec": "Unit",
	"StartLimitBurst":       "Unit",
	"TimeoutStartSec":       "Service",
	"TimeoutStopSec":        "Service",
	"LimitNOFILE":           "Service",
	"LimitNPROC":            "Service",
	"MemoryMax":             "Service",
	"CPUQuota":              "Service",
	"KillMode":              "Service",
	"KillSignal":            "Service",
	"Nice":                  "Service",
	"UMask":                 "Service",
	"SyslogIdentifier":      "Service",
}

// ExtraUnitOptionSection returns the target systemd unit section ("Unit" or "Service")
// for a whitelisted extra_unit_options key.
func ExtraUnitOptionSection(key string) (string, bool) {
	sec, ok := allowedExtraUnitOptions[key]
	return sec, ok
}

// ValidateSlug verifies slug conforms to ^[a-z0-9][a-z0-9-]{0,47}$ per remote-runtime-spec.md §2.2.
func ValidateSlug(raw string) error {
	if raw == "" {
		return validationError("slug", "required", "slug must not be empty")
	}
	if !slugPattern.MatchString(raw) {
		return validationError("slug", "invalid_format", "slug must match ^[a-z0-9][a-z0-9-]{0,47}$")
	}
	return nil
}

func validateServerID(raw string) (string, error) {
	if containsControlChar(raw) || containsWhitespace(raw) {
		return "", validationError("server_id", "invalid_characters", "server_id must not contain whitespace or control characters")
	}
	if raw == "" {
		return "", validationError("server_id", "required", "server_id must not be empty")
	}
	return raw, nil
}

func validateName(raw string) (string, error) {
	if containsControlChar(raw) {
		return "", validationError("name", "invalid_characters", "name must not contain control characters")
	}
	if hasTrailingBackslash(raw) {
		return "", validationError("name", "trailing_backslash", "name must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("name", "required", "name must not be empty")
	}
	if hasTrailingBackslash(trimmed) {
		return "", validationError("name", "trailing_backslash", "name must not end with a line-continuation backslash")
	}
	return trimmed, nil
}

func validateDescription(raw string) (string, error) {
	for _, r := range raw {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return "", validationError("description", "invalid_characters", "description must not contain control characters")
		}
	}
	return raw, nil
}

func validateCreateType(raw string) error {
	switch raw {
	case TypeBinary, TypeSystemdService, TypeDockerCompose, TypeSystemdTimer:
		return nil
	case "":
		return validationError("type", "required", "type must not be empty")
	default:
		return validationError("type", "invalid_value", "type must be 'binary', 'systemd_service', 'docker_compose', or 'systemd_timer'")
	}
}

func defaultDesiredState(wtype string) string {
	if wtype == TypeSystemdTimer {
		return DesiredStateEnabled
	}
	return DesiredStateRunning
}

func validateListType(raw string) error {
	if raw == "" {
		return nil
	}
	switch raw {
	case TypeBinary, TypeSystemdService, TypeDockerCompose, TypeSystemdTimer:
		return nil
	default:
		return validationError("type", "invalid_value", "invalid workload type filter")
	}
}

func validateDesiredState(wtype, raw string) error {
	switch wtype {
	case TypeBinary, TypeSystemdService, TypeDockerCompose:
		if raw == DesiredStateRunning || raw == DesiredStateStopped {
			return nil
		}
		if raw == "" {
			return validationError("desired_state", "required", "desired_state must not be empty")
		}
		return validationError("desired_state", "invalid_value", "desired_state must be 'running' or 'stopped'")
	case TypeSystemdTimer:
		if raw == DesiredStateEnabled || raw == DesiredStateDisabled {
			return nil
		}
		if raw == "" {
			return validationError("desired_state", "required", "desired_state must not be empty")
		}
		return validationError("desired_state", "invalid_value", "desired_state must be 'enabled' or 'disabled'")
	default:
		return validationError("type", "unsupported_type", fmt.Sprintf("workload type %q is not supported", wtype))
	}
}

func validateEnv(env map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(env))
	if len(env) == 0 {
		return out, nil
	}

	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if !envKeyPattern.MatchString(k) {
			return nil, validationError(joinFieldPath("env", k), "invalid_key", "env key must match ^[A-Za-z_][A-Za-z0-9_]*$")
		}
		v := env[k]
		if strings.ContainsAny(v, "\x00\r\n") {
			return nil, validationError(joinFieldPath("env", k), "invalid_value", "env value must not contain NUL, CR, or LF characters")
		}
		out[k] = v
	}
	return out, nil
}

func validateSpec(wtype string, raw json.RawMessage) (json.RawMessage, string, error) {
	switch wtype {
	case TypeBinary:
		spec, err := parseAndValidateBinarySpec(raw)
		if err != nil {
			return nil, "", err
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return nil, "", fmt.Errorf("marshal binary spec: %w", err)
		}
		return encoded, spec.ArtifactID, nil

	case TypeSystemdService:
		spec, err := parseAndValidateSystemdServiceSpec(raw)
		if err != nil {
			return nil, "", err
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return nil, "", fmt.Errorf("marshal systemd_service spec: %w", err)
		}
		return encoded, "", nil

	case TypeDockerCompose:
		spec, err := parseAndValidateDockerComposeSpec(raw)
		if err != nil {
			return nil, "", err
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return nil, "", fmt.Errorf("marshal docker_compose spec: %w", err)
		}
		return encoded, "", nil

	case TypeSystemdTimer:
		spec, err := parseAndValidateSystemdTimerSpec(raw)
		if err != nil {
			return nil, "", err
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return nil, "", fmt.Errorf("marshal systemd_timer spec: %w", err)
		}
		return encoded, "", nil

	default:
		return nil, "", validationError("type", "unsupported_type", fmt.Sprintf("workload type %q is not supported", wtype))
	}
}

type rawBinarySpec struct {
	ArtifactID    string            `json:"artifact_id"`
	Args          []json.RawMessage `json:"args"`
	WorkingDir    string            `json:"working_dir"`
	RunUser       string            `json:"run_user"`
	RestartPolicy *string           `json:"restart_policy"`
	ConfigFiles   []json.RawMessage `json:"config_files"`
}

type rawConfigFile struct {
	Path    string  `json:"path"`
	Content string  `json:"content"`
	Mode    *string `json:"mode"`
}

func parseAndValidateBinarySpec(raw json.RawMessage) (BinarySpec, error) {
	var in rawBinarySpec
	if _, err := decodeStrictObjectNoNull(raw, "spec", &in); err != nil {
		return BinarySpec{}, err
	}

	if in.ArtifactID == "" {
		return BinarySpec{}, validationError("spec.artifact_id", "required", "spec.artifact_id must not be empty")
	}
	if containsControlChar(in.ArtifactID) || containsWhitespace(in.ArtifactID) {
		return BinarySpec{}, validationError("spec.artifact_id", "invalid_characters", "spec.artifact_id must not contain whitespace or control characters")
	}

	var args []string
	if len(in.Args) > 0 {
		args = make([]string, 0, len(in.Args))
		for i, elem := range in.Args {
			trimmed := bytes.TrimSpace(elem)
			field := fmt.Sprintf("spec.args[%d]", i)
			if bytes.Equal(trimmed, []byte("null")) {
				return BinarySpec{}, validationError(field, "null_value", fmt.Sprintf("%s must not be null", field))
			}
			var arg string
			if err := json.Unmarshal(trimmed, &arg); err != nil {
				return BinarySpec{}, validationError(field, "invalid_type", fmt.Sprintf("%s must be a string", field))
			}
			if containsControlChar(arg) {
				return BinarySpec{}, validationError(field, "invalid_characters", fmt.Sprintf("%s must not contain control characters", field))
			}
			args = append(args, arg)
		}
	}

	workingDir, err := validateWorkingDir(in.WorkingDir, "spec.working_dir")
	if err != nil {
		return BinarySpec{}, err
	}
	runUser, err := validateRunUser(in.RunUser, "spec.run_user")
	if err != nil {
		return BinarySpec{}, err
	}
	restartPolicy, err := validateRestartPolicy(in.RestartPolicy, "spec.restart_policy")
	if err != nil {
		return BinarySpec{}, err
	}

	var configFiles []ConfigFile
	if len(in.ConfigFiles) > 0 {
		configFiles = make([]ConfigFile, 0, len(in.ConfigFiles))
		seenPaths := make(map[string]struct{}, len(in.ConfigFiles))
		seenDirs := make(map[string]struct{}, len(in.ConfigFiles))
		for i, elem := range in.ConfigFiles {
			fieldPrefix := fmt.Sprintf("spec.config_files[%d]", i)
			var rawCF rawConfigFile
			if _, err := decodeStrictObjectNoNull(elem, fieldPrefix, &rawCF); err != nil {
				return BinarySpec{}, err
			}
			relPath, err := validateConfigFilePath(rawCF.Path, fieldPrefix+".path")
			if err != nil {
				return BinarySpec{}, err
			}
			if _, dup := seenPaths[relPath]; dup {
				return BinarySpec{}, validationError(fieldPrefix+".path", "duplicate_path", fmt.Sprintf("duplicate config_files path %q", relPath))
			}
			if _, dirConflict := seenDirs[relPath]; dirConflict {
				return BinarySpec{}, validationError(fieldPrefix+".path", "path_conflict", fmt.Sprintf("config_files path %q conflicts with parent directory of another config file", relPath))
			}
			for dir := path.Dir(relPath); dir != "." && dir != "/"; dir = path.Dir(dir) {
				if _, fileConflict := seenPaths[dir]; fileConflict {
					return BinarySpec{}, validationError(fieldPrefix+".path", "path_conflict", fmt.Sprintf("config_files path %q conflicts with existing config file %q", relPath, dir))
				}
			}
			seenPaths[relPath] = struct{}{}
			for dir := path.Dir(relPath); dir != "." && dir != "/"; dir = path.Dir(dir) {
				seenDirs[dir] = struct{}{}
			}

			if strings.ContainsRune(rawCF.Content, '\x00') {
				return BinarySpec{}, validationError(fieldPrefix+".content", "invalid_characters", "config_files content must not contain NUL bytes")
			}

			mode, err := validateConfigFileMode(rawCF.Mode, fieldPrefix+".mode")
			if err != nil {
				return BinarySpec{}, err
			}
			configFiles = append(configFiles, ConfigFile{
				Path:    relPath,
				Content: rawCF.Content,
				Mode:    mode,
			})
		}
	}

	return BinarySpec{
		ArtifactID:    in.ArtifactID,
		Args:          args,
		WorkingDir:    workingDir,
		RunUser:       runUser,
		RestartPolicy: restartPolicy,
		ConfigFiles:   configFiles,
	}, nil
}

type rawSystemdServiceSpec struct {
	ExecStart        string          `json:"exec_start"`
	WorkingDir       string          `json:"working_dir"`
	RunUser          string          `json:"run_user"`
	RestartPolicy    *string         `json:"restart_policy"`
	ExtraUnitOptions json.RawMessage `json:"extra_unit_options"`
}

func parseAndValidateSystemdServiceSpec(raw json.RawMessage) (SystemdServiceSpec, error) {
	var in rawSystemdServiceSpec
	rawFields, err := decodeStrictObjectNoNull(raw, "spec", &in)
	if err != nil {
		return SystemdServiceSpec{}, err
	}

	execStart, err := validateSystemdExecStart(in.ExecStart, "spec.exec_start")
	if err != nil {
		return SystemdServiceSpec{}, err
	}

	workingDir, err := validateWorkingDir(in.WorkingDir, "spec.working_dir")
	if err != nil {
		return SystemdServiceSpec{}, err
	}
	runUser, err := validateRunUser(in.RunUser, "spec.run_user")
	if err != nil {
		return SystemdServiceSpec{}, err
	}
	restartPolicy, err := validateRestartPolicy(in.RestartPolicy, "spec.restart_policy")
	if err != nil {
		return SystemdServiceSpec{}, err
	}

	var extraOpts map[string]string
	if rawExtra, ok := rawFields["extra_unit_options"]; ok {
		parsedExtra, err := decodeStrictStringMapJSON(rawExtra, "spec.extra_unit_options")
		if err != nil {
			return SystemdServiceSpec{}, err
		}
		if len(parsedExtra) > 0 {
			extraOpts = make(map[string]string, len(parsedExtra))
			keys := make([]string, 0, len(parsedExtra))
			for k := range parsedExtra {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				entryField := joinFieldPath("spec.extra_unit_options", k)
				if _, allowed := allowedExtraUnitOptions[k]; !allowed {
					return SystemdServiceSpec{}, validationError(entryField, "disallowed_option", fmt.Sprintf("extra_unit_options key %q is not allowed", k))
				}
				val := parsedExtra[k]
				if containsControlChar(val) {
					return SystemdServiceSpec{}, validationError(entryField, "invalid_characters", "extra_unit_options value must not contain control characters or newlines")
				}
				if hasTrailingBackslash(val) {
					return SystemdServiceSpec{}, validationError(entryField, "trailing_backslash", "extra_unit_options value must not end with a line-continuation backslash")
				}
				trimmedVal := strings.TrimSpace(val)
				if trimmedVal == "" {
					return SystemdServiceSpec{}, validationError(entryField, "required", "extra_unit_options value must not be empty")
				}
				if hasTrailingBackslash(trimmedVal) {
					return SystemdServiceSpec{}, validationError(entryField, "trailing_backslash", "extra_unit_options value must not end with a line-continuation backslash")
				}
				extraOpts[k] = trimmedVal
			}
		}
	}

	return SystemdServiceSpec{
		ExecStart:        execStart,
		WorkingDir:       workingDir,
		RunUser:          runUser,
		RestartPolicy:    restartPolicy,
		ExtraUnitOptions: extraOpts,
	}, nil
}

type rawDockerComposeSpec struct {
	ComposeYAML  string `json:"compose_yaml"`
	PullBeforeUp *bool  `json:"pull_before_up"`
}

func parseAndValidateDockerComposeSpec(raw json.RawMessage) (DockerComposeSpec, error) {
	var in rawDockerComposeSpec
	if _, err := decodeStrictObjectNoNull(raw, "spec", &in); err != nil {
		return DockerComposeSpec{}, err
	}

	if strings.ContainsRune(in.ComposeYAML, '\x00') {
		return DockerComposeSpec{}, validationError("spec.compose_yaml", "invalid_characters", "spec.compose_yaml must not contain NUL bytes")
	}
	if strings.TrimSpace(in.ComposeYAML) == "" {
		return DockerComposeSpec{}, validationError("spec.compose_yaml", "required", "spec.compose_yaml must not be empty")
	}

	pullBeforeUp := false
	if in.PullBeforeUp != nil {
		pullBeforeUp = *in.PullBeforeUp
	}

	return DockerComposeSpec{
		ComposeYAML:  in.ComposeYAML,
		PullBeforeUp: pullBeforeUp,
	}, nil
}

type rawSystemdTimerSpec struct {
	ExecStart     string  `json:"exec_start"`
	ScriptContent string  `json:"script_content"`
	ScheduleType  *string `json:"schedule_type"`
	Schedule      string  `json:"schedule"`
	Persistent    *bool   `json:"persistent"`
	WorkingDir    string  `json:"working_dir"`
	RunUser       string  `json:"run_user"`
}

func parseAndValidateSystemdTimerSpec(raw json.RawMessage) (SystemdTimerSpec, error) {
	var in rawSystemdTimerSpec
	if _, err := decodeStrictObjectNoNull(raw, "spec", &in); err != nil {
		return SystemdTimerSpec{}, err
	}

	var execStart string
	if in.ExecStart != "" {
		var err error
		execStart, err = validateSystemdExecStart(in.ExecStart, "spec.exec_start")
		if err != nil {
			return SystemdTimerSpec{}, err
		}
	}

	var scriptContent string
	if in.ScriptContent != "" {
		if strings.ContainsRune(in.ScriptContent, '\x00') {
			return SystemdTimerSpec{}, validationError("spec.script_content", "invalid_characters", "spec.script_content must not contain NUL bytes")
		}
		if strings.TrimSpace(in.ScriptContent) == "" {
			return SystemdTimerSpec{}, validationError("spec.script_content", "required", "spec.script_content must not be whitespace-only")
		}
		scriptContent = in.ScriptContent
	}

	if execStart == "" && scriptContent == "" {
		return SystemdTimerSpec{}, validationError("spec.exec_start", "required", "either spec.exec_start or spec.script_content must be provided")
	}

	scheduleType := ScheduleTypeOnCalendar
	if in.ScheduleType != nil {
		switch *in.ScheduleType {
		case ScheduleTypeOnCalendar, ScheduleTypeCron:
			scheduleType = *in.ScheduleType
		case "":
			return SystemdTimerSpec{}, validationError("spec.schedule_type", "required", "spec.schedule_type must not be empty")
		default:
			return SystemdTimerSpec{}, validationError("spec.schedule_type", "invalid_value", "spec.schedule_type must be 'on_calendar' or 'cron'")
		}
	}

	var schedule string
	switch scheduleType {
	case ScheduleTypeOnCalendar:
		var err error
		schedule, err = validateOnCalendarSchedule(in.Schedule, "spec.schedule")
		if err != nil {
			return SystemdTimerSpec{}, err
		}
	case ScheduleTypeCron:
		if _, err := ParseCronToOnCalendar(in.Schedule); err != nil {
			return SystemdTimerSpec{}, err
		}
		schedule = strings.TrimSpace(in.Schedule)
	}

	persistent := true
	if in.Persistent != nil {
		persistent = *in.Persistent
	}

	workingDir, err := validateWorkingDir(in.WorkingDir, "spec.working_dir")
	if err != nil {
		return SystemdTimerSpec{}, err
	}
	runUser, err := validateRunUser(in.RunUser, "spec.run_user")
	if err != nil {
		return SystemdTimerSpec{}, err
	}

	return SystemdTimerSpec{
		ExecStart:     execStart,
		ScriptContent: scriptContent,
		ScheduleType:  scheduleType,
		Schedule:      schedule,
		Persistent:    persistent,
		WorkingDir:    workingDir,
		RunUser:       runUser,
	}, nil
}

// hasTrailingBackslash returns true if s (or s without trailing horizontal whitespace)
// ends with a backslash, which systemd.syntax(7) interprets as line continuation.
func hasTrailingBackslash(s string) bool {
	if strings.HasSuffix(s, `\`) {
		return true
	}
	trimmed := strings.TrimRight(s, " \t")
	return strings.HasSuffix(trimmed, `\`)
}

func validateSystemdExecStart(raw, field string) (string, error) {
	if containsControlChar(raw) {
		return "", validationError(field, "invalid_characters", field+" must not contain control characters or newlines")
	}
	if hasTrailingBackslash(raw) {
		return "", validationError(field, "trailing_backslash", field+" must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError(field, "required", field+" must not be empty")
	}
	if hasTrailingBackslash(trimmed) {
		return "", validationError(field, "trailing_backslash", field+" must not end with a line-continuation backslash")
	}

	// Reject systemd privilege-escalation prefixes (+, !, !!) in any leading modifier combination
	// (e.g., +, !, !!, -+, @!, :-!!) per systemd.service(5) defense-in-depth.
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", validationError(field, "required", field+" must not be empty")
	}
	firstToken := fields[0]
	rest := firstToken
	for len(rest) > 0 {
		switch rest[0] {
		case '+', '!':
			return "", validationError(field, "disallowed_prefix", field+" must not use systemd privilege-escalation prefixes ('+' or '!')")
		case '@', '-', ':':
			rest = rest[1:]
		default:
			goto donePrefixCheck
		}
	}
donePrefixCheck:
	if rest == "" {
		return "", validationError(field, "invalid_format", field+" must specify an executable command after prefix modifiers")
	}

	prefixLen := len(firstToken) - len(rest)
	afterPrefix := trimmed[prefixLen:]
	execPath, ok := extractExecStartPath(afterPrefix, rest)
	if !ok {
		return "", validationError(field, "invalid_format", field+" has malformed executable path quoting")
	}
	if !strings.HasPrefix(execPath, "/") || execPath == "/" || strings.HasSuffix(execPath, "/") {
		return "", validationError(field, "invalid_format", field+" executable must be an absolute file path starting with '/'")
	}
	for _, seg := range strings.Split(execPath, "/") {
		if seg == ".." {
			return "", validationError(field, "path_traversal", field+" executable path must not contain '..' segments")
		}
	}

	return trimmed, nil
}

func extractExecStartPath(afterPrefix, fallbackToken string) (string, bool) {
	if len(afterPrefix) == 0 {
		return "", false
	}
	quote := afterPrefix[0]
	if quote != '"' && quote != '\'' {
		return fallbackToken, true
	}
	var b strings.Builder
	for i := 1; i < len(afterPrefix); i++ {
		ch := afterPrefix[i]
		if quote == '"' && ch == '\\' && i+1 < len(afterPrefix) {
			i++
			b.WriteByte(afterPrefix[i])
			continue
		}
		if ch == quote {
			if i+1 < len(afterPrefix) && afterPrefix[i+1] != ' ' && afterPrefix[i+1] != '\t' {
				return "", false
			}
			return b.String(), true
		}
		b.WriteByte(ch)
	}
	return "", false
}

func validateWorkingDir(raw, field string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", validationError(field, "must_be_absolute", field+" must be an absolute path starting with '/'")
	}
	if !workingDirPattern.MatchString(raw) {
		return "", validationError(field, "invalid_characters", field+" contains disallowed characters or whitespace")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return "", validationError(field, "path_traversal", field+" must not contain '.' or '..' path segments")
		}
	}
	cleaned := path.Clean(raw)
	if !strings.HasPrefix(cleaned, "/") {
		return "", validationError(field, "must_be_absolute", field+" must be an absolute path")
	}
	return cleaned, nil
}

func validateRunUser(raw, field string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !runUserPattern.MatchString(raw) {
		return "", validationError(field, "invalid_format", field+" must be a valid Linux username matching ^[a-z_][a-z0-9_-]{0,31}$")
	}
	return raw, nil
}

func validateRestartPolicy(raw *string, field string) (string, error) {
	if raw == nil {
		return DefaultRestartPolicy, nil
	}
	if _, ok := allowedRestartPolicies[*raw]; !ok {
		return "", validationError(field, "invalid_value", field+" must be a supported systemd Restart policy")
	}
	return *raw, nil
}

func validateConfigFilePath(raw, field string) (string, error) {
	if raw == "" {
		return "", validationError(field, "required", field+" must not be empty")
	}
	if containsControlChar(raw) {
		return "", validationError(field, "invalid_characters", field+" must not contain control characters")
	}
	if strings.HasPrefix(raw, "/") {
		return "", validationError(field, "must_be_relative", field+" must be a relative path")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", validationError(field, "invalid_characters", field+" must not contain backslashes")
	}
	if strings.TrimSpace(raw) != raw {
		return "", validationError(field, "invalid_characters", field+" must not have leading or trailing whitespace")
	}
	if !configFilePathPattern.MatchString(raw) {
		return "", validationError(field, "invalid_characters", field+" contains disallowed characters or whitespace")
	}

	for _, seg := range strings.Split(raw, "/") {
		if seg == "" {
			return "", validationError(field, "invalid_path", field+" must not contain empty path segments or trailing '/'")
		}
		if seg == "." || seg == ".." {
			return "", validationError(field, "path_traversal", field+" must not contain '.' or '..' path segments")
		}
	}

	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", validationError(field, "path_traversal", field+" must stay within the workload directory")
	}
	if cleaned == ".env" || strings.HasPrefix(cleaned, ".env/") ||
		cleaned == "current" || strings.HasPrefix(cleaned, "current/") ||
		cleaned == "releases" || strings.HasPrefix(cleaned, "releases/") {
		return "", validationError(field, "reserved_path", field+" must not overwrite reserved paths (.env, current, releases)")
	}
	return cleaned, nil
}

func validateConfigFileMode(raw *string, field string) (string, error) {
	if raw == nil {
		return DefaultConfigFileMode, nil
	}
	if !octalFileModePattern.MatchString(*raw) {
		return "", validationError(field, "invalid_format", field+" must be a valid octal permission string such as '0644' or '0600'")
	}
	if len(*raw) == 3 {
		return "0" + *raw, nil
	}
	return *raw, nil
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func containsWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func mapSpecJSONError(err error, fieldPrefix string) *apperr.AppError {
	var appErr *apperr.AppError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return validationError(fieldPrefix, "invalid_json", fmt.Sprintf("%s contains malformed JSON", fieldLabel(fieldPrefix)))
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return validationError(fieldPrefix, "invalid_json", fmt.Sprintf("%s contains malformed JSON", fieldLabel(fieldPrefix)))
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := joinFieldPath(fieldPrefix, typeErr.Field)
		return validationError(field, "invalid_type", fmt.Sprintf("invalid type for %s", fieldLabel(field)))
	}
	const unknownFieldPrefix = "json: unknown field "
	if strings.HasPrefix(err.Error(), unknownFieldPrefix) {
		name := strings.Trim(strings.TrimPrefix(err.Error(), unknownFieldPrefix), "\"")
		field := joinFieldPath(fieldPrefix, name)
		return validationError(field, "unknown_field", fmt.Sprintf("unknown field %q", field))
	}
	return validationError(fieldPrefix, "invalid_json", fmt.Sprintf("invalid JSON in %s", fieldLabel(fieldPrefix)))
}

func validationError(field, reason, message string) *apperr.AppError {
	details := map[string]any{"reason": reason}
	if field != "" {
		details["field"] = field
	}
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, message, details)
}
