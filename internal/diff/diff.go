// Package diff compares what an agent did in two recorded runs.
package diff

import (
	"fmt"
	"io"

	"github.com/CharlieBest/agent-replay/internal/tape"
	"github.com/CharlieBest/agent-replay/internal/wire"
)

// Line is one tool call: ' ' in both runs, '-' only in the old, '+' only in the new.
type Line struct {
	Op   string `json:"op"`
	Call string `json:"call"`
}

type Totals struct {
	Calls  int `json:"model_calls"`
	Errors int `json:"errors"`
	In     int `json:"input_tokens"`
	Out    int `json:"output_tokens"`
}

type Report struct {
	ToolsChanged  bool   `json:"tools_changed"`
	AnswerChanged bool   `json:"answer_changed"`
	Tools         []Line `json:"tools"`
	OldAnswer     string `json:"old_answer"`
	NewAnswer     string `json:"new_answer"`
	Old           Totals `json:"old"`
	New           Totals `json:"new"`
}

func summarise(calls []tape.Call) (steps []string, answer string, t Totals) {
	for _, c := range calls {
		turn := wire.Parse(c)
		t.Calls++
		t.In += turn.In
		t.Out += turn.Out
		if turn.Status >= 400 {
			t.Errors++
			continue
		}
		for _, tc := range turn.ToolCalls {
			steps = append(steps, tc.String())
		}
		if turn.Text != "" && len(turn.ToolCalls) == 0 {
			answer = turn.Text
		}
	}
	return steps, answer, t
}

// lcs aligns two sequences on their longest common subsequence.
func lcs(a, b []string) []Line {
	n, m := len(a), len(b)
	l := make([][]int, n+1)
	for i := range l {
		l[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				l[i][j] = l[i+1][j+1] + 1
			} else {
				l[i][j] = max(l[i+1][j], l[i][j+1])
			}
		}
	}
	var out []Line
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			out = append(out, Line{" ", a[i]})
			i, j = i+1, j+1
		case j == m || (i < n && l[i+1][j] >= l[i][j+1]):
			out = append(out, Line{"-", a[i]})
			i++
		default:
			out = append(out, Line{"+", b[j]})
			j++
		}
	}
	return out
}

func Compare(old, new []tape.Call) Report {
	a, ansA, ta := summarise(old)
	b, ansB, tb := summarise(new)
	r := Report{Tools: lcs(a, b), OldAnswer: ansA, NewAnswer: ansB, Old: ta, New: tb, AnswerChanged: ansA != ansB}
	for _, l := range r.Tools {
		r.ToolsChanged = r.ToolsChanged || l.Op != " "
	}
	return r
}

func (r Report) Print(w io.Writer) {
	fmt.Fprintln(w, "TOOL CALLS")
	if len(r.Tools) == 0 {
		fmt.Fprintln(w, "    (none)")
	}
	for _, l := range r.Tools {
		fmt.Fprintf(w, "  %s %s\n", l.Op, l.Call)
	}
	fmt.Fprintln(w, "\nFINAL ANSWER")
	if r.AnswerChanged {
		fmt.Fprintf(w, "  - %s\n  + %s\n", r.OldAnswer, r.NewAnswer)
	} else {
		fmt.Fprintln(w, "    unchanged")
	}
	fmt.Fprintf(w, "\nmodel calls %d → %d   errors %d → %d   tokens in %d → %d   out %d → %d\n",
		r.Old.Calls, r.New.Calls, r.Old.Errors, r.New.Errors, r.Old.In, r.New.In, r.Old.Out, r.New.Out)
}
