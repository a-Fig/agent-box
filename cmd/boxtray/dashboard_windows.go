//go:build windows

package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/desktop"
)

// dashLookupTimeout bounds a click's lookup: one wsl.exe call, a second or so when the distro runs.
const dashLookupTimeout = 30 * time.Second

// runDashboard is `boxtray.exe --dashboard --url <page>`: the dashboard's window, until it is
// closed. It takes no mutex and writes no mode, so it never stands in for the tray or the
// enforcer. What goes wrong goes to boxtray.log.
func runDashboard(page string) {
	lg = openLog(logPath(), maxLogBytes)
	log.SetFlags(0)
	log.SetOutput(logWriter{}) // internal/desktop reports through the standard log
	if !desktop.Supported {
		lg.Printf("dashboard: this build has no window; opening %s in the browser", page)
	} else if err := desktop.Run(context.Background(), desktop.Options{URL: page, Open: browse}); err != nil {
		lg.Printf("dashboard: the window failed (%v); opening %s in the browser", err, page)
	} else {
		return
	}
	if err := browse(page); err != nil {
		lg.Printf("dashboard: couldn't open the browser: %v", err)
	}
}

type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) {
	lg.Printf("dashboard: %s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// browse opens link in the default browser.
func browse(link string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// dashOpener is the tray's side of Open dashboard.
type dashOpener struct{ res *dashResolver }

// open finds the address and starts the window's process. It returns at once; the work is on a
// goroutine of its own, never the UI thread.
func (o *dashOpener) open() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), dashLookupTimeout)
		defer cancel()
		page, err := o.res.resolve(ctx)
		if err != nil {
			lg.Printf("Open dashboard: %v", err)
			return
		}
		exe, err := os.Executable()
		if err != nil {
			lg.Printf("Open dashboard: %v", err)
			return
		}
		// The window logs to boxtray.log itself; its stdout and stderr go nowhere.
		null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			lg.Printf("Open dashboard: %v", err)
			return
		}
		defer null.Close()
		if _, err := desktop.Detach(exe, []string{"--dashboard", "--url", page}, null); err != nil {
			lg.Printf("Open dashboard: couldn't start the window (%v); opening %s in the browser", err, page)
			if err := browse(page); err != nil {
				lg.Printf("Open dashboard: couldn't open the browser: %v", err)
			}
			return
		}
		lg.Printf("Open dashboard: %s", page)
	}()
}
