package diff

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/CharlieBest/agent-replay/internal/tape"
)

func tool(name string) tape.Call {
	return tape.Call{Status: 200, Body: fmt.Sprintf(`{"choices":[{"message":{"tool_calls":[{"function":{"name":%q,"arguments":"{}"}}]}}]}`, name)}
}

func answer(s string) tape.Call {
	return tape.Call{Status: 200, Body: fmt.Sprintf(`{"choices":[{"message":{"content":%q}}]}`, s)}
}

func TestCompare(t *testing.T) {
	old := []tape.Call{tool("lookup"), tool("verify"), tool("book"), answer("Booked")}
	r := Compare(old, []tape.Call{tool("lookup"), {Status: 500}, tool("book"), tool("email"), answer("Done")})
	want := []Line{{" ", "lookup({})"}, {"-", "verify({})"}, {" ", "book({})"}, {"+", "email({})"}}
	if !reflect.DeepEqual(r.Tools, want) || !r.ToolsChanged || !r.AnswerChanged || r.New.Errors != 1 {
		t.Errorf("%+v", r)
	}
	if r := Compare(old, append(old[:3:3], answer("All booked"))); r.ToolsChanged || !r.AnswerChanged {
		t.Errorf("rewording is not a behaviour change: %+v", r)
	}
	if r := Compare(nil, nil); r.ToolsChanged || r.AnswerChanged {
		t.Errorf("%+v", r)
	}
}
