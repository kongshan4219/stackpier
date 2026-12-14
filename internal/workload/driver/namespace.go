package driver

import (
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

// Desired and observed workload states for StackPier-managed workloads.
const (
	DesiredStateRunning  = "running"
	DesiredStateStopped  = "stopped"
	DesiredStateEnabled  = "enabled"
	DesiredStateDisabled = "disabled"

	ObservedStateUnknown   = "unknown"
	ObservedStateDeploying = "deploying"
	ObservedStateRunning   = "running"
	ObservedStateStopped   = "stopped"
	ObservedStateFailed    = "failed"
	ObservedStateEnabled   = "enabled"
	ObservedStateDisabled  = "disabled"

	DefaultRestartPolicy  = "on-failure"
	DefaultConfigFileMode = "0644"
	DefaultLogLines       = 200
	MinLogLines           = 1
	MaxLogLines           = 2000
	DefaultLogMaxBytes    = 512 * 1024

	SystemdUnitDir    = "/etc/systemd/system"
	ManagedUnitPrefix = "stackpier-"
	ManagedServiceExt = ".service"
	ManagedTimerExt   = ".timer"
	StageDirPrefix    = "/tmp/stackpier-stage-"
)

var (
	managedRootAllowedPattern = regexp.MustCompile(`^[A-Za-z0-9/_.-]+$`)
	slugPattern               = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	envKeyPattern             = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	workingDirPattern         = regexp.MustCompile(`^[A-Za-z0-9/_.-]+$`)
	runUserPattern            = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	octalFileModePattern      = regexp.MustCompile(`^0?[0-7]{3}$`)
	safeTokenPattern          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	taskIDPattern             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	sha256HexPattern          = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	safeExecTokenPattern      = regexp.MustCompile(`^[A-Za-z0-9_@/:.=+-]+$`)
)

var forbiddenSystemRoots = map[string]struct{}{
	"/":      {},
	"/bin":   {},
	"/boot":  {},
	"/dev":   {},
	"/etc":   {},
	"/lib":   {},
	"/lib64": {},
	"/proc":  {},
	"/root":  {},
	"/run":   {},
	"/sbin":  {},
	"/sys":   {},
	"/usr":   {},
	"/var":   {},
}

var forbiddenSystemPrefixes = []string{
	"/dev/",
	"/etc/",
	"/proc/",
	"/sys/",
}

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
// to their systemd unit section ("Unit" or "Service"). Managed directives such as
// Description, ExecStart*, EnvironmentFile, Environment, WorkingDirectory, User,
// Group, Restart, and WantedBy are intentionally excluded.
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

// Namespace describes the canonical validated StackPier-managed systemd namespace.
type Namespace struct {
	ManagedRoot string
	Slug        string
	UnitName    string
	UnitPath    string
	WorkloadDir string
}

// TimerNamespace describes the canonical validated StackPier-managed systemd_timer namespace.
type TimerNamespace struct {
	Namespace
	TimerUnitName string
	TimerUnitPath string
}

// ComposeNamespace describes the canonical validated StackPier-managed docker_compose namespace.
type ComposeNamespace struct {
	ManagedRoot string
	Slug        string
	ProjectName string
	WorkloadDir string
	ComposePath string
	EnvPath     string
}

// ManagedUnitName returns the canonical StackPier-managed systemd service unit name.
func ManagedUnitName(slug string) string {
	return ManagedUnitPrefix + slug + ManagedServiceExt
}

// ManagedUnitPath returns the canonical systemd unit file path for slug.
func ManagedUnitPath(slug string) string {
	return path.Join(SystemdUnitDir, ManagedUnitName(slug))
}

// ManagedTimerUnitName returns the canonical StackPier-managed systemd timer unit name.
func ManagedTimerUnitName(slug string) string {
	return ManagedUnitPrefix + slug + ManagedTimerExt
}

// ManagedTimerUnitPath returns the canonical systemd timer unit file path for slug.
func ManagedTimerUnitPath(slug string) string {
	return path.Join(SystemdUnitDir, ManagedTimerUnitName(slug))
}

// ManagedComposeProjectName returns the canonical StackPier-managed Docker Compose project name.
func ManagedComposeProjectName(slug string) string {
	return ManagedUnitPrefix + slug
}

// ManagedWorkloadDir returns the canonical exclusive remote directory for slug under managedRoot.
func ManagedWorkloadDir(managedRoot, slug string) string {
	return path.Join(managedRoot, "workloads", slug)
}

// ValidateManagedRoot validates and normalizes managed_root per remote-runtime-spec.md §2.1.
func ValidateManagedRoot(raw string) (string, error) {
	if raw == "" {
		return "", validationError("managed_root", "must_not_be_empty", "managed_root must not be empty")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", validationError("managed_root", "must_be_absolute", "managed_root must be an absolute path starting with '/'")
	}
	if !managedRootAllowedPattern.MatchString(raw) {
		return "", validationError("managed_root", "invalid_characters", "managed_root contains disallowed characters or whitespace")
	}

	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return "", validationError("managed_root", "path_traversal", "managed_root must not contain '.' or '..' path segments")
		}
	}

	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "", validationError("managed_root", "forbidden_root", "managed_root must not be '/'")
	}

	cleaned := path.Clean(trimmed)
	if cleaned == "/" || !strings.HasPrefix(cleaned, "/") {
		return "", validationError("managed_root", "forbidden_root", "managed_root must not be '/'")
	}
	if _, forbidden := forbiddenSystemRoots[cleaned]; forbidden {
		return "", validationError("managed_root", "forbidden_system_root", "managed_root must not be a system core root directory")
	}
	for _, prefix := range forbiddenSystemPrefixes {
		if strings.HasPrefix(cleaned, prefix) {
			return "", validationError("managed_root", "forbidden_system_root", "managed_root must not reside under a protected system directory")
		}
	}

	return cleaned, nil
}

// ValidateSlug verifies slug conforms to ^[a-z0-9][a-z0-9-]{0,47}$ per remote-runtime-spec.md §2.2.
func ValidateSlug(slug string) error {
	if slug == "" {
		return validationError("slug", "required", "slug must not be empty")
	}
	if !slugPattern.MatchString(slug) {
		return validationError("slug", "invalid_format", "slug must match ^[a-z0-9][a-z0-9-]{0,47}$")
	}
	return nil
}

// ValidateNamespace validates managed_root, slug, and optional unitName/workloadDir overrides (SEC-03).
// When unitName or workloadDir is empty, canonical managed values are derived.
// When non-empty, they must strictly match the canonical StackPier-managed unit and directory.
func ValidateNamespace(managedRoot, slug, unitName, workloadDir string) (Namespace, error) {
	normRoot, err := ValidateManagedRoot(managedRoot)
	if err != nil {
		return Namespace{}, err
	}
	if err := ValidateSlug(slug); err != nil {
		return Namespace{}, err
	}

	expectedUnit := ManagedUnitName(slug)
	expectedUnitPath := ManagedUnitPath(slug)
	expectedDir := ManagedWorkloadDir(normRoot, slug)

	// Defensive invariants on derived values.
	if !strings.HasPrefix(expectedUnit, ManagedUnitPrefix) || !strings.HasSuffix(expectedUnit, ManagedServiceExt) {
		return Namespace{}, validationError("unit_name", "unmanaged_unit", "unit_name must be a StackPier-managed service unit")
	}
	if expectedUnitPath != path.Join(SystemdUnitDir, expectedUnit) {
		return Namespace{}, validationError("unit_name", "unmanaged_unit", "unit path must reside in /etc/systemd/system")
	}
	if !strings.HasPrefix(expectedDir, normRoot+"/workloads/") || expectedDir != path.Join(normRoot, "workloads", slug) {
		return Namespace{}, validationError("workload_dir", "unmanaged_dir", "workload_dir must equal <managed_root>/workloads/<slug>")
	}

	if unitName != "" && unitName != expectedUnit {
		return Namespace{}, validationError("unit_name", "unmanaged_unit", fmt.Sprintf("unit_name %q must equal %q", unitName, expectedUnit))
	}

	if err := validateWorkloadDirOverride(workloadDir, expectedDir); err != nil {
		return Namespace{}, err
	}

	return Namespace{
		ManagedRoot: normRoot,
		Slug:        slug,
		UnitName:    expectedUnit,
		UnitPath:    expectedUnitPath,
		WorkloadDir: expectedDir,
	}, nil
}

// ValidateTimerNamespace validates managed_root, slug, and optional serviceUnit/timerUnit/workloadDir
// overrides for systemd_timer workloads (SEC-03).
func ValidateTimerNamespace(managedRoot, slug, serviceUnit, timerUnit, workloadDir string) (TimerNamespace, error) {
	ns, err := ValidateNamespace(managedRoot, slug, serviceUnit, workloadDir)
	if err != nil {
		return TimerNamespace{}, err
	}

	expectedTimer := ManagedTimerUnitName(slug)
	expectedTimerPath := ManagedTimerUnitPath(slug)
	if !strings.HasPrefix(expectedTimer, ManagedUnitPrefix) || !strings.HasSuffix(expectedTimer, ManagedTimerExt) {
		return TimerNamespace{}, validationError("timer_unit_name", "unmanaged_unit", "timer_unit_name must be a StackPier-managed timer unit")
	}
	if expectedTimerPath != path.Join(SystemdUnitDir, expectedTimer) {
		return TimerNamespace{}, validationError("timer_unit_name", "unmanaged_unit", "timer unit path must reside in /etc/systemd/system")
	}
	if timerUnit != "" && timerUnit != expectedTimer {
		return TimerNamespace{}, validationError("timer_unit_name", "unmanaged_unit", fmt.Sprintf("timer_unit_name %q must equal %q", timerUnit, expectedTimer))
	}

	return TimerNamespace{
		Namespace:     ns,
		TimerUnitName: expectedTimer,
		TimerUnitPath: expectedTimerPath,
	}, nil
}

// ValidateComposeNamespace validates managed_root, slug, and optional projectName/workloadDir
// overrides for docker_compose workloads (SEC-03).
func ValidateComposeNamespace(managedRoot, slug, projectName, workloadDir string) (ComposeNamespace, error) {
	normRoot, err := ValidateManagedRoot(managedRoot)
	if err != nil {
		return ComposeNamespace{}, err
	}
	if err := ValidateSlug(slug); err != nil {
		return ComposeNamespace{}, err
	}

	expectedProject := ManagedComposeProjectName(slug)
	expectedDir := ManagedWorkloadDir(normRoot, slug)
	composePath := path.Join(expectedDir, "compose.yaml")
	envPath := path.Join(expectedDir, ".env")

	if !strings.HasPrefix(expectedProject, ManagedUnitPrefix) {
		return ComposeNamespace{}, validationError("project_name", "unmanaged_project", "project_name must be a StackPier-managed compose project")
	}
	if !strings.HasPrefix(expectedDir, normRoot+"/workloads/") || expectedDir != path.Join(normRoot, "workloads", slug) {
		return ComposeNamespace{}, validationError("workload_dir", "unmanaged_dir", "workload_dir must equal <managed_root>/workloads/<slug>")
	}
	if !strings.HasPrefix(composePath, expectedDir+"/") || !strings.HasPrefix(envPath, expectedDir+"/") {
		return ComposeNamespace{}, validationError("workload_dir", "unmanaged_dir", "compose paths must reside within workload_dir")
	}
	if projectName != "" && projectName != expectedProject {
		return ComposeNamespace{}, validationError("project_name", "unmanaged_project", fmt.Sprintf("project_name %q must equal %q", projectName, expectedProject))
	}
	if err := validateWorkloadDirOverride(workloadDir, expectedDir); err != nil {
		return ComposeNamespace{}, err
	}

	return ComposeNamespace{
		ManagedRoot: normRoot,
		Slug:        slug,
		ProjectName: expectedProject,
		WorkloadDir: expectedDir,
		ComposePath: composePath,
		EnvPath:     envPath,
	}, nil
}

func validateWorkloadDirOverride(workloadDir, expectedDir string) error {
	if workloadDir == "" {
		return nil
	}
	if containsControlChar(workloadDir) || containsWhitespace(workloadDir) || strings.ContainsRune(workloadDir, '\\') {
		return validationError("workload_dir", "invalid_characters", "workload_dir contains disallowed characters")
	}
	if !strings.HasPrefix(workloadDir, "/") || strings.Contains(workloadDir, "//") {
		return validationError("workload_dir", "unmanaged_dir", "workload_dir must equal <managed_root>/workloads/<slug>")
	}
	for _, seg := range strings.Split(workloadDir, "/") {
		if seg == "." || seg == ".." {
			return validationError("workload_dir", "path_traversal", "workload_dir must not contain '.' or '..' path segments")
		}
	}
	trimmedDir := strings.TrimRight(workloadDir, "/")
	if trimmedDir != expectedDir || path.Clean(trimmedDir) != expectedDir {
		return validationError("workload_dir", "unmanaged_dir", fmt.Sprintf("workload_dir %q must equal %q", workloadDir, expectedDir))
	}
	return nil
}

// ValidateConfigRelPath validates a config_files relative path inside <workload_dir> (SEC-03).
func ValidateConfigRelPath(relPath string) (string, error) {
	return validateConfigRelPathField(relPath, "config_files.path")
}

func validateConfigRelPathField(raw, field string) (string, error) {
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

// ValidateEnv verifies all environment variable keys and values.
func ValidateEnv(env map[string]string) (map[string]string, error) {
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
			return nil, validationError("env."+k, "invalid_key", "env key must match ^[A-Za-z_][A-Za-z0-9_]*$")
		}
		v := env[k]
		if strings.ContainsAny(v, "\x00\r\n") {
			return nil, validationError("env."+k, "invalid_value", "env value must not contain NUL, CR, or LF characters")
		}
		out[k] = v
	}
	return out, nil
}

// ShellQuote escapes a string for safe inclusion as a single POSIX shell argument.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RenderEnvFile renders a systemd EnvironmentFile-compatible .env document with
// deterministic key order and safe value escaping (SEC-04).
func RenderEnvFile(env map[string]string) (string, error) {
	validated, err := ValidateEnv(env)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("# Managed by StackPier\n")

	keys := make([]string, 0, len(validated))
	for k := range validated {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(escapeEnvFileValue(validated[k]))
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// escapeEnvFileValue quotes and escapes a value according to systemd EnvironmentFile rules.
// Wrapping in double quotes and escaping '\' and '"' preserves spaces, '#', ';', '$', and
// guarantees the line ends with '"' rather than a systemd line-continuation backslash.
func escapeEnvFileValue(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('"')
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteByte(v[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// RenderComposeEnvFile renders a `docker compose --env-file`-compatible .env document
// with deterministic key order and literal-preserving value escaping.
// Unlike systemd EnvironmentFile, Docker Compose expands $VAR inside double quotes, so
// use literal single quotes unless the value contains an apostrophe or an odd trailing
// backslash would consume the closing quote. Double quotes require escaping '\\', '"' and '$'.
func RenderComposeEnvFile(env map[string]string) (string, error) {
	validated, err := ValidateEnv(env)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("# Managed by StackPier\n")

	keys := make([]string, 0, len(validated))
	for k := range validated {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(escapeComposeEnvFileValue(validated[k]))
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func escapeComposeEnvFileValue(v string) string {
	trailingSlashes := len(v) - len(strings.TrimRight(v, `\`))
	if !strings.ContainsRune(v, '\'') && trailingSlashes%2 == 0 {
		return "'" + v + "'"
	}
	var b strings.Builder
	b.Grow(len(v) + 4)
	b.WriteByte('"')
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '$':
			b.WriteString(`\$`)
		default:
			b.WriteByte(v[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// quoteSystemdExecArg escapes one argument for systemd ExecStart= command lines per
// systemd.syntax(7) and systemd.service(5).
func quoteSystemdExecArg(arg string) string {
	if arg != "" && safeExecTokenPattern.MatchString(arg) {
		return arg
	}
	var b strings.Builder
	b.Grow(len(arg) + 4)
	b.WriteByte('"')
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '%':
			b.WriteString(`%%`)
		case '$':
			b.WriteString(`$$`)
		default:
			b.WriteByte(arg[i])
		}
	}
	b.WriteByte('"')
	return b.String()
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

func validateUnitDescription(raw, slug string) (string, error) {
	if raw == "" {
		return fmt.Sprintf("StackPier managed service (%s)", slug), nil
	}
	if containsControlChar(raw) {
		return "", validationError("description", "invalid_characters", "description must not contain control characters or newlines")
	}
	if hasTrailingBackslash(raw) {
		return "", validationError("description", "trailing_backslash", "description must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Sprintf("StackPier managed service (%s)", slug), nil
	}
	if hasTrailingBackslash(trimmed) {
		return "", validationError("description", "trailing_backslash", "description must not end with a line-continuation backslash")
	}
	return trimmed, nil
}

func validateSystemdExecStart(raw string) (string, error) {
	if containsControlChar(raw) {
		return "", validationError("exec_start", "invalid_characters", "exec_start must not contain control characters or newlines")
	}
	if hasTrailingBackslash(raw) {
		return "", validationError("exec_start", "trailing_backslash", "exec_start must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("exec_start", "required", "exec_start must not be empty")
	}
	if hasTrailingBackslash(trimmed) {
		return "", validationError("exec_start", "trailing_backslash", "exec_start must not end with a line-continuation backslash")
	}

	// Reject systemd privilege-escalation prefixes (+, !, !!) in any leading modifier combination
	// (e.g., +, !, !!, -+, @!, :-!!) per systemd.service(5) defense-in-depth.
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", validationError("exec_start", "required", "exec_start must not be empty")
	}
	firstToken := fields[0]
	rest := firstToken
	for len(rest) > 0 {
		switch rest[0] {
		case '+', '!':
			return "", validationError("exec_start", "disallowed_prefix", "exec_start must not use systemd privilege-escalation prefixes ('+' or '!')")
		case '@', '-', ':':
			rest = rest[1:]
		default:
			goto donePrefixCheck
		}
	}
donePrefixCheck:
	if rest == "" {
		return "", validationError("exec_start", "invalid_format", "exec_start must specify an executable command after prefix modifiers")
	}
	return trimmed, nil
}

func validateWorkingDir(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", validationError("working_dir", "must_be_absolute", "working_dir must be an absolute path starting with '/'")
	}
	if !workingDirPattern.MatchString(raw) {
		return "", validationError("working_dir", "invalid_characters", "working_dir contains disallowed characters or whitespace")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return "", validationError("working_dir", "path_traversal", "working_dir must not contain '.' or '..' path segments")
		}
	}
	cleaned := path.Clean(raw)
	if !strings.HasPrefix(cleaned, "/") {
		return "", validationError("working_dir", "must_be_absolute", "working_dir must be an absolute path")
	}
	return cleaned, nil
}

func validateRunUser(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !runUserPattern.MatchString(raw) {
		return "", validationError("run_user", "invalid_format", "run_user must match ^[a-z_][a-z0-9_-]{0,31}$")
	}
	return raw, nil
}

func validateRestartPolicy(raw string) (string, error) {
	if raw == "" {
		return DefaultRestartPolicy, nil
	}
	if _, ok := allowedRestartPolicies[raw]; !ok {
		return "", validationError("restart_policy", "invalid_value", "restart_policy must be a supported systemd Restart policy")
	}
	return raw, nil
}

func validateDesiredState(raw string) (string, error) {
	if raw == "" {
		return DesiredStateRunning, nil
	}
	if raw != DesiredStateRunning && raw != DesiredStateStopped {
		return "", validationError("desired_state", "invalid_value", "desired_state must be 'running' or 'stopped'")
	}
	return raw, nil
}

func validateExtraUnitOptions(opts map[string]string) (map[string]string, error) {
	if len(opts) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(opts))
	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		field := "extra_unit_options." + k
		if _, allowed := allowedExtraUnitOptions[k]; !allowed {
			return nil, validationError(field, "disallowed_option", fmt.Sprintf("extra_unit_options key %q is not allowed", k))
		}
		v := opts[k]
		if containsControlChar(v) {
			return nil, validationError(field, "invalid_characters", "extra_unit_options value must not contain control characters or newlines")
		}
		if hasTrailingBackslash(v) {
			return nil, validationError(field, "trailing_backslash", "extra_unit_options value must not end with a line-continuation backslash")
		}
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, validationError(field, "required", "extra_unit_options value must not be empty")
		}
		if hasTrailingBackslash(trimmed) {
			return nil, validationError(field, "trailing_backslash", "extra_unit_options value must not end with a line-continuation backslash")
		}
		out[k] = trimmed
	}
	return out, nil
}

func validateBinaryArgs(args []string) error {
	for i, arg := range args {
		if containsControlChar(arg) {
			return validationError(fmt.Sprintf("args[%d]", i), "invalid_characters", "args must not contain control characters")
		}
	}
	return nil
}

func validateConfigFiles(files []ConfigFile, workloadDir string) ([]ConfigFile, error) {
	if len(files) == 0 {
		return nil, nil
	}
	out := make([]ConfigFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for i, cf := range files {
		prefix := fmt.Sprintf("config_files[%d]", i)
		relPath, err := validateConfigRelPathField(cf.Path, prefix+".path")
		if err != nil {
			return nil, err
		}
		fullPath := path.Join(workloadDir, relPath)
		if !strings.HasPrefix(fullPath, workloadDir+"/") {
			return nil, validationError(prefix+".path", "path_traversal", "config file path escapes workload directory")
		}
		if _, dup := seen[relPath]; dup {
			return nil, validationError(prefix+".path", "duplicate_path", fmt.Sprintf("duplicate config_files path %q", relPath))
		}
		seen[relPath] = struct{}{}

		if strings.ContainsRune(cf.Content, '\x00') {
			return nil, validationError(prefix+".content", "invalid_characters", "config_files content must not contain NUL bytes")
		}

		mode := cf.Mode
		if mode == "" {
			mode = DefaultConfigFileMode
		} else {
			if !octalFileModePattern.MatchString(mode) {
				return nil, validationError(prefix+".mode", "invalid_format", "config_files mode must be an octal permission string such as '0644'")
			}
			if len(mode) == 3 {
				mode = "0" + mode
			}
		}

		out = append(out, ConfigFile{
			Path:    relPath,
			Content: cf.Content,
			Mode:    mode,
		})
	}
	return out, nil
}

func validateArtifactMeta(id, filename, sha string, content io.Reader) (string, error) {
	if id == "" || id == "." || id == ".." || !safeTokenPattern.MatchString(id) {
		return "", validationError("artifact_id", "invalid_format", "artifact_id must be a safe non-empty path segment")
	}
	if filename == "" || filename == "." || filename == ".." ||
		containsControlChar(filename) ||
		strings.ContainsAny(filename, `/\`) ||
		path.Base(filename) != filename ||
		strings.TrimSpace(filename) == "" {
		return "", validationError("artifact_filename", "invalid_format", "artifact_filename must be a safe single filename")
	}
	if !sha256HexPattern.MatchString(sha) {
		return "", validationError("artifact_sha256", "invalid_format", "artifact_sha256 must be a 64-character hex SHA-256 digest")
	}
	if content == nil {
		return "", validationError("artifact_content", "required", "artifact_content must not be nil")
	}
	return strings.ToLower(sha), nil
}

func validateTaskID(raw string) (string, error) {
	if raw == "" {
		return "task", nil
	}
	if raw == "." || raw == ".." || !taskIDPattern.MatchString(raw) {
		return "", validationError("task_id", "invalid_format", "task_id contains disallowed characters")
	}
	return raw, nil
}

func validateLogLines(lines int) (int, error) {
	if lines == 0 {
		return DefaultLogLines, nil
	}
	if lines < MinLogLines || lines > MaxLogLines {
		return 0, validationError("lines", "out_of_range", fmt.Sprintf("lines must be between %d and %d", MinLogLines, MaxLogLines))
	}
	return lines, nil
}

func validateLogMaxBytes(maxBytes int) (int, error) {
	if maxBytes == 0 {
		return DefaultLogMaxBytes, nil
	}
	if maxBytes < 0 {
		return 0, validationError("max_bytes", "out_of_range", "max_bytes must not be negative")
	}
	return maxBytes, nil
}

type unitRenderConfig struct {
	WorkloadID       string
	Description      string
	WorkingDir       string
	RunUser          string
	EnvFilePath      string
	ExecStart        string
	RestartPolicy    string
	ExtraUnitOptions map[string]string
}

func renderSystemdUnit(cfg unitRenderConfig) (string, error) {
	unitKeys := make([]string, 0)
	serviceKeys := make([]string, 0)
	for k := range cfg.ExtraUnitOptions {
		switch allowedExtraUnitOptions[k] {
		case "Unit":
			unitKeys = append(unitKeys, k)
		case "Service":
			serviceKeys = append(serviceKeys, k)
		default:
			return "", validationError("extra_unit_options."+k, "disallowed_option", fmt.Sprintf("extra_unit_options key %q is not allowed", k))
		}
	}
	sort.Strings(unitKeys)
	sort.Strings(serviceKeys)

	lines := make([]string, 0, 16+len(cfg.ExtraUnitOptions))
	lines = append(lines,
		"[Unit]",
		"Description="+cfg.Description,
		"After=network-online.target",
	)
	for _, k := range unitKeys {
		lines = append(lines, k+"="+cfg.ExtraUnitOptions[k])
	}

	lines = append(lines,
		"",
		"[Service]",
		"Type=simple",
		"WorkingDirectory="+cfg.WorkingDir,
	)
	if cfg.WorkloadID != "" {
		lines = append(lines, "LogExtraFields=STACKPIER_WORKLOAD_ID="+cfg.WorkloadID)
	}
	if cfg.RunUser != "" {
		lines = append(lines, "User="+cfg.RunUser)
	}
	lines = append(lines,
		"EnvironmentFile="+cfg.EnvFilePath,
		"ExecStart="+cfg.ExecStart,
		"Restart="+cfg.RestartPolicy,
	)
	for _, k := range serviceKeys {
		lines = append(lines, k+"="+cfg.ExtraUnitOptions[k])
	}

	lines = append(lines,
		"",
		"[Install]",
		"WantedBy=multi-user.target",
	)

	// Final defense-in-depth invariant check across every rendered line.
	for _, line := range lines {
		if strings.ContainsAny(line, "\x00\r\n") {
			return "", validationError("unit", "invalid_characters", "rendered systemd unit line contains disallowed control characters")
		}
		if hasTrailingBackslash(line) {
			return "", validationError("unit", "trailing_backslash", "rendered systemd unit line must not end with a line-continuation backslash")
		}
	}

	return strings.Join(lines, "\n") + "\n", nil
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

func validationError(field, reason, message string) *apperr.AppError {
	details := map[string]any{"reason": reason}
	if field != "" {
		details["field"] = field
	}
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, message, details)
}
