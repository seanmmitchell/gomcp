package tools

import (
	"context"
	"encoding/json"
	"testing"
)

func TestPatternWhitespaceWireValues(t *testing.T) {
	for _, arg := range []string{`{}`, `{"match_lead_and_tail_whitespace":"auto"}`, `{"match_lead_and_tail_whitespace":true}`, `{"match_lead_and_tail_whitespace":false}`} {
		var in searchIn
		if err := json.Unmarshal([]byte(arg), &in); err != nil {
			t.Fatal(err)
		}
		// Native background searches re-encode these arguments before dispatch.
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var forwarded searchIn
		if err := json.Unmarshal(data, &forwarded); err != nil || in.patternOptions != forwarded.patternOptions {
			t.Errorf("forwarding %s as %s: %+v, %v", arg, data, forwarded.patternOptions, err)
		}
		if arg == `{"match_lead_and_tail_whitespace":false}` && forwarded.MatchLeadAndTailWhitespace != whitespaceTrimmed {
			t.Error("lost explicit false during forwarding")
		}
	}
	for _, invalid := range []string{`"false"`, `"always"`, `null`, `1`} {
		var in searchIn
		if err := json.Unmarshal([]byte(`{"match_lead_and_tail_whitespace":`+invalid+`}`), &in); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestPatternWhitespaceSchema(t *testing.T) {
	for _, mode := range []string{"stateless", "stateful"} {
		cs := connect(t, Config{Mode: mode})
		list, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, tool := range list.Tools {
			switch tool.Name {
			case "wait_for", "job_output", "job_input", "search_text", "journal":
			default:
				continue
			}
			count++
			raw, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			var schema struct {
				Properties map[string]struct {
					Default string
					Enum    []any
				}
			}
			if err := json.Unmarshal(raw, &schema); err != nil {
				t.Fatal(err)
			}
			p := schema.Properties["match_lead_and_tail_whitespace"]
			if p.Default != "auto" || len(p.Enum) != 3 || p.Enum[0] != "auto" || p.Enum[1] != true || p.Enum[2] != false {
				t.Errorf("%s %s whitespace schema: %+v", mode, tool.Name, p)
			}
		}
		if count != 5 {
			t.Errorf("%s listed %d text search tools", mode, count)
		}
	}
}
