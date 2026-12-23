package driver

import (
	_ "embed"
	"regexp"
)

//go:embed project_compose.py
var composeProjectScript string

var ProjectServiceName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

type ComposeCommand struct {
	File   string
	Wait   int
	Filter string
}

type ComposeProof struct {
	File     string
	Services []string
	IDs      []string
}

type ComposeSite struct {
	Proof    ComposeProof
	Services []ProjectService
}

type RemovedContainer struct {
	Service string `json:"service"`
	Name    string `json:"container"`
}

type ProjectService struct {
	Service    string             `json:"service"`
	Containers []ProjectContainer `json:"containers"`
}

type ProjectContainer struct {
	ID        string  `json:"id,omitempty"`
	Image     string  `json:"image,omitempty"`
	Name      string  `json:"name"`
	State     string  `json:"state"`
	Health    *string `json:"health"`
	Exit      *int    `json:"exit_code"`
	Completed bool    `json:"completed,omitempty"`
}
