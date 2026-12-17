package doctor

import (
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

// An idle instance is flagged with its way out, a stopped port of a running
// instance as a 502 route; with neither, one ok line.
func TestInstancesFlagsIdleAndDeadRoutes(t *testing.T) {
	orphan := orchestrator.OverviewInstance{Idle: true, RunsIn: []string{"shop"},
		Instance: &registry.Instance{Name: "plugin", State: "up", Ports: map[string]int{"web": 20003}}}
	api := orchestrator.OverviewInstance{Hosts: map[string]string{"web": orchestrator.HostStopped},
		Instance: &registry.Instance{Name: "api", Root: "/src/api", State: "up", Ports: map[string]int{"web": 20000}}}
	ok := orchestrator.OverviewInstance{Hosts: map[string]string{"web": orchestrator.HostListening},
		Instance: &registry.Instance{Name: "billing", State: "up", Ports: map[string]int{"web": 20004}}}

	got := Instances(orchestrator.Overview{Groups: []*orchestrator.OverviewGroup{{Instances: []orchestrator.OverviewInstance{orphan, api, ok}}}})
	if len(got) != 2 {
		t.Fatalf("checks: %+v", got)
	}
	if got[0].Status != Warn || !strings.Contains(got[0].Detail, "shop") || !strings.Contains(got[0].Fix, "holt destroy --instance plugin") {
		t.Errorf("idle: %+v", got[0])
	}
	if got[1].Name != "route api web" || !strings.Contains(got[1].Detail, "20000") || !strings.Contains(got[1].Fix, "/src/api") {
		t.Errorf("route: %+v", got[1])
	}
	if got := Instances(orchestrator.Overview{Groups: []*orchestrator.OverviewGroup{{Instances: []orchestrator.OverviewInstance{ok}}}}); len(got) != 1 || got[0].Status != OK {
		t.Errorf("all serving: %+v", got)
	}
}
