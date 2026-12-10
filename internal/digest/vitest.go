package digest

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// vitestReport is the part of vitest's JSON reporter (Jest's shape) that a
// digest uses.
type vitestReport struct {
	NumTotalTests   *int `json:"numTotalTests"`
	NumPassedTests  int  `json:"numPassedTests"`
	NumFailedTests  int  `json:"numFailedTests"`
	NumPendingTests int  `json:"numPendingTests"`
	NumTodoTests    int  `json:"numTodoTests"`
	// Skipped is vitestReduce's: the first skipped or todo tests' full names.
	Skipped     []string `json:"skipped"`
	TestResults []struct {
		Name             string `json:"name"`
		Status           string `json:"status"`
		Message          string `json:"message"`
		AssertionResults []struct {
			FullName string `json:"fullName"`
			Status   string `json:"status"`
			Location *struct {
				Line int `json:"line"`
			} `json:"location"`
			FailureMessages []string `json:"failureMessages"`
		} `json:"assertionResults"`
	} `json:"testResults"`
}

// Vitest digests vitest's JSON report, whole or cut down by vitestReduce.
func Vitest(report string) string { return vitestDigest(report, MaxBytes) }

func vitestDigest(report string, max int) string {
	var r vitestReport
	if json.Unmarshal([]byte(strings.TrimSpace(report)), &r) != nil || r.NumTotalTests == nil {
		return ""
	}
	skip := r.NumPendingTests + r.NumTodoTests
	// A file can fail with no failed test: it didn't load (a syntax error,
	// a missing import) or a hook outside the tests threw. It is counted on
	// its own.
	failedIn := func(i int) int {
		n := 0
		for _, a := range r.TestResults[i].AssertionResults {
			if a.Status == "failed" {
				n++
			}
		}
		return n
	}
	var broken int
	for i, f := range r.TestResults {
		if f.Status == "failed" && failedIn(i) == 0 {
			broken++
		}
	}
	d := writer{max: max}
	if r.NumFailedTests == 0 && broken == 0 {
		d.head(fmt.Sprintf("PASS: %d tests passed%s (vitest)", r.NumPassedTests, skipped(skip)))
		vitestSkips(&d, skip, r)
		return d.String()
	}
	h := fmt.Sprintf("FAIL: %d of %d tests failed%s", r.NumFailedTests, *r.NumTotalTests, skipped(skip))
	if broken > 0 {
		h += fmt.Sprintf(", %d test files failed outside their tests", broken)
	}
	d.head(h + " (vitest)")
	listed := 0
	for i, f := range r.TestResults {
		file := rel(f.Name)
		if failedIn(i) == 0 {
			if f.Status == "failed" {
				d.item(file+": "+firstLine(f.Message), stackLine(f.Message, f.Name)...)
			}
			continue
		}
		d.line(file)
		for _, a := range f.AssertionResults {
			if a.Status != "failed" {
				continue
			}
			msg := ""
			if len(a.FailureMessages) > 0 {
				msg = a.FailureMessages[0]
			}
			s := "  " + a.FullName + "  "
			if a.Location != nil && a.Location.Line > 0 {
				s += file + ":" + strconv.Itoa(a.Location.Line) + ":"
			} else if l := lineIn(msg, f.Name); l != "" {
				s += file + ":" + l + ":"
			}
			d.item(s + " " + firstLine(msg))
			listed++
		}
	}
	// The report from the box keeps only the first failures.
	if n := r.NumFailedTests - listed; n > 0 {
		d.dropped += n
	}
	vitestSkips(&d, skip, r)
	return d.String()
}

// vitestSkips names the skipped and todo tests when there are few (#317), as goSkips
// does. vitest gives no reason. A whole report has them in its results, and the box's
// cut-down one in skipped.
func vitestSkips(d *writer, n int, r vitestReport) {
	if n == 0 || n > skipNames {
		return
	}
	names := r.Skipped
	if names == nil {
		for _, f := range r.TestResults {
			for _, a := range f.AssertionResults {
				if a.Status == "pending" || a.Status == "skipped" || a.Status == "todo" {
					names = append(names, a.FullName)
				}
			}
		}
	}
	for _, name := range names {
		if !d.line("  skipped " + name) {
			return
		}
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(ansi.ReplaceAllString(s, ""))
	l, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(l)
}

// lineIn finds the line in file that a failure's stack names first.
func lineIn(msg, file string) string {
	if file == "" {
		return ""
	}
	m := regexp.MustCompile(regexp.QuoteMeta(file) + `:(\d+):\d+`).FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	return m[1]
}

// stackLine is the first stack line of a load failure that points into the
// repo, if any.
func stackLine(msg, file string) []string {
	for _, l := range strings.Split(msg, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "at ") && strings.Contains(l, "/work/") && !strings.Contains(l, "/node_modules/") {
			return []string{"    " + strings.ReplaceAll(l, workPrefix(file), "")}
		}
	}
	return nil
}

// workPrefix is /work/<repo>/ for a file in a box's checkout.
func workPrefix(file string) string {
	if r, ok := strings.CutPrefix(file, "/work/"); ok {
		if repo, _, ok := strings.Cut(r, "/"); ok {
			return "/work/" + repo + "/"
		}
	}
	return "\x00"
}
