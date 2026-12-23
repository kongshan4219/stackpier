package workload

import "github.com/kongshan4219/stackpier/internal/workload/driver"

func verifiedState(w Workload, s driver.Site) bool {
	if w.Type != TypeDockerCompose {
		return s.Unit == w.Runtime.PendingDesired && s.Enabled == (s.Unit == "running" || s.Unit == "enabled")
	}
	if s.Compose == nil || s.Unit != w.Runtime.PendingDesired {
		return false
	}
	if s.Unit == "running" {
		return len(s.Compose.Proof.IDs) > 0
	}
	return s.Unit == "stopped"
}
