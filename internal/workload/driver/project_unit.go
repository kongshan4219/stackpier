package driver

import (
	"path"
	"strings"
)

// ProjectProgram is the frozen, type-checked spec of a project.
// Pointers preserve an empty argument list and an explicitly disabled catch-up.
type ProjectProgram struct {
	ComposeFile  string    `json:"compose_file,omitempty"`
	Executable   string    `json:"executable,omitempty"`
	Args         *[]string `json:"args,omitempty"`
	ExecStart    string    `json:"exec_start,omitempty"`
	WorkingDir   string    `json:"working_dir,omitempty"`
	RunUser      string    `json:"run_user,omitempty"`
	Restart      string    `json:"restart_policy,omitempty"`
	ScheduleType string    `json:"schedule_type,omitempty"`
	Schedule     string    `json:"schedule,omitempty"`
	Persistent   *bool     `json:"persistent,omitempty"`
}

func (b *ProjectProgram) Normalize(kind string) error {
	if kind == "docker_compose" {
		if b.ComposeFile == "" {
			return validationError("spec_json.compose_file", "required", "请选择 Compose 文件")
		}
		return nil
	}
	if b.WorkingDir == "" {
		b.WorkingDir = "."
	}
	if path.IsAbs(b.WorkingDir) || path.Clean(b.WorkingDir) != b.WorkingDir || b.WorkingDir == ".." || strings.HasPrefix(b.WorkingDir, "../") || containsControlChar(b.WorkingDir) {
		return validationError("spec_json.working_dir", "invalid_path", "请使用项目内的相对目录")
	}
	if _, err := validateRunUser(b.RunUser); err != nil {
		return err
	}
	var err error
	switch kind {
	case "binary":
		if b.Executable == "" {
			return validationError("spec_json.executable", "required", "请选择程序文件")
		}
		if b.Args == nil {
			b.Args = &[]string{}
		}
		if err = validateBinaryArgs(*b.Args); err != nil {
			return err
		}
	case "systemd_service", "systemd_timer":
		b.ExecStart, err = validateSystemdExecStart(b.ExecStart)
		if err != nil {
			return err
		}
	default:
		return validationError("type", "unsupported", "不支持的工作负载类型")
	}
	if kind == "systemd_timer" {
		if b.Persistent == nil {
			enabled := true
			b.Persistent = &enabled
		}
		return nil
	}
	b.Restart, err = validateRestartPolicy(b.Restart)
	return err
}

type ProjectUnits struct{ Service, Timer string }

func (b ProjectProgram) Units(root, slug, id, kind string, calendars []string) (ProjectUnits, error) {
	var units ProjectUnits
	ns, err := ValidateNamespace(root, slug, "", "")
	if err != nil {
		return units, err
	}
	if err = b.Normalize(kind); err != nil {
		return units, err
	}
	project := path.Join(ns.WorkloadDir, "project")
	description := "StackPier " + slug
	marker := "# StackPier workload " + id + "\n"
	dir := strings.ReplaceAll(path.Join(project, b.WorkingDir), "%", "%%")
	env := path.Join(ns.WorkloadDir, ".env")
	if kind == "systemd_timer" {
		rules, err := validateOnCalendars(calendars)
		if err != nil {
			return units, err
		}
		svc, err := renderTimerServiceUnit(timerServiceRenderConfig{
			WorkloadID: id, Description: description, RunUser: b.RunUser,
			WorkingDir: dir, EnvFilePath: env, ExecStart: b.ExecStart,
		})
		if err != nil {
			return units, err
		}
		timer, err := renderTimerUnit(timerUnitRenderConfig{Description: description, OnCalendars: rules, Persistent: *b.Persistent, ServiceUnit: ns.UnitName})
		if err != nil {
			return units, err
		}
		return ProjectUnits{Service: marker + svc, Timer: marker + timer}, nil
	}
	exec := b.ExecStart
	if kind == "binary" {
		command := []string{quoteSystemdExecArg(path.Join(project, b.Executable))}
		for _, arg := range *b.Args {
			command = append(command, quoteSystemdExecArg(arg))
		}
		exec = strings.Join(command, " ")
	}
	svc, err := renderSystemdUnit(unitRenderConfig{
		WorkloadID: id, Description: description, RunUser: b.RunUser,
		WorkingDir: dir, EnvFilePath: env, ExecStart: exec, RestartPolicy: b.Restart,
	})
	if err != nil {
		return units, err
	}
	return ProjectUnits{Service: marker + svc}, nil
}
