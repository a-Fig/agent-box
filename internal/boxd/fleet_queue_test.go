package boxd

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// What the controller's queue plans with: the room now, and once every box that ends by itself is
// gone. A service stays, and a cap that isn't set is no limit.
func TestMachineReportsItsSpace(t *testing.T) {
	r := holdRig(t, "8", "medium", "small", "gpu")
	r.f.set(func() {
		r.f.ins[1].Config[jobrun.ServiceKey] = "true"
		r.f.ins[1].ExpandedConfig = nil
	})
	r.poll()
	m := r.w.State().Machines[0]
	small, _ := mode.LookupSize("small")
	if m.Free == nil || m.Free.CPU != 0 || m.Free.Disk != -1 || m.Free.Instances != 7 || m.Free.GPU != mode.GPUBoxes-1 {
		t.Errorf("free: %+v", m.Free)
	}
	if m.MostFree == nil || m.MostFree.CPU != 8-small.CPUs || m.MostFree.Instances != 9 || m.MostFree.GPU != mode.GPUBoxes {
		t.Errorf("most free: %+v", m.MostFree)
	}
}

// The page's front and cancel on the fleet's line go to the controller with this host's token (#844).
func TestFleetQueueThroughController(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	ctx := context.Background()
	cs := httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"})
	defer cs.Close()
	host := &controller.Client{URL: cs.URL, Token: "host-secret"}
	box := &controller.Client{URL: cs.URL, Token: "client-secret"}
	r.srv.Close()
	r.srv = httptest.NewServer((&Server{W: r.w, Controller: host}).Handler())
	t.Cleanup(r.srv.Close)
	if _, err := host.SetHostOff(ctx, "pc", true, ""); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{"api.1", "web.1"} {
		if _, err := box.AddTicket(ctx, controller.TicketRequest{Job: job, Size: "medium", Hosts: []controller.TicketHost{{ID: "pc"}}}); err != nil {
			t.Fatal(err)
		}
	}
	line := func() string {
		var out []string
		for _, q := range r.w.State().FleetQueue {
			out = append(out, q.Job)
		}
		return strings.Join(out, " ")
	}
	_, st, err := readFleet(ctx, host)
	if err != nil || len(st.FleetQueue) != 2 {
		t.Fatalf("the mirror reads %+v, %v", st, err)
	}
	if code, b := r.post("/api/fleet/queue/web.1/front", `{}`); code != 200 || line() != "web.1 api.1" {
		t.Fatalf("front: %d %s, line %q", code, b, line())
	}
	if code, b := r.post("/api/fleet/queue/web.1/cancel", `{}`); code != 200 || line() != "api.1" {
		t.Fatalf("cancel: %d %s, line %q", code, b, line())
	}
	for _, verb := range []string{"front", "cancel"} {
		if code, b := r.post("/api/fleet/queue/web.1/"+verb, `{}`); code != 409 || !strings.Contains(string(b), dash.CodeNotRunning) {
			t.Errorf("%s on a job that left: %d %s", verb, code, b)
		}
	}
	if controller.TrimState(r.w.State()).FleetQueue != nil {
		t.Error("boxd publishes the controller's own line back to it")
	}
}
