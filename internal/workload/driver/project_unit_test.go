package driver_test

import (
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestProjectJournalIdentity(t *testing.T) {
	const id = "25849cc6-b896-488e-a0c5-7f5b0eb86f3e"
	for _, kind := range []string{"binary", "systemd_service", "systemd_timer"} {
		t.Run(kind, func(t *testing.T) {
			program := driver.ProjectProgram{Executable: "bin/app", ExecStart: "/bin/true"}
			units, err := program.Units("/opt/stackpier", "demo", id, kind, []string{"daily"})
			if err != nil {
				t.Fatal(err)
			}
			_, service, ok := strings.Cut(units.Service, "[Service]\n")
			service, _, _ = strings.Cut(service, "\n[")
			if !ok || !strings.Contains(service, "LogExtraFields=STACKPIER_WORKLOAD_ID="+id+"\n") {
				t.Fatalf("missing instance journal field in service: %s", units.Service)
			}
			if strings.Contains(units.Timer, "LogExtraFields=") {
				t.Fatal("journal field belongs on the service")
			}
		})
	}
}
