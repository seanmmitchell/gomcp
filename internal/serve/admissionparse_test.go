package serve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	wirejson "github.com/segmentio/encoding/json"
)

// Compare admission with decoding the same batch one message at a time using
// the SDK. A bad envelope rejects the entire batch, even after a valid call.
func TestAdmissionParserMatchesSDK(t *testing.T) {
	first := sessionTestCall(1, "first")
	call := sessionTestCall(2, "second")
	for _, tc := range []struct{ name, message string }{
		{"ordinary call", call},
		{"numeric tool name", strings.Replace(call, `"name":"echo"`, `"name":42`, 1)},
		{"numeric metadata", strings.Replace(call, `"name":"echo"`, `"name":"echo","_meta":42`, 1)},
		{"uppercase name ignored", strings.Replace(call, `"name":"echo"`, `"name":"echo","NAME":42`, 1)},
		{"uppercase metadata ignored", strings.Replace(call, `"name":"echo"`, `"name":"echo","_META":42`, 1)},
		{"escaped argument key", strings.Replace(call, `"arguments"`, `"argum\u0065nts"`, 1)},
		{"uppercase argument key", strings.Replace(call, `"arguments"`, `"ARGUMENTS"`, 1)},
		{"uppercase session", strings.Replace(call, `"session"`, `"SESSION"`, 1)},
		{"uppercase envelope", strings.Replace(call, `"method"`, `"METHOD"`, 1)},
		{"duplicate method", strings.Replace(call, `"method":`, `"method":123,"method":`, 1)},
		{"notification", strings.Replace(call, `"id":2,`, "", 1)},
		{"null id", strings.Replace(call, `"id":2`, `"id":null`, 1)},
		{"large id", strings.Replace(call, `"id":2`, `"id":9007199254740993`, 1)},
		{"fractional id", strings.Replace(call, `"id":2`, `"id":1.5`, 1)},
		{"invalid id", strings.Replace(call, `"id":2`, `"id":{}`, 1)},
		{"invalid version", strings.Replace(call, `"2.0"`, `"1.0"`, 1)},
		{"invalid error", strings.Replace(call, `"id":2,`, `"id":2,"error":true,`, 1)},
		{"response", `{"jsonrpc":"2.0","id":1,"result":{}}`},
		{"deep params", strings.Replace(call, `"session":"second"`, `"session":"second","nested":`+strings.Repeat("[", 1001)+"0"+strings.Repeat("]", 1001), 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := map[string]int{"first": 1}
			msg, err := jsonrpc.DecodeMessage([]byte(tc.message))
			if err != nil {
				want = nil
			} else if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() && req.Method == "tools/call" {
				// Decode the SDK parameter type with the SDK's field matching.
				dec := wirejson.NewDecoder(bytes.NewReader(req.Params))
				dec.DontMatchCaseInsensitiveStructFields()
				var params mcp.CallToolParamsRaw
				var args struct {
					Session string `json:"session"`
				}
				if dec.Decode(&params) == nil && json.Unmarshal(params.Arguments, &args) == nil && args.Session != "" {
					want[args.Session]++
				}
			}
			batch := []byte(fmt.Sprintf("[%s,%s]", first, tc.message))
			if got := requestSessionCalls(batch, "2025-03-26"); !maps.Equal(got, want) {
				t.Errorf("admission counts = %v, SDK counts = %v", got, want)
			}
		})
	}
}
