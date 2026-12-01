package server

import (
	"errors"
	"strconv"
	"strings"
)

// ProbeInfo holds parsed host hardware/OS metadata and capability flags from a Probe run.
type ProbeInfo struct {
	OSInfo           string
	Arch             string
	CPUCores         int
	MemoryTotalBytes int64
	Capabilities     Capabilities
}

// BuildProbeCommand constructs the single-shot non-interactive POSIX shell probe script
// specified in docs/spec/remote-runtime-spec.md §1.2. Each check independently falls back
// so missing sudo or docker compose never aborts the overall probe command.
func BuildProbeCommand(useSudo bool) string {
	dockerCheck := `if docker compose version >/dev/null 2>&1; then cap_compose=true; fi`
	if useSudo {
		dockerCheck = `if docker compose version >/dev/null 2>&1 || sudo -n docker compose version >/dev/null 2>&1; then cap_compose=true; fi`
	}

	return strings.Join([]string{
		`os_name=""`,
		`if [ -r /etc/os-release ]; then os_name=$(sed -n 's/^PRETTY_NAME=//p' /etc/os-release | head -n 1 | sed 's/^"//;s/"$//;s/^'"'"'//;s/'"'"'$//'); fi`,
		`if [ -z "$os_name" ]; then os_name=$(uname -srm 2>/dev/null || true); fi`,
		`arch=$(uname -m 2>/dev/null || true)`,
		`cpu_cores=$(nproc 2>/dev/null || grep -c '^processor' /proc/cpuinfo 2>/dev/null || echo 0)`,
		`mem_bytes=$(awk '/^MemTotal:/ {printf "%.0f", $2 * 1024; exit}' /proc/meminfo 2>/dev/null || echo 0)`,
		`if [ -z "$mem_bytes" ]; then mem_bytes=0; fi`,
		`cap_sudo=false`,
		`if [ "$(id -u 2>/dev/null || echo 1)" = "0" ] || sudo -n true >/dev/null 2>&1; then cap_sudo=true; fi`,
		`cap_systemd=false`,
		`if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then cap_systemd=true; fi`,
		`cap_compose=false`,
		dockerCheck,
		`printf 'OS_PRETTY_NAME=%s\nARCH=%s\nCPU_CORES=%s\nMEM_TOTAL_BYTES=%s\nCAP_SUDO=%s\nCAP_SYSTEMD=%s\nCAP_DOCKER_COMPOSE=%s\n' "$os_name" "$arch" "$cpu_cores" "$mem_bytes" "$cap_sudo" "$cap_systemd" "$cap_compose"`,
	}, "\n")
}

// ParseProbeOutput parses fixed-prefix key=value lines emitted by BuildProbeCommand.
// Unknown or noisy lines (such as MOTD banners) are ignored; returns an error if no
// recognized probe keys were present at all.
func ParseProbeOutput(stdout string) (ProbeInfo, error) {
	var (
		info    ProbeInfo
		seenAny bool
	)

	normalized := strings.ReplaceAll(stdout, "\r\n", "\n")
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		switch key {
		case "OS_PRETTY_NAME":
			seenAny = true
			info.OSInfo = val
		case "ARCH":
			seenAny = true
			info.Arch = val
		case "CPU_CORES":
			seenAny = true
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				info.CPUCores = n
			}
		case "MEM_TOTAL_BYTES":
			seenAny = true
			if n, err := strconv.ParseInt(val, 10, 64); err == nil && n >= 0 {
				info.MemoryTotalBytes = n
			}
		case "CAP_SUDO":
			seenAny = true
			info.Capabilities.Sudo = strings.EqualFold(val, "true")
		case "CAP_SYSTEMD":
			seenAny = true
			info.Capabilities.Systemd = strings.EqualFold(val, "true")
		case "CAP_DOCKER_COMPOSE":
			seenAny = true
			info.Capabilities.DockerCompose = strings.EqualFold(val, "true")
		}
	}

	if !seenAny {
		return ProbeInfo{}, errors.New("probe output contained no recognized metadata fields")
	}
	return info, nil
}
