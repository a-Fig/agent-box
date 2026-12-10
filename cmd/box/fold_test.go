package main

import (
	"strings"
	"testing"
)

func TestFold(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"a run with timestamps",
			"start\n07:39:04.554 peer: sync\n07:39:04.604 peer: sync\n07:39:12.604 peer: sync\nend\n",
			"start\n07:39:04.554 peer: sync\nbox: the line above repeated 2 more times, the last at 07:39:12.604\nend\n"},
		{"identical lines",
			"x\nx\nx\nx\n",
			"x\nbox: the line above repeated 3 more times\n"},
		{"two aren't folded", "a\na\nb\n", "a\na\nb\n"},
		{"blank lines aren't folded", "\n\n\n\n", "\n\n\n\n"},
		{"RFC 3339 and Go log stamps",
			"2026-11-29T07:39:04Z a\n2026-11-29T07:39:05.1+01:00 a\n2026/11/29 07:39:06 a\n",
			"2026-11-29T07:39:04Z a\nbox: the line above repeated 2 more times, the last at 2026/11/29 07:39:06\n"},
		{"a number isn't a timestamp", "12 a\n13 a\n14 a\n", "12 a\n13 a\n14 a\n"},
		{"a run at the end without a newline", "ok\nb\nb\nb", "ok\nb\nbox: the line above repeated 2 more times"},
		{"CRLF", "a\r\na\r\na\r\n", "a\r\nbox: the line above repeated 2 more times\n"},
		{"empty", "", ""},
		{"stamped and unstamped don't mix", "a\n07:39:04 a\na\n", "a\n07:39:04 a\na\n"},
		{"indentation after the stamp counts", "07:39:04 a\n07:39:05  a\n07:39:06 a\n", "07:39:04 a\n07:39:05  a\n07:39:06 a\n"},
	} {
		if got := fold(tc.in); got != tc.want {
			t.Errorf("%s: fold(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

// A result's tail is folded before the failing-digest cut, so the cut keeps more of the output;
// the failing test's own lines stay (#330).
func TestResultFoldsTail(t *testing.T) {
	log := "--- FAIL: TestX (0.1s)\n    x_test.go:9: boom\n" + strings.Repeat("07:39:04.554 daemon: retry\n", 500) + "FAIL\n"
	text := jobResult(JobResult{Job: "j", State: stateDone, Code: 1, Digest: "FAIL: 1 of 1 tests failed (go test)\n"}, nil, log, nil)["content"].([]map[string]any)[0]["text"].(string)
	for _, want := range []string{"x_test.go:9: boom", "box: the line above repeated 499 more times, the last at 07:39:04.554", "\nFAIL\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("result lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "output cut") {
		t.Errorf("the folded tail was cut as well:\n%s", text)
	}
}

// The 4 KiB cut after a failing digest never leaves a fold's count line under box's own note:
// the line it counts comes too (#330).
func TestShortTailKeepsTheFoldedLine(t *testing.T) {
	head := strings.Repeat("filler line\n", 300)
	// The cut lands 10 bytes before the daemon line's end, so the next line start is the count line.
	count := foldNote + "499 more times, the last at 07:39:09.000\n"
	rest := strings.Repeat("y", digestTail-10-len(count)-len("\nFAIL\n")) + "\nFAIL\n"
	got := shortTail(head + "07:39:04.554 daemon: retry\n" + count + rest)
	if i := strings.Index(got, foldNote); i < 0 || !strings.HasSuffix(got[:i], "daemon: retry\n") {
		t.Errorf("count line without its line above:\n%.300s", got)
	}
}

// A counted line over 1 KiB isn't brought back for its count: the count line goes, unless nothing
// follows it, when the counted line comes after all so the tail isn't left empty (#330).
func TestShortTailLongFoldedLine(t *testing.T) {
	long := strings.Repeat("z", 2<<10) + "\n"
	count := foldNote + "9 more times\n"
	// The cut lands inside the long line, just before its end.
	rest := strings.Repeat("y", digestTail-10-len(count)-len("\nFAIL\n")) + "\nFAIL\n"
	got := shortTail(strings.Repeat("f\n", 2000) + long + count + rest)
	if strings.Contains(got, foldNote) || !strings.HasSuffix(got, "\nFAIL\n") {
		t.Errorf("long counted line, more after: %.200s", got)
	}
	// With the count line last, the cut lands inside a counted line longer than the cut.
	longer := strings.Repeat("z", 5<<10) + "\n"
	for _, end := range []string{count, strings.TrimSuffix(count, "\n")} {
		got := shortTail(strings.Repeat("f\n", 4000) + longer + end)
		if i := strings.Index(got, foldNote); i < 0 || !strings.HasSuffix(got[:i], longer) {
			t.Errorf("count line last (%q): %.200s", end[len(end)-3:], got)
		}
	}
}
