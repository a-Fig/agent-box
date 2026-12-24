package boxd

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

const askFpr = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// newAskRig is a host whose Incus answers what a connect line needs.
func newAskRig(t *testing.T) *queueRig {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "shared"})
	r.w.MachineID = "server-1"
	r.f.cliOut = map[string]string{
		"config get core.https_address": ":8443\n",
		"info":                          "config: {}\nenvironment:\n  certificate_fingerprint: " + askFpr + "\n",
		"config trust add box-laptop --restricted --projects agents": "Client box-laptop certificate add token:\ntok-1\n",
		"config trust list --format json": `[
			{"name":"box-laptop","type":"client","restricted":true,"projects":["agents"],"fingerprint":"aa11"},
			{"name":"box-server-1","type":"client","restricted":true,"projects":["agents"],"fingerprint":"ee55"},
			{"name":"owner","type":"client","restricted":false,"projects":[],"fingerprint":"bb22"},
			{"name":"other","type":"client","restricted":true,"projects":["web"],"fingerprint":"cc33"},
			{"name":"box-desk","type":"client","restricted":true,"projects":["agents"],"fingerprint":"dd44"}]`,
	}
	return r
}

func (r *queueRig) askNew(name string) dash.AskReply {
	r.t.Helper()
	code, b := r.post("/api/connect", `{"name":"`+name+`"}`)
	var a dash.AskReply
	if json.Unmarshal(b, &a); code != 200 || a.ID == "" || len(a.Code) != 4 {
		r.t.Fatalf("ask: %d %s", code, b)
	}
	return a
}

func (r *queueRig) askState(id string) dash.AskAnswer {
	r.t.Helper()
	code, b := r.post("/api/connect/"+id, "{}")
	var a dash.AskAnswer
	if json.Unmarshal(b, &a); code != 200 {
		r.t.Fatalf("look: %d %s", code, b)
	}
	return a
}

func TestAskToConnect(t *testing.T) {
	r := newAskRig(t)
	a := r.askNew("laptop")
	st := r.w.State()
	if len(st.Asks) != 1 || st.Asks[0].Code != a.Code || st.Asks[0].Name != "laptop" {
		t.Fatalf("on the page: %+v", st.Asks)
	}
	if b, _ := json.Marshal(st); strings.Contains(string(b), a.ID) {
		t.Error("the page's state holds the asking computer's secret")
	}
	if got := r.askState(a.ID); got.State != dash.AskWaiting || got.Line != "" {
		t.Errorf("before an answer: %+v", got)
	}
	for _, c := range r.f.cli {
		if strings.Contains(c, "trust") {
			t.Errorf("%q ran before the owner answered", c)
		}
	}
	if code, b := r.post("/api/asks/"+a.Code, `{"approve":true}`); code != 200 || strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("approve: %d %s", code, b)
	}
	if code, _ := r.post("/api/asks/"+a.Code, `{"approve":false}`); code != 404 {
		t.Errorf("answered twice: %d", code)
	}
	want := "echo " + askFpr + " | incus remote add server-1 https://127.0.0.1:8443 --token tok-1 --project agents"
	if got := r.askState(a.ID); got.State != dash.AskApproved || got.Line != want {
		t.Errorf("approved: %+v", got)
	}
	// The same line again, in case the answer was lost, until the computer stops looking.
	n := len(r.f.cli)
	if got := r.askState(a.ID); got.Line != want || len(r.f.cli) != n {
		t.Errorf("again: %+v, ran %q", got, r.f.cli[n:])
	}
	r.c.add(askQuit + time.Second)
	if got := r.askState(a.ID); got.State != dash.AskGone {
		t.Errorf("later: %+v", got)
	}

	a = r.askNew("laptop")
	r.post("/api/asks/"+a.Code, `{"approve":false}`)
	if got := r.askState(a.ID); got.State != dash.AskRefused || got.Line != "" {
		t.Errorf("refused: %+v", got)
	}
}

// A token Incus didn't make doesn't cost the approval.
func TestAskTriesTheTokenAgain(t *testing.T) {
	r := newAskRig(t)
	a := r.askNew("laptop")
	r.post("/api/asks/"+a.Code, `{"approve":true}`)
	r.f.cliErr = func([]string) error { return errors.New("no answer") }
	if code, b := r.post("/api/connect/"+a.ID, "{}"); code != 502 || !strings.Contains(string(b), "it was approved, but Incus didn't make its token") {
		t.Errorf("Incus down: %d %s", code, b)
	}
	r.f.cliErr = nil
	if got := r.askState(a.ID); got.State != dash.AskApproved || !strings.Contains(got.Line, "--token tok-1") {
		t.Errorf("Incus back: %+v", got)
	}
}

func TestAskEnds(t *testing.T) {
	r := newAskRig(t)
	// The computer stopped waiting: an answer after that lets nobody in.
	a := r.askNew("laptop")
	r.c.add(askQuit + time.Second)
	if code, _ := r.post("/api/asks/"+a.Code, `{"approve":true}`); code != 404 || len(r.w.State().Asks) != 0 {
		t.Errorf("a computer that left could be approved: %d", code)
	}
	// A look or two that got lost isn't leaving.
	a = r.askNew("laptop")
	r.c.add(70 * time.Second)
	if got := r.askState(a.ID); got.State != dash.AskWaiting {
		t.Errorf("after two lost looks: %+v", got)
	}
	// It waits, but nobody answers.
	a = r.askNew("laptop")
	for range int(askFor/(20*time.Second)) + 1 {
		r.c.add(20 * time.Second)
		r.askState(a.ID)
	}
	if got := r.askState(a.ID); got.State != dash.AskGone {
		t.Errorf("after 10 minutes: %+v", got)
	}

	for range maxAsks {
		r.askNew("laptop")
	}
	if code, _ := r.post("/api/connect", `{"name":"laptop"}`); code != 409 {
		t.Errorf("one more than may wait: %d", code)
	}
	for _, name := range []string{"", "a b", "--restricted", "x\ny"} {
		b, _ := json.Marshal(dash.AskBody{Name: name})
		if code, _ := r.post("/api/connect", string(b)); code != 400 {
			t.Errorf("name %q: %d", name, code)
		}
	}
}

// An overflow host needs its waker's address too, so it can't be asked.
func TestAskOverflowHost(t *testing.T) {
	r := newAskRig(t)
	r.w.Overflow = true
	resp, err := http.Get(r.srv.URL + "/api/connect")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if code, _ := r.post("/api/connect", `{"name":"laptop"}`); code != 400 || resp.StatusCode != 404 {
		t.Errorf("GET %d, POST %d", resp.StatusCode, code)
	}
}

func TestClients(t *testing.T) {
	r := newAskRig(t)
	resp, err := http.Get(r.srv.URL + "/api/clients")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got []dash.Client
	if json.NewDecoder(resp.Body).Decode(&got); len(got) != 3 || got[0] != (dash.Client{Fingerprint: "ee55"}) || got[1].Name != "desk" || got[2] != (dash.Client{Name: "laptop", Fingerprint: "aa11"}) {
		t.Fatalf("clients: %+v", got)
	}
	// One that isn't for the boxes' project can't be removed from here.
	if code, _ := r.post("/api/clients/bb22/remove", "{}"); code != 404 {
		t.Errorf("the owner's own certificate: %d", code)
	}
	code, b := r.post("/api/clients/aa11/remove", "{}")
	if last := r.f.cli[len(r.f.cli)-1]; code != 200 || last != "config trust remove aa11" || strings.Contains(string(b), "aa11") {
		t.Errorf("remove: %d %s, ran %q", code, b, last)
	}
	r.f.cliErr = func([]string) error { return errors.New("no answer") }
	if code, _ := r.post("/api/clients/dd44/remove", "{}"); code != 502 {
		t.Errorf("Incus down: %d", code)
	}
}
