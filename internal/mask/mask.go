package mask

import (
	"math"
	"regexp"
	"strings"
)

// Masking keeps tokens out of the history, which outlives the boxes
// (docs/ui.md, "Secrets in the history"). It is a best effort over commands,
// reasons and log tails before they are written.
var (
	// secretWord is box's secret-name rule (cmd/box/box.go's secretName).
	secretWord = `(?i:[A-Za-z0-9_-]*(?:TOKEN|SECRET|KEY|PASSWORD|PASSWD|CREDENTIAL)[A-Za-z0-9_-]*)`
	// NAME=value, NAME: value (JSON's "name": "value" too), and a flag
	// --name value.
	secretPair = regexp.MustCompile(`(` + secretWord + `)("?\s*=\s*|"?:\s*)("[^"]*"|'[^']*'|[^\s"',;]+)`)
	secretFlag = regexp.MustCompile(`(--?` + secretWord + `)(\s+)("[^"]*"|'[^']*'|[^\s"'-][^\s"']*)`)
	// Credentials in a URL: scheme://user:pass@host.
	urlCreds = regexp.MustCompile(`([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
	// Long runs of token characters (a JWT's parts are runs of their own).
	longRun = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
)

const masked = "***"

// Mask hides what looks like a secret in s.
func Mask(s string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "://") {
		s = urlCreds.ReplaceAllString(s, "${1}"+masked+"@")
	}
	if strings.ContainsAny(s, "=:") {
		if loc := secretPair.FindAllStringSubmatchIndex(s, -1); len(loc) > 0 {
			var b strings.Builder
			b.Grow(len(s))
			last := 0
			changed := false
			for _, m := range loc {
				sep := s[m[4]:m[5]]
				val := s[m[6]:m[7]]
				if !strings.ContainsRune(sep, '=') && len(strings.Trim(val, `"'`)) < 8 {
					continue // "Key: run it" is prose; a value after a colon must look like one
				}
				b.WriteString(s[last:m[5]])
				b.WriteString(masked)
				last = m[1]
				changed = true
			}
			if changed {
				b.WriteString(s[last:])
				s = b.String()
			}
		}
	}
	if strings.ContainsRune(s, '-') {
		s = secretFlag.ReplaceAllString(s, "${1}${2}"+masked)
	}
	if len(s) < 32 {
		return s
	}
	return longRun.ReplaceAllStringFunc(s, func(m string) string {
		if looksRandom(m) {
			return masked
		}
		return m
	})
}

// looksRandom says whether a long run is a token rather than a path, a
// package name or a digest: it mixes upper case, lower case and digits, and
// its entropy is above hex's 4 bits a character.
func looksRandom(s string) bool {
	var n [256]int
	var hasUpper, hasLower, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		n[c]++
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	if !hasUpper || !hasLower || !hasDigit {
		return false
	}
	inv := 1.0 / float64(len(s))
	h := 0.0
	for _, c := range n {
		if c > 0 {
			p := float64(c) * inv
			h -= p * math.Log2(p)
		}
	}
	return h > 4
}
