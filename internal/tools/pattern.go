package tools

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type patternOptions struct {
	MatchLeadAndTailWhitespace bool `json:"match_lead_and_tail_whitespace,omitempty" jsonschema:"require literal whitespace at the beginning and end of the search pattern (default: ignore surrounding whitespace)"`
}

// Ignore padding around a pasted expression. A whitespace-only query still
// searches for that whitespace. In a regex, preserve an escaped final space.
func (o patternOptions) expression(s string, literal bool) string {
	if o.MatchLeadAndTailWhitespace {
		return s
	}
	left := strings.TrimLeftFunc(s, unicode.IsSpace)
	if left == "" {
		return s
	}
	if !literal && len(left) < len(s) && strings.ContainsAny(left[:1], "*+?{|") {
		left = s // the leading space is a regex operand, as in " +name" or " |name"
	}
	trimmed := strings.TrimRightFunc(left, unicode.IsSpace)
	if literal || len(trimmed) == len(left) {
		return trimmed
	}
	if strings.HasSuffix(trimmed, "|") {
		return left // keep the right-hand alternative in "name| "
	}
	if strings.HasSuffix(trimmed, `\`) {
		slashes := len(trimmed) - len(strings.TrimRight(trimmed, `\`))
		if slashes%2 != 0 {
			_, size := utf8.DecodeRuneInString(left[len(trimmed):])
			return left[:len(trimmed)+size]
		}
	}
	return trimmed
}

// Match the displayed line for anchors and the terminated line for regexes
// that consume its LF or CRLF. An unterminated line has no separator to match.
func matchesLine(re *regexp.Regexp, text string) bool {
	line := strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
	return re.MatchString(line) || len(line) != len(text) && re.MatchString(text)
}

// Keep regex backslashes readable while making control characters visible.
func displayPattern(s string) string {
	return `"` + strings.ReplaceAll(escape(s, false), `"`, `\"`) + `"`
}
