package workload

import (
	"encoding/json"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func composeCommand(w Workload) *driver.ComposeCommand {
	if w.Type != TypeDockerCompose {
		return nil
	}
	file := w.Runtime.Compose.File
	if file == "" {
		var spec driver.ProjectProgram
		_ = json.Unmarshal(w.Spec, &spec)
		file = spec.ComposeFile
	}
	return &driver.ComposeCommand{File: file}
}
