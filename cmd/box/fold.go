package main

import (
	"fmt"
	"regexp"
	"strings"
)

// foldRun is the shortest run of repeated lines that fold folds: shorter ones stay as they were,
// so ordinary output reads as printed.
const foldRun = 3

// leadingStamp matches a time or date-and-time token at the start of a log line, with the one
// space after it: 07:39:04.554, 2026-11-29T07:39:04Z, 2026/11/29 07:39:06 (Go's log).
var leadingStamp = regexp.MustCompile(`^(\d{4}[-/]\d{2}[-/]\d{2}[T ])?\d{2}:\d{2}:\d{2}([.,]\d+)?(Z|[+-]\d{2}:?\d{2})?\s`)

// foldNote starts the line fold writes after a folded run's first line. It starts with "box:", as
// box's other notes in a result do, so it doesn't read as the program's output.
const foldNote = "box: the line above repeated "

// fold shortens runs of foldRun or more consecutive lines that are the same apart from a leading
// timestamp (all of them stamped, or none) to their first line and one line saying how many more
// there were, and when the last was. A job's tail was once mostly one daemon line printed 80
// times, which cost the agent 8-10k tokens for nothing (#330). Only the result the agent reads is
// folded; the log on the box, and box_job's pages of it, are not. Blank lines are never folded.
// The first line of a run stays whole, so no line a digest points at disappears.
func fold(log string) string {
	if log == "" {
		return log
	}
	lines := strings.SplitAfter(log, "\n")
	var b strings.Builder
	for i := 0; i < len(lines); {
		key, _ := foldKey(lines[i])
		j := i + 1
		for key != "" && j < len(lines) {
			if k, _ := foldKey(lines[j]); k != key {
				break
			}
			j++
		}
		if j-i < foldRun {
			for ; i < j; i++ {
				b.WriteString(lines[i])
			}
			continue
		}
		b.WriteString(lines[i])
		if !strings.HasSuffix(lines[i], "\n") {
			b.WriteByte('\n')
		}
		more := fmt.Sprintf("%s%d more times", foldNote, j-i-1)
		if _, stamp := foldKey(lines[j-1]); stamp != "" {
			more += ", the last at " + stamp
		}
		b.WriteString(more)
		if strings.HasSuffix(lines[j-1], "\n") {
			b.WriteByte('\n')
		}
		i = j
	}
	return b.String()
}

// foldKey is line without its leading timestamp and line ending, marked by whether it had one,
// and the timestamp; "" for a blank line, which is never folded.
func foldKey(line string) (key, stamp string) {
	body := strings.TrimRight(line, "\r\n")
	mark := "-"
	if loc := leadingStamp.FindStringIndex(body); loc != nil {
		stamp, body, mark = strings.TrimSpace(body[:loc[1]]), body[loc[1]:], "@"
	}
	if strings.TrimSpace(body) == "" {
		return "", ""
	}
	return mark + body, stamp
}
