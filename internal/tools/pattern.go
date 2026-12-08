package tools

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type patternOptions struct {
	MatchLeadAndTailWhitespace whitespaceMode `json:"match_lead_and_tail_whitespace,omitempty" jsonschema:"auto (default) matches with or without surrounding pattern whitespace, true requires it, false ignores it"`
}

// The wire format accepts JSON booleans and the string "auto". Keep false
// distinct from the zero value when forwarding arguments to a native job.
type whitespaceMode string

const (
	whitespaceAuto    whitespaceMode = ""
	whitespaceExact   whitespaceMode = "true"
	whitespaceTrimmed whitespaceMode = "false"
)

func (m *whitespaceMode) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true", "false":
		*m = whitespaceMode(data)
	default:
		var name string
		if json.Unmarshal(data, &name) != nil || name != "auto" {
			return errors.New(`match_lead_and_tail_whitespace must be "auto", true, or false`)
		}
		*m = whitespaceAuto
	}
	return nil
}

func (m whitespaceMode) MarshalJSON() ([]byte, error) {
	if m == whitespaceAuto {
		return []byte(`"auto"`), nil
	}
	return []byte(m), nil
}

// These searches test whether a pattern occurs anywhere in the input.
// Removing literal edge padding therefore admits both the padded and the
// unpadded occurrence. No alternation is needed for auto in that case.
func (o patternOptions) expression(s string, literal bool) string {
	if o.MatchLeadAndTailWhitespace == whitespaceExact {
		return s
	}
	return trimExpression(s, literal)
}

// Ignore padding around a pasted expression. A whitespace-only query still
// searches for that whitespace. In a regex, preserve an escaped final space.
func trimExpression(s string, literal bool) string {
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
