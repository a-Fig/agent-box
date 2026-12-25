package main

import (
	"context"
	"net/http"
	"time"

	"github.com/a-Fig/agent-box/internal/boxd"
	"github.com/a-Fig/agent-box/internal/controller"
)

// notesHandler serves /api/notes as a boxd that is the fleet manager does (#499), seeded with
// made-up notes, so a host's page shows its notes and can edit them.
func notesHandler(now func() time.Time) http.Handler {
	mgr := &controller.MemServer{HostToken: "dev-host", ClientToken: "dev-client", Now: now}
	client := boxd.ManagerNotesClient(mgr, "dev-client")
	ctx := context.Background()
	const id = "example-pc"
	client.PutNotes(ctx, id, controller.PutNotesRequest{By: "owner", Prose: "Old gaming PC in the study. Its owner takes it back for games most evenings (My PC), and it crashes now and then: keep long runs for the weekend.",
		Specs: map[string]string{"gpu": "Example GPU, 8 GB", "reliability": "crashes ~2x a week", "availability": "weekends; evenings are My PC"}})
	client.AppendNote(ctx, id, controller.AppendNoteRequest{By: "agent: claude-code t3 example-thread", Text: "Lost power during job pc.20261126-040000-abcd; the PC rebooted."})
	client.AppendNote(ctx, id, controller.AppendNoteRequest{By: "agent: codex t3 other-thread", Text: "Disk was slow during a large build: about 40 MB/s writes."})
	w := &boxd.Watcher{Whois: func(context.Context, string) string { return "" }}
	return (&boxd.Server{W: w, Notes: boxd.HostNotesStore{Client: client, ID: id, Editable: true}}).Handler()
}
