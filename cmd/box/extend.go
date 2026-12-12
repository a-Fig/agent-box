package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Extend adds hours to a box's expiry through boxd's extend control, the
// page's +1h / +4h / +24h (#469), so boxd holds the box and logs who asked.
// boxd names a box by its name and createdAt, which box reads from the
// host's state first.
func (a *App) Extend(ctx context.Context, name string, hours int) error {
	if a.Project != mode.Project {
		return fmt.Errorf("box extend goes through boxd, which runs boxes in project %s, not %s", mode.Project, a.Project)
	}
	state := a.boxdURL(ctx, "/api/state")
	if state == "" {
		return errors.New("the host's address isn't known here; box ui extends a box from the page")
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	code, body, err := a.boxdRequest(ctx, http.MethodGet, state, "", nil)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return errors.New(boxdError(code, body))
	}
	var s struct {
		Boxes []dash.Box `json:"boxes"`
	}
	if err := json.Unmarshal(body, &s); err != nil {
		return fmt.Errorf("reading the host's state: %w", err)
	}
	i := slices.IndexFunc(s.Boxes, func(b dash.Box) bool { return b.Name == name })
	if i < 0 {
		return fmt.Errorf("the host doesn't list a box %s (a box made seconds ago may not be listed yet; box ls shows the boxes)", name)
	}
	if s.Boxes[i].Service {
		return fmt.Errorf("%s is a service and never expires", name) // boxd would take it, then clear the expiry
	}
	req, _ := json.Marshal(dash.ExtendBody{Hours: hours, CreatedAt: s.Boxes[i].CreatedAt})
	address := strings.TrimSuffix(state, "/api/state") + "/api/boxes/" + url.PathEscape(name) + "/extend"
	code, body, err = a.boxdRequest(ctx, http.MethodPost, address, "application/json", bytes.NewReader(req))
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return errors.New(boxdError(code, body))
	}
	var b dash.Box
	if json.Unmarshal(body, &b) != nil || b.ExpiresAt == nil {
		fmt.Fprintf(a.Out, "extended %s by %dh\n", name, hours)
		return nil
	}
	fmt.Fprintf(a.Out, "%s now expires %s\n", name, b.ExpiresAt.Local().Format(time.DateTime))
	return nil
}

// parseExtendHours reads 1h, 4h or 24h.
func parseExtendHours(s string) (int, error) {
	d, err := time.ParseDuration(s)
	h := int(d / time.Hour)
	if err != nil || d != time.Duration(h)*time.Hour || !slices.Contains(dash.ExtendHours, h) {
		return 0, fmt.Errorf("%q: a box extends by 1h, 4h or 24h", s)
	}
	return h, nil
}
