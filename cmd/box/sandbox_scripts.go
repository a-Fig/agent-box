package main

import (
	"encoding/base64"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The scripts sandboxHost runs in a job's sandbox. Its files are in <root>/.agent-box: the bundle and
// run.sh go in, and pid, started, log, report, ended and exit come out. Each of those but the log
// appears whole or not at all, and exit comes last.

func (h *sandboxHost) control(name string) string { return path.Join(h.root, ".agent-box", name) }

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// runScript checks the job out, runs it under its time limit, and writes down how it ended.
func (h *sandboxHost) runScript(spec *cloudJobSpec) string {
	cmd := spec.Cmd
	if len(cmd) == 1 {
		cmd = []string{"bash", "-lc", "set -o pipefail; " + cmd[0]}
	}
	argv := []string{"env"}
	keys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		argv = append(argv, k+"="+spec.Env[k])
	}
	argv = append(argv, cmd...)
	for i, a := range argv {
		argv[i] = shellQuote(a)
	}
	return strings.NewReplacer(
		"@DIR@", shellQuote(h.control("")),
		"@REPO@", shellQuote(path.Join(h.root, spec.Repo)),
		"@REF@", shellQuote("refs/agent-box/"+spec.Ref),
		"@TIMEOUT@", strconv.Itoa(spec.TimeoutSec),
		"@REPORT@", shellQuote(spec.ReportCmd),
		"@MAXREPORT@", strconv.Itoa(sandboxMaxReport),
		"@CMD@", strings.Join(argv, " "),
	).Replace(`cd @DIR@ || exit 1
put() { printf '%s\n' "$2" >"$1.tmp" && mv "$1.tmp" "$1"; }
finish() { put ended "$(date +%s)"; put exit "$1"; exit; }
export HOME="${HOME:-/root}"
repo=@REPO@
: >log
put started "$(date +%s)"
put pid $$
if ! { git init -q "$repo" && git -C "$repo" fetch -q "$PWD/repo.bundle" @REF@ &&
  git -C "$repo" checkout -q -f FETCH_HEAD; } >unpack 2>&1; then
  { printf '[box] failed to unpack bundle: '; cat unpack; } >>log
  finish 1
fi
rm -f repo.bundle
SECONDS=0
(cd "$repo" && exec timeout -k 5 @TIMEOUT@ @CMD@) >>log 2>&1 </dev/null
code=$?
if { [ $code = 124 ] || [ $code = 137 ]; } && [ $SECONDS -ge @TIMEOUT@ ]; then
  printf '\n[box] timed out after @TIMEOUT@s\n' >>log
  code=124
fi
report=@REPORT@
if [ -n "$report" ]; then
  (cd "$repo" && timeout -k 2 10 bash -c "$report") 2>/dev/null </dev/null | head -c @MAXREPORT@ >report
fi
finish $code
`)
}

// launchScript starts run.sh so that it outlives the command that starts it.
func (h *sandboxHost) launchScript() string {
	return "cd " + shellQuote(h.control("")) + ` || exit 1
setsid nohup bash run.sh >/dev/null 2>&1 </dev/null &
for _ in $(seq 100); do [ -s pid ] && exit 0; sleep 0.1; done
exit 1
`
}

// statusScript prints how the job is, once it has ended, its log is longer than last, or wait
// seconds passed. It looks for the process before the exit file, so a job that ends in between
// isn't taken for one that died. Without a pid file nothing has launched the job yet.
func (h *sandboxHost) statusScript(wait int, last int64) string {
	return "cd " + shellQuote(h.control("")) + " || exit 1\n" + fmt.Sprintf("wait=%d last=%d tail=%d\n", wait, last, sandboxTail) + `SECONDS=0
while :; do
  started=0 alive=0
  [ -s pid ] && started=1
  grep -q '^State:[[:space:]]*[^ZX]' "/proc/$(cat pid)/status" 2>/dev/null && alive=1
  code=$(cat exit 2>/dev/null)
  size=$(stat -c %s log 2>/dev/null || echo 0)
  if [ -n "$code" ] || [ $started$alive = 10 ] || [ "$size" -gt "$last" ] || [ $SECONDS -ge $wait ]; then break; fi
  sleep 1
done
echo "started=$started"
echo "alive=$alive"
echo "exit=$code"
echo "size=$size"
echo "ended=$(cat ended 2>/dev/null)"
echo "tail=$(tail -c $tail log 2>/dev/null | base64 -w0)"
[ -n "$code" ] && [ -f report ] && echo "report=$(base64 -w0 report)"
exit 0
`
}

// sandboxSeen is what statusScript printed.
type sandboxSeen struct {
	// unstarted: nothing has launched the job yet.
	unstarted bool

	alive  bool
	exit   *int
	size   int64
	ended  *time.Time
	tail   string
	report []byte
}

func parseSandboxSeen(out []byte) (sandboxSeen, bool) {
	var s sandboxSeen
	sized := false
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		n, err := strconv.ParseInt(v, 10, 64)
		switch k {
		case "started":
			s.unstarted = v == "0"
		case "alive":
			s.alive = v == "1"
		case "exit":
			if err == nil {
				code := int(n)
				s.exit = &code
			}
		case "size":
			s.size, sized = n, err == nil
		case "ended":
			if err == nil {
				t := time.Unix(n, 0).UTC()
				s.ended = &t
			}
		case "tail":
			b, _ := base64.StdEncoding.DecodeString(v)
			s.tail = tailText(b, true)
		case "report":
			s.report, _ = base64.StdEncoding.DecodeString(v)
		}
	}
	return s, sized
}

// logScript prints the log's size, then up to limit bytes of it from offset, in base64.
func (h *sandboxHost) logScript(offset, limit int64) string {
	return fmt.Sprintf("cd %s || exit 1\n[ -f log ] || { echo 0; exit 0; }\nstat -c %%s log\ntail -c +%d log | head -c %d | base64 -w0\n", shellQuote(h.control("")), offset+1, limit)
}

// pullScript packs target into tmp under its base name, with every name of a hard-linked file
// whole, since box drops links as it unpacks. Exit 3 says it isn't there. tar's exit 1, a file that
// changed or went as it was read, still counts, as in jobrun.SaveScript.
func pullScript(target, tmp string) string {
	return fmt.Sprintf("t=%s\n[ -e \"$t\" ] || exit 3\ntar --hard-dereference -C \"$(dirname \"$t\")\" -cf %s -- \"$(basename \"$t\")\" 2>&1 || [ $? = 1 ]\n", shellQuote(target), shellQuote(tmp))
}
