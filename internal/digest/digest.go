package digest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MaxBytes caps a digest, so it costs an agent's context little: past it,
// the rest of the failures are counted, not listed.
const MaxBytes = 3 << 10

// noRoom is what Parse keeps back from each report's digest, for the line
// that names a later report it had no room for.
const noRoom = 80

// maxLine caps one line of a digest.
const maxLine = 240

// Parse writes the digest from Script's output: one block per report, all
// within MaxBytes, or "" when there was none.
func Parse(out string) string {
	var b strings.Builder
	for _, sec := range strings.Split(out, "#box-digest ")[1:] {
		kind, body, _ := strings.Cut(sec, "\n")
		room := MaxBytes - b.Len()
		if room < 2*reserve {
			if room >= noRoom {
				fmt.Fprintf(&b, "(no room for the %s report's digest; the full log has it)\n", strings.TrimSpace(kind))
			}
			continue
		}
		switch strings.TrimSpace(kind) {
		case "go":
			b.WriteString(goDigest(body, room-noRoom))
		case "vitest":
			b.WriteString(vitestDigest(body, room-noRoom))
		}
	}
	return b.String()
}

type goEvent struct {
	Action      string
	Package     string
	Test        string
	Output      string
	OutputType  string
	ImportPath  string
	FailedBuild string
}

// Go digests a go test -json report, whole or cut down by goReduce.
func Go(report string) string { return goDigest(report, MaxBytes) }

// test is one test in a go test report: its package and name.
type test struct{ pkg, name string }

func goDigest(report string, max int) string {
	var (
		failed     []test
		seen       = map[test]bool{}
		out        = map[test][]string{}
		errAt      = map[test]int{} // out[t]'s first t.Error or t.Fatal line, plus one
		pkgFailed  []string
		pkgSeen    = map[string]bool{}
		pkgOut     = map[string][]string{}
		buildFail  []string
		buildSeen  = map[string]bool{}
		buildOut   = map[string][]string{}
		pass, skip int
		skips      []test // skipped tests, for goSkips
		skipWhy    = map[test]string{}
		ran        []test            // tests that started (run)
		ended      = map[test]bool{} // and passed, skipped or failed
		module     string            // the checkout's module path (box-module)
		any        bool
		reduced    bool // the report is goReduce's (box-start)
		whole      bool // and it ends with box-end: nothing was cut off
	)
	var (
		marked      bool                  // the report marks t.Error lines (Go 1.25 on)
		timedOut    = map[string]string{} // package: the limit it hit, "10m0s"
		timeoutPkgs []string
		unfinished  = map[string][]test{} // by package: still running when it timed out
	)
	sc := bufio.NewScanner(strings.NewReader(report))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var e goEvent
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Action == "" {
			continue
		}
		any = true
		t := test{e.Package, e.Test}
		switch {
		case e.Action == "box-start":
			reduced = true
		case e.Action == "box-count":
			var c struct{ Pass, Skip int }
			json.Unmarshal(sc.Bytes(), &c)
			pass, skip = pass+c.Pass, skip+c.Skip
		case e.Action == "box-skip": // counted in box-count
			if _, ok := skipWhy[t]; !ok {
				skips = append(skips, t)
			}
			skipWhy[t] = e.Output
		case e.Action == "box-end":
			whole = true
		case e.Action == "box-module":
			module = e.Package
		case e.Action == "build-output":
			buildOut[e.ImportPath] = append(buildOut[e.ImportPath], e.Output)
		case e.Action == "build-fail" && !buildSeen[e.ImportPath]:
			buildSeen[e.ImportPath] = true
			buildFail = append(buildFail, e.ImportPath)
		case e.Test == "" && e.Action == "fail":
			if e.FailedBuild != "" {
				if !buildSeen[e.FailedBuild] {
					buildSeen[e.FailedBuild] = true
					buildFail = append(buildFail, e.FailedBuild)
				}
			} else if !pkgSeen[e.Package] {
				pkgSeen[e.Package] = true
				pkgFailed = append(pkgFailed, e.Package)
			}
		case e.Test == "" && e.Action == "output":
			pkgOut[e.Package] = append(pkgOut[e.Package], e.Output)
		case e.Test == "":
		case e.Action == "run":
			ran = append(ran, t)
		case e.Action == "pass":
			pass++
			ended[t] = true
		case e.Action == "skip":
			skip++
			ended[t] = true
			if _, ok := skipWhy[t]; !ok {
				skips = append(skips, t)
				skipWhy[t] = ""
			}
		case e.Action == "fail" && !seen[t]:
			seen[t] = true
			ended[t] = true
			failed = append(failed, t)
		case e.Action == "output" && e.OutputType != "frame":
			out[t] = append(out[t], e.Output)
			if e.OutputType == "error" && errAt[t] == 0 {
				errAt[t] = len(out[t])
				marked = true
			}
		}
		if e.Action == "output" && strings.HasPrefix(e.Output, timeoutPanic) && timedOut[e.Package] == "" {
			timedOut[e.Package] = strings.TrimSpace(strings.TrimPrefix(e.Output, timeoutPanic))
			timeoutPkgs = append(timeoutPkgs, e.Package)
		}
	}
	if !any {
		return ""
	}
	// A test still running when its package failed (a crash) gets no end of
	// its own; its output says what happened (#110). When the package hit go
	// test's time limit, it was still running, not failing: it may pass on its
	// own, so it is listed apart and not counted as failed (#318).
	for _, t := range ran {
		if !ended[t] && pkgSeen[t.pkg] && !seen[t] {
			seen[t] = true
			if timedOut[t.pkg] != "" {
				unfinished[t.pkg] = append(unfinished[t.pkg], t)
			} else {
				failed = append(failed, t)
			}
		}
	}
	// A test that failed only because a subtest did isn't a failure of its
	// own: list and count the subtest. One with a message of its own is: in a
	// report that marks t.Error lines, an error line, a panic or a race, since
	// a t.Log line before the subtest failed is not a message (#415).
	var leaves []test
	for _, t := range failed {
		parent := false
		for _, u := range failed {
			if u.pkg == t.pkg && strings.HasPrefix(u.name, t.name+"/") {
				parent = true
				break
			}
		}
		own := hasOwn(out[t])
		if parent && marked {
			// A parent that never ended died with the binary: what it printed
			// may be the crash, so it keeps the old rule.
			own = errAt[t] > 0 || hasCrash(out[t]) || (!ended[t] && own)
		}
		if !parent || own {
			leaves = append(leaves, t)
		}
	}
	// A failed package whose tests all passed broke outside them (TestMain,
	// a timeout, a crash between tests).
	failedIn := map[string]bool{}
	for _, t := range leaves {
		failedIn[t.pkg] = true
	}

	d := writer{max: max}
	total := pass + skip + len(leaves)
	cut := ""
	if reduced && !whole {
		cut = ", report cut short"
	}
	timeout := ""
	if len(timeoutPkgs) > 0 {
		timeout = ", and go test timed out"
	}
	switch {
	case len(leaves) > 0:
		d.head(fmt.Sprintf("FAIL: %d of %d tests failed%s%s%s (go test)", len(leaves), total, skipped(skip), timeout, cut))
	case len(timeoutPkgs) > 0:
		d.head(fmt.Sprintf("FAIL: go test timed out; %d tests passed%s%s (go test)", pass, skipped(skip), cut))
	case len(buildFail) > 0 || len(pkgFailed) > 0:
		d.head(fmt.Sprintf("FAIL: %d tests passed%s%s, but packages failed (go test)", pass, skipped(skip), cut))
	default:
		d.head(fmt.Sprintf("PASS: %d tests passed%s%s (go test)", pass, skipped(skip), cut))
		goSkips(&d, skip, skips, skipWhy, out, module)
		return d.String()
	}
	for _, p := range buildFail {
		var lines []string
		for _, l := range buildOut[p] {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "# ") {
				lines = append(lines, "  "+l)
			}
		}
		if len(lines) > 3 {
			lines = lines[:3]
		}
		name, _, _ := strings.Cut(p, " [") // "pkg [pkg.test]"
		d.item("build failed: "+name, lines...)
	}
	// Each package that hit go test's time limit and the tests it was still
	// running, first, so failures can't crowd it out, and as lines, not
	// failures: a slow test shouldn't be hunted as a bug (#318). The place
	// is the first frame of the test's own in its goroutine dump, which for
	// a subtest can be its parent's t.Run.
	for _, p := range timeoutPkgs {
		if d.full { // the head says go test timed out
			break
		}
		names := "."
		if len(unfinished[p]) > 0 {
			names = "; still running, not failed:"
		}
		d.line("TIMEOUT " + p + ": go test timed out after " + timedOut[p] + names)
		for i, t := range unfinished[p] {
			loc, _, _ := goProblem(out[t], -1, t.pkg, module)
			s := "  " + t.name
			if loc != "" {
				s += "  " + loc
			}
			if !d.line(s) {
				// The digest is full: say how many more, in the room reserve keeps.
				d.b.WriteString(fmt.Sprintf("  ...and %d more still running\n", len(unfinished[p])-i))
				break
			}
		}
		note := "  go test's -timeout (default 10m) sets this limit, not box's timeout."
		if len(unfinished[p]) > 0 {
			note = "  Tests after these didn't run." + note[1:]
		}
		d.line(note)
	}
	pkg := ""
	for _, t := range leaves {
		if t.pkg != pkg {
			pkg = t.pkg
			d.line(pkg)
		}
		loc, msg, more := goProblem(out[t], errAt[t]-1, t.pkg, module)
		s := "  " + t.name
		if loc != "" {
			s += "  " + loc + ":"
		}
		if msg != "" {
			s += " " + msg
		}
		d.item(s, more...)
	}
	for _, p := range pkgFailed {
		if failedIn[p] || timedOut[p] != "" {
			continue
		}
		// A panic outside any test (in TestMain, say) is named by its frame.
		if loc, msg, _ := goProblem(pkgOut[p], -1, p, module); loc != "" && strings.HasPrefix(msg, "panic: ") {
			d.item("FAIL " + p + "  " + loc + ": " + msg)
			continue
		}
		var lines []string
		for _, l := range pkgOut[p] {
			if l = strings.TrimSpace(l); l != "" && l != "FAIL" && !strings.HasPrefix(l, "FAIL\t") && !strings.HasPrefix(l, "exit status ") {
				lines = append(lines, "  "+l)
			}
		}
		if len(lines) > 3 {
			lines = lines[:3]
		}
		d.item("FAIL "+p, lines...)
	}
	goSkips(&d, skip, skips, skipWhy, out, module) // after the failures, if they leave room
	return d.String()
}

// skipAt splits t.Skip's line into its file:line and message.
var skipAt = regexp.MustCompile(`^([^\s:]+\.go:\d+): (.*)$`)

// skipReason picks the reason from a skipped test's output: the last file:line line,
// which t.Skip prints after any t.Log, else the first line. goReduce picks the same.
func skipReason(lines []string) string {
	first, last := "", ""
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "=== ") || strings.HasPrefix(l, "--- ") {
			continue
		}
		if first == "" {
			first = l
		}
		if skipAt.MatchString(l) {
			last = l
		}
	}
	if last != "" {
		return last
	}
	return first
}

// skipNames is how many skipped tests a digest names: with more, the count says it.
const skipNames = 5

// goSkips names the skipped tests when there are few, each with the reason it gave
// (t.Skip's line, from the reduced report or the test's output), so a test that
// skipped itself, as a permission test does as root, doesn't pass for one that ran
// (#317).
func goSkips(d *writer, n int, skips []test, why map[test]string, out map[test][]string, module string) {
	if n == 0 || n > skipNames || len(skips) == 0 {
		return
	}
	// In the order the box's cut-down report has them, so both give one digest.
	slices.SortFunc(skips, func(a, b test) int { return strings.Compare(a.pkg+" "+a.name, b.pkg+" "+b.name) })
	for _, t := range skips {
		r, ok := why[t]
		if !ok || r == "" {
			r = skipReason(out[t])
		}
		s := "  skipped " + t.name
		if r = strings.TrimSpace(r); r != "" {
			if m := skipAt.FindStringSubmatch(r); m != nil { // file:line from the package's dir
				r = inPackage(m[1], t.pkg, module) + ": " + m[2]
			}
			s += "  " + r
		}
		if !d.line(s) {
			return
		}
	}
}

// inPackage makes a file:line that go test printed relative to its
// package's directory (an assertion's) relative to the checkout, as a
// panic's or a build error's is, when the package is in the checkout's
// module (#110).
func inPackage(loc, pkg, module string) string {
	if module == "" || loc == "" || strings.Contains(loc, "/") {
		return loc
	}
	dir, ok := strings.CutPrefix(pkg, module)
	if !ok || (dir != "" && !strings.HasPrefix(dir, "/")) {
		return loc
	}
	if dir = strings.TrimPrefix(dir, "/"); dir == "" {
		return loc
	}
	return dir + "/" + loc
}

// timeoutPanic starts the line go test prints when a package hits -timeout.
const timeoutPanic = "panic: test timed out after "

// hasCrash says whether a test's output has a panic, a fatal runtime error
// (a stack overflow, concurrent map writes) or a data race, which fail a test
// with no t.Error line.
func hasCrash(lines []string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, "panic: ") || strings.HasPrefix(l, "fatal error: ") || strings.Contains(l, "WARNING: DATA RACE") || strings.Contains(l, "race detected during execution of test") {
			return true
		}
	}
	return false
}

// hasOwn says whether a test's output has a line of its own, not just the
// "--- FAIL" frames of its subtests.
func hasOwn(lines []string) bool {
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "--- ") && !strings.HasPrefix(l, "=== ") {
			return true
		}
	}
	return false
}

var (
	goAssert = regexp.MustCompile(`^\s*([\w.@+/-]+\.go):(\d+): ?(.*)$`)
	goFrame  = regexp.MustCompile(`^\t(\S+\.go):(\d+)(?: \+0x[0-9a-f]+)?$`)
	// raceFrame is a frame in a race report, indented with spaces.
	raceFrame = regexp.MustCompile(`^\s+(/\S+\.go):(\d+)(?: \+0x[0-9a-f]+)?$`)
)

// goProblem finds a failed test's problem in its output: a panic and the
// frame it came from, else a data race, else its file:line message (its
// package-relative file is made checkout-relative with pkg and module), else
// its first line. The message is lines[errAt], the first t.Error or t.Fatal
// line, which go test -json marks since Go 1.25; without that mark
// (errAt < 0) it is the last file:line line, since t.Log lines look the same
// and a test usually ends with why it failed (#332). more is up to
// two lines that continue the message.
func goProblem(lines []string, errAt int, pkg, module string) (loc, msg string, more []string) {
	for i, l := range lines {
		l = strings.TrimRight(l, "\n")
		if !strings.HasPrefix(l, "panic: ") {
			continue
		}
		msg = strings.TrimSuffix(strings.TrimSuffix(l, " [recovered, repanicked]"), " [recovered]")
		// The frame under the last panic( call is where it panicked, unless
		// that is in the runtime or testing (a nil map write, say): then the
		// first frame of the caller's own code.
		start := i + 1
		for j := i + 1; j < len(lines); j++ {
			if strings.HasPrefix(lines[j], "panic(") {
				start = j + 1
			}
		}
		for j := start; j < len(lines); j++ {
			if m := goFrame.FindStringSubmatch(strings.TrimRight(lines[j], "\n")); m != nil && !goroot(m[1]) {
				return rel(m[1]) + ":" + m[2], msg, nil
			}
		}
		return "", msg, nil
	}
	// A data race fails its test through the testing package's own line: the
	// race report's first frame in the checkout is where it is (#110).
	for i, l := range lines {
		if strings.TrimSpace(l) != "WARNING: DATA RACE" {
			continue
		}
		for _, f := range lines[i+1:] {
			if m := raceFrame.FindStringSubmatch(strings.TrimRight(f, "\n")); m != nil && !goroot(m[1]) {
				return rel(m[1]) + ":" + m[2], "data race", nil
			}
		}
		return "", "data race", nil
	}
	assert := func(i int) []string { return goAssert.FindStringSubmatch(strings.TrimRight(lines[i], "\n")) }
	i := -1
	if errAt >= 0 && errAt < len(lines) && assert(errAt) != nil {
		i = errAt
	} else {
		for i = len(lines) - 1; i >= 0 && assert(i) == nil; i-- {
		}
	}
	if i >= 0 {
		l, m := lines[i], assert(i)
		indent := len(l) - len(strings.TrimLeft(l, " \t"))
		for _, c := range lines[i+1:] {
			ci := len(c) - len(strings.TrimLeft(c, " \t"))
			c = strings.TrimSpace(c)
			if ci <= indent || c == "" || len(more) == 2 {
				break
			}
			more = append(more, "      "+c)
		}
		return inPackage(rel(m[1])+":"+m[2], pkg, module), m[3], more
	}
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "--- ") && !strings.HasPrefix(l, "=== ") {
			return "", l, nil
		}
	}
	return "", "", nil
}

// goroot says whether a frame's file is Go's own (the runtime, testing).
func goroot(file string) bool {
	return strings.Contains(file, "/go/src/") || strings.HasPrefix(file, "/usr/local/go/") || strings.HasPrefix(file, "/usr/lib/go") ||
		file == "_testmain.go" // go test's generated main, in a timeout's stacks
}

// rel makes a path in a job's checkout relative to it: /work/<repo>/... in a box and
// /tmp/agent-box-<job>-<random>/work/<repo>/... on a cloud runner.
func rel(p string) string {
	if dir, r, ok := strings.Cut(p, "/work/"); ok && (dir == "" || strings.HasPrefix(dir, "/tmp/agent-box-")) {
		if _, after, ok := strings.Cut(r, "/"); ok {
			return after
		}
	}
	return p
}

func skipped(n int) string {
	if n == 0 {
		return ""
	}
	return ", " + strconv.Itoa(n) + " skipped"
}

// writer builds a digest within max bytes, always keeping room for the
// line that says how many failures didn't fit.
type writer struct {
	b       strings.Builder
	max     int
	full    bool
	dropped int
}

const reserve = 120

func (w *writer) head(s string) { w.b.WriteString(clip(s) + "\n") }

// line adds one line if it fits.
func (w *writer) line(s string) bool {
	s = clip(s) + "\n"
	if w.full || w.b.Len()+len(s) > w.max-reserve {
		w.full = true
		return false
	}
	w.b.WriteString(s)
	return true
}

// item adds one failure, a line and its continuation lines, all or none;
// once the digest is full, it counts the failure instead.
func (w *writer) item(s string, more ...string) bool {
	all := clip(s) + "\n"
	for _, m := range more {
		all += clip(m) + "\n"
	}
	if w.full || w.b.Len()+len(all) > w.max-reserve {
		w.full = true
		w.dropped++
		return false
	}
	w.b.WriteString(all)
	return true
}

func (w *writer) String() string {
	if w.dropped == 0 {
		return w.b.String()
	}
	return w.b.String() + fmt.Sprintf("  ...and %d more failures; the full log has them\n", w.dropped)
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

// clip makes s one line of at most maxLine bytes, from whole characters.
func clip(s string) string {
	s = ansi.ReplaceAllString(s, "")
	s = strings.TrimRight(strings.ReplaceAll(s, "\r", ""), "\n")
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) <= maxLine {
		return s
	}
	cut := maxLine
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
