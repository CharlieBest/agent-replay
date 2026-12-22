package wire

import (
	"reflect"
	"strings"
	"testing"

	"github.com/CharlieBest/agent-replay/internal/tape"
)

func stream(events ...string) tape.Call {
	c := tape.Call{Status: 200}
	for _, e := range events {
		c.Chunks = append(c.Chunks, tape.Chunk{Data: "data: " + e + "\n\n"})
	}
	return c
}

func TestSameTurnFromEveryFormat(t *testing.T) {
	want := Turn{Status: 200, Model: "m", Text: "Let me check.", In: 10, Out: 5,
		ToolCalls: []ToolCall{{"find", `{"a":1,"b":"x"}`}, {"stop", "{}"}}}
	cases := map[string]tape.Call{
		"openai": {Status: 200, Body: `{"model":"m","choices":[{"index":0,"message":{"content":"Let me check.","tool_calls":[
			{"function":{"name":"find","arguments":"{\"b\": \"x\", \"a\": 1}"}},{"function":{"name":"stop","arguments":""}}]}}],
			"usage":{"prompt_tokens":10,"completion_tokens":5}}`},
		"openai stream": stream(
			`{"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Let me "}}]}`,
			`{"model":"m","choices":[{"index":0,"delta":{"content":"check."}}]}`,
			`{"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"find","arguments":""}}]}}]}`,
			`{"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"b\":\"x\","}}]}}]}`,
			`{"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a\":1}"}}]}}]}`,
			`{"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":"stop","arguments":"{}"}}]}}]}`,
			`{"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, `[DONE]`),
		"anthropic": {Status: 200, Body: `{"type":"message","model":"m","content":[{"type":"text","text":"Let me check."},
			{"type":"tool_use","id":"toolu_1","name":"find","input":{"b":"x","a":1}},{"type":"tool_use","name":"stop","input":{}}],
			"usage":{"input_tokens":10,"output_tokens":5}}`},
		"anthropic stream": stream(
			`{"type":"message_start","message":{"model":"m","usage":{"input_tokens":10,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Let me check."}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"find","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"b\":\"x\","}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"a\":1}"}}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"stop","input":{}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`),
	}
	for name, c := range cases {
		if got := Parse(c); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

func TestOddInput(t *testing.T) {
	if got := Parse(tape.Call{Status: 502, Body: "<html>"}); got.Status != 502 || got.Text != "" {
		t.Errorf("%+v", got)
	}
	bad := Parse(tape.Call{Status: 200, Body: `{"choices":[{"message":{"content":null,"tool_calls":[{"function":{"name":"f","arguments":"{oops"}}]}}]}`})
	if len(bad.ToolCalls) != 1 || !strings.Contains(bad.ToolCalls[0].Args, "{oops") {
		t.Errorf("malformed arguments should stay visible: %+v", bad)
	}
}
