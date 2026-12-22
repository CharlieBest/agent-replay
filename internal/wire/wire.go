// Package wire reads what a model did out of OpenAI and Anthropic responses, streamed or not.
package wire

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/CharlieBest/agent-replay/internal/tape"
)

// ToolCall has its arguments normalised, so key order and spacing do not matter.
type ToolCall struct {
	Name string `json:"name"`
	Args string `json:"args"`
}

func (t ToolCall) String() string { return t.Name + "(" + t.Args + ")" }

// Turn is what one model response amounted to.
type Turn struct {
	Status    int        `json:"status"`
	Model     string     `json:"model,omitempty"`
	Text      string     `json:"text,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	In        int        `json:"input_tokens"`
	Out       int        `json:"output_tokens"`
}

type usage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
}

type oaTool struct {
	Index    int `json:"index"`
	Function struct{ Name, Arguments string }
}

type oaMessage struct {
	Content   any      `json:"content"`
	ToolCalls []oaTool `json:"tool_calls"`
}

// event covers whole responses and stream events for both APIs.
type event struct {
	Type    string `json:"type"`
	Model   string `json:"model"`
	Usage   *usage `json:"usage"`
	Choices []struct {
		Index   int       `json:"index"`
		Message oaMessage `json:"message"`
		Delta   oaMessage `json:"delta"`
	} `json:"choices"`
	// Anthropic
	Content      []block `json:"content"`
	Index        int     `json:"index"`
	ContentBlock *block  `json:"content_block"`
	Message      *struct {
		Model string `json:"model"`
		Usage *usage `json:"usage"`
	} `json:"message"`
	Delta *struct {
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
}

type block struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type partial struct {
	name string
	args strings.Builder
}

func normalise(args string) string {
	if strings.TrimSpace(args) == "" {
		return "{}"
	}
	v, err := tape.Decode([]byte(args))
	if err != nil {
		return args // keep malformed arguments visible: they are a finding
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Parse never fails: anything unrecognised gives a Turn with only the status set.
func Parse(c tape.Call) Turn {
	t := Turn{Status: c.Status}
	tools := map[int]*partial{}
	tool := func(i int) *partial {
		if tools[i] == nil {
			tools[i] = &partial{}
		}
		return tools[i]
	}
	addUsage := func(u *usage) {
		if u == nil {
			return
		}
		// Stream usage is cumulative, so the largest value seen is the total.
		t.In = max(t.In, u.Prompt, u.Input)
		t.Out = max(t.Out, u.Completion, u.Output)
	}
	openAI := func(m oaMessage, streamed bool) {
		if s, ok := m.Content.(string); ok {
			t.Text += s
		}
		for i, tc := range m.ToolCalls {
			if streamed {
				i = tc.Index
			}
			p := tool(i)
			p.name += tc.Function.Name
			p.args.WriteString(tc.Function.Arguments)
		}
	}
	handle := func(raw string) {
		var e event
		if json.Unmarshal([]byte(raw), &e) != nil {
			return
		}
		if e.Model != "" {
			t.Model = e.Model
		}
		addUsage(e.Usage)
		for _, ch := range e.Choices {
			if ch.Index == 0 {
				openAI(ch.Message, false)
				openAI(ch.Delta, true)
			}
		}
		if e.Message != nil {
			t.Model = e.Message.Model
			addUsage(e.Message.Usage)
		}
		for i, b := range e.Content {
			switch b.Type {
			case "text":
				t.Text += b.Text
			case "tool_use":
				p := tool(i)
				p.name = b.Name
				p.args.Write(b.Input)
			}
		}
		if e.ContentBlock != nil {
			t.Text += e.ContentBlock.Text
			if e.ContentBlock.Type == "tool_use" {
				tool(e.Index).name = e.ContentBlock.Name
			}
		}
		if e.Delta != nil {
			t.Text += e.Delta.Text
			if e.Delta.PartialJSON != "" {
				tool(e.Index).args.WriteString(e.Delta.PartialJSON)
			}
		}
	}
	if len(c.Chunks) == 0 {
		handle(c.Body)
	} else {
		for _, line := range strings.Split(c.ResponseText(), "\n") {
			if data, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "data:"); ok {
				handle(strings.TrimSpace(data))
			}
		}
	}
	idx := make([]int, 0, len(tools))
	for i := range tools {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		t.ToolCalls = append(t.ToolCalls, ToolCall{tools[i].name, normalise(tools[i].args.String())})
	}
	return t
}
