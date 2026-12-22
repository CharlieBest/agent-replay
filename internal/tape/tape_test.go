package tape

import "testing"

func TestMatching(t *testing.T) {
	m, err := NewMatcher([]string{"seed"}, []string{`table \d+`})
	if err != nil {
		t.Fatal(err)
	}
	same := [][2]string{
		{`{"a":1,"b":[1,2]}`, `{ "b": [1, 2], "a": 1 }`},
		{`{"t":"now 2026-12-22T19:11:00Z"}`, `{"t":"now 2027-01-03 08:00:01.5+00:00"}`},
		{`{"id":"3f2b1c4d-0000-4000-8000-000000000001"}`, `{"id":"3f2b1c4d-0000-4000-8000-000000000002"}`},
		{`{"tool_call_id":"call_abc123"}`, `{"tool_call_id":"call_zzz999"}`},
		{`{"q":1,"user":"x","metadata":{"a":1},"seed":1}`, `{"q":1,"user":"y","seed":2}`},
		{`{"q":"book table 4"}`, `{"q":"book table 12"}`},
	}
	different := [][2]string{
		{`{"q":"book 2026-12-24"}`, `{"q":"book 2026-12-25"}`}, // a date alone is meaning, not noise
		{`{"b":[1,2]}`, `{"b":[2,1]}`},
		{`{"id":9007199254740993}`, `{"id":9007199254740992}`}, // would collide as float64
		{`{"m":{"user":"x"}}`, `{"m":{"user":"y"}}`},           // only top-level fields are ignored
	}
	for _, p := range same {
		if m.Key("/", []byte(p[0])) != m.Key("/", []byte(p[1])) {
			t.Errorf("should match: %v", p)
		}
	}
	for _, p := range different {
		if m.Key("/", []byte(p[0])) == m.Key("/", []byte(p[1])) {
			t.Errorf("should not match: %v", p)
		}
	}
	if m.Key("/a", []byte(`{}`)) == m.Key("/b", []byte(`{}`)) {
		t.Error("path must be part of the key")
	}
	if _, err := NewMatcher(nil, []string{"("}); err == nil {
		t.Error("bad regex accepted")
	}
}
