package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CharlieBest/agent-replay/internal/tape"
)

const key = "sk-abcdefghijklmnopqrstuvwxyz123456"

func matcher(t *testing.T, ignore, masks []string) *tape.Matcher {
	t.Helper()
	m, err := tape.NewMatcher(ignore, masks)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func post(t *testing.T, url, body string) (int, string, error) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// record sends bodies through a recording proxy and returns the reloaded tape.
func record(t *testing.T, upstream http.HandlerFunc, bodies ...string) ([]tape.Call, string) {
	t.Helper()
	up := httptest.NewServer(upstream)
	defer up.Close()
	path := filepath.Join(t.TempDir(), "t.jsonl")
	w := tape.NewWriter(path, nil)
	px := httptest.NewServer(New(Options{Mode: Record, Matcher: matcher(t, nil, nil), Writer: w, OpenAI: up.URL, Anthropic: up.URL}))
	defer px.Close()
	for _, b := range bodies {
		if _, _, err := post(t, px.URL+"/v1/chat/completions", b); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	calls, err := tape.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	return calls, string(raw)
}

func replay(t *testing.T, o Options) (*Proxy, string) {
	t.Helper()
	if o.Matcher == nil {
		o.Matcher = matcher(t, nil, nil)
	}
	p := New(o)
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	return p, s.URL + "/v1/chat/completions"
}

func TestRecordThenReplayOffline(t *testing.T) {
	var n atomic.Int32
	calls, raw := record(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("the API key must reach the real API")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"answer":%d}`, n.Add(1))
	}, `{"model":"m","messages":[{"content":"my key is `+key+`"}]}`, `{"model":"m","messages":[{"content":"b"}]}`)
	if strings.Contains(raw, key) {
		t.Fatal("secret written to the tape")
	}
	p, url := replay(t, Options{Calls: calls})
	// reordered fields, and a request containing the scrubbed secret, still match
	if _, b, _ := post(t, url, `{"messages":[{"content":"b"}],"model":"m"}`); b != `{"answer":2}` {
		t.Errorf("got %s", b)
	}
	if _, b, _ := post(t, url, `{"model":"m","messages":[{"content":"my key is `+key+`"}]}`); b != `{"answer":1}` {
		t.Errorf("got %s", b)
	}
	if s := p.Status(); s.Served != 2 || s.Unused != 0 || len(s.Misses) != 0 {
		t.Errorf("%+v", s)
	}
}

func TestIdenticalRequestsReplayInOrder(t *testing.T) {
	var n atomic.Int32
	calls, _ := record(t, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(429)
		}
		fmt.Fprint(w, n.Load())
	}, `{"q":1}`, `{"q":1}`)
	_, url := replay(t, Options{Calls: calls})
	for i, want := range []int{429, 200, 200} {
		if code, _, _ := post(t, url, `{"q":1}`); code != want {
			t.Errorf("request %d: got %d want %d", i+1, code, want)
		}
	}
}

func TestStreamIsByteIdentical(t *testing.T) {
	const sse = "event: a\r\ndata: {\"x\":\"é\"}\r\n\r\ndata: two\n\ndata: [DONE]\n\n"
	calls, _ := record(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}, `{"stream":true}`)
	if len(calls[0].Chunks) != 3 {
		t.Fatalf("want 3 events, got %d", len(calls[0].Chunks))
	}
	_, url := replay(t, Options{Calls: calls})
	if _, b, _ := post(t, url, `{"stream":true}`); b != sse {
		t.Errorf("got %q", b)
	}
}

func TestInterruptedAnswerIsNotRecorded(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: half\n\n")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer up.Close()
	p, url := replay(t, Options{Mode: Auto, OpenAI: up.URL, Writer: tape.NewWriter(filepath.Join(t.TempDir(), "x"), nil)})
	if _, _, err := post(t, url, `{}`); err == nil {
		t.Error("client should see the broken connection")
	}
	if p.Status().Recorded != 0 {
		t.Error("partial answer was recorded")
	}
}

func TestMissExplainsWhatChanged(t *testing.T) {
	calls := []tape.Call{
		{Seq: 1, Path: "/v1/chat/completions", Request: []byte(`{"model":"m","messages":[{"role":"system","content":"Be nice."}]}`), Status: 200},
		{Seq: 2, Path: "/v1/chat/completions", Request: []byte(`{"model":"zzz","messages":[{"role":"user","content":"other"}],"n":2}`), Status: 200},
	}
	p, url := replay(t, Options{Calls: calls})
	code, b, _ := post(t, url, `{"model":"m","messages":[{"role":"system","content":"Be rude."}]}`)
	if code != 400 || !strings.Contains(b, "replay_miss") {
		t.Errorf("got %d %s", code, b)
	}
	s := p.Status()
	if len(s.Misses) != 1 || s.Unused != 2 {
		t.Fatalf("%+v", s)
	}
	m := s.Misses[0]
	if m.Nearest != 1 || len(m.Changes) != 1 || m.Changes[0].Path != "messages[0].content" || m.Changes[0].Live != `"Be rude."` {
		t.Errorf("%+v", m)
	}
}

func TestAutoRecordsOnlyMisses(t *testing.T) {
	var n atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { n.Add(1) }))
	defer up.Close()
	calls := []tape.Call{{Seq: 7, Path: "/v1/chat/completions", Request: []byte(`{"q":1}`), Status: 200}}
	path := filepath.Join(t.TempDir(), "x.jsonl")
	w := tape.NewWriter(path, calls)
	_, url := replay(t, Options{Mode: Auto, Calls: calls, OpenAI: up.URL, Writer: w})
	_, _, _ = post(t, url, `{"q":1}`)
	_, _, _ = post(t, url, `{"q":2}`)
	_ = w.Close()
	got, _ := tape.Load(path)
	if n.Load() != 1 || len(got) != 2 || got[1].Seq != 8 {
		t.Errorf("upstream calls %d, tape %+v", n.Load(), got)
	}
}

func TestFaults(t *testing.T) {
	calls := []tape.Call{{Seq: 1, Path: "/v1/chat/completions", Request: []byte(`{}`), Status: 200, Body: "0123456789"}}
	f, err := ParseFaults([]string{"1=429", "3=cut", "4=slow:1ms"})
	if err != nil {
		t.Fatal(err)
	}
	p, url := replay(t, Options{Calls: calls, Faults: f})
	if code, _, _ := post(t, url, `{}`); code != 429 || p.Status().Unused != 1 {
		t.Errorf("fault should return 429 without using up the answer, got %d", code)
	}
	if _, b, _ := post(t, url, `{}`); b != "0123456789" {
		t.Errorf("retry got %q", b)
	}
	if _, b, err := post(t, url, `{}`); err == nil || b != "01234" {
		t.Errorf("cut: got %q, %v", b, err)
	}
	if code, _, _ := post(t, url, `{}`); code != 200 {
		t.Errorf("slow: got %d", code)
	}
	for _, bad := range []string{"x=429", "0=429", "1=200", "1=slow:x", "1"} {
		if _, err := ParseFaults([]string{bad}); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestRoutesByProvider(t *testing.T) {
	p := New(Options{Matcher: matcher(t, nil, nil), OpenAI: "https://oa.test", Anthropic: "https://an.test/base/"})
	for path, want := range map[string]string{
		"/v1/chat/completions": "https://oa.test/v1/chat/completions",
		"/v1/messages":         "https://an.test/base/v1/messages",
	} {
		got, err := p.target(httptest.NewRequest("POST", path, nil))
		if err != nil || got != want {
			t.Errorf("%s → %s %v", path, got, err)
		}
	}
}
