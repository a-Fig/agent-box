package dash

// A kind says what a run was for. The table is docs/ui.md's, in one place;
// the first row with a pattern in the command wins, so `go vet ./... && go
// test ./...` is a go-test.
const (
	KindGoTest  = "go-test"
	KindGoBuild = "go-build"
	KindJSTest  = "js-test"
	KindPyTest  = "py-test"
	KindGradle  = "gradle"
	KindBuild   = "build"
	KindGPU     = "gpu"
	KindOther   = "other"
)

// Kinds lists every kind, for filters and legends, in the table's order.
var Kinds = []string{KindGoTest, KindGoBuild, KindJSTest, KindPyTest, KindGradle, KindBuild, KindGPU, KindOther}

type kindRule struct {
	kind     string
	patterns []string
}

var kindTable = []kindRule{
	{KindGoTest, []string{"go test"}},
	{KindGoBuild, []string{"go build", "go vet"}},
	{KindJSTest, []string{"vitest", "jest", "npm test", "npm run test"}},
	{KindPyTest, []string{"pytest", "uv run pytest"}},
	{KindGradle, []string{"gradle", "./gradlew"}},
	{KindBuild, []string{"make", "cargo build", "npm run build"}},
}

var kindByPriority = [...]string{
	KindGoTest,
	KindGoBuild,
	KindJSTest,
	KindPyTest,
	KindGradle,
	KindBuild,
}

func isKindSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

func isKindBoundary(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\f', '\r', ';', '&', '|', '(', ')', '"', '\'', '`':
		return true
	}
	return false
}

// Classify returns the kind of a command. A run on a GPU box is a gpu
// whatever it runs; a command that matches no pattern is other.
func Classify(command string, gpu bool) string {
	if gpu {
		return KindGPU
	}
	const noMatch = len(kindByPriority)
	best := noMatch

	var p2, p1 string
	var ws2, ws1 bool
	n := len(command)
	i := 0

	// Skip any leading boundary characters before the first token.
	for i < n && isKindBoundary(command[i]) {
		i++
	}
	for i < n {
		start := i
		for i < n && !isKindBoundary(command[i]) {
			i++
		}
		tok := command[start:i]

		// Multi-word patterns: spaces match one or more RE2 \s characters.
		if ws1 {
			switch p1 {
			case "go":
				switch tok {
				case "test":
					return KindGoTest
				case "build", "vet":
					if 1 < best {
						best = 1
					}
				}
			case "npm":
				if tok == "test" && 2 < best {
					best = 2
				}
			case "cargo":
				if tok == "build" && 5 < best {
					best = 5
				}
			case "run":
				if ws2 && p2 == "npm" {
					switch tok {
					case "test":
						if 2 < best {
							best = 2
						}
					case "build":
						if 5 < best {
							best = 5
						}
					}
				}
			}
		}

		// Single-word patterns.
		if best > 2 {
			switch tok {
			case "vitest", "jest":
				best = 2
			case "pytest":
				if 3 < best {
					best = 3
				}
			case "gradle", "./gradlew":
				if 4 < best {
					best = 4
				}
			case "make":
				if 5 < best {
					best = 5
				}
			}
		}

		// Scan boundary gap until the next token; record whether it is pure \s+.
		gapStart := i
		onlySpace := true
		for i < n && isKindBoundary(command[i]) {
			if !isKindSpace(command[i]) {
				onlySpace = false
			}
			i++
		}
		p2, ws2 = p1, ws1
		p1, ws1 = tok, i > gapStart && onlySpace
	}

	if best < noMatch {
		return kindByPriority[best]
	}
	return KindOther
}
