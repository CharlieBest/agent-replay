// Package tape stores recorded LLM calls and matches new requests against them.
package tape

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Chunk is one server-sent event, and how long after the previous one it arrived.
type Chunk struct {
	MS   int64  `json:"ms"`
	Data string `json:"data"`
}

// Call is one request and its response. Exactly one of Body or Chunks is used.
type Call struct {
	Seq         int             `json:"seq"`
	Path        string          `json:"path"`
	Request     json.RawMessage `json:"request"`
	Status      int             `json:"status"`
	ContentType string          `json:"content_type,omitempty"`
	Body        string          `json:"body,omitempty"`
	Chunks      []Chunk         `json:"chunks,omitempty"`
}

// ResponseText is the full response body, streamed or not.
func (c Call) ResponseText() string {
	if len(c.Chunks) == 0 {
		return c.Body
	}
	var b strings.Builder
	for _, ch := range c.Chunks {
		b.WriteString(ch.Data)
	}
	return b.String()
}

var secrets = regexp.MustCompile(`\b(sk-[A-Za-z0-9_\-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|xox[abprs]-[A-Za-z0-9\-]{10,}|AIza[0-9A-Za-z_\-]{35})|(?i:bearer)\s+[A-Za-z0-9._\-]{20,}`)

// Scrub removes credentials. Tapes get committed to git, so this runs on everything stored.
func Scrub(s string) string { return secrets.ReplaceAllString(s, "[REDACTED]") }

// Values that differ on every run without meaning anything.
var defaultMasks = []*regexp.Regexp{
	regexp.MustCompile(`\b\d{4}-\d\d-\d\d[T ]\d\d:\d\d(:\d\d(\.\d+)?)?(Z|[+-]\d\d:?\d\d)?`),
	regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`),
	regexp.MustCompile(`\b(call|toolu)_[A-Za-z0-9_\-]{6,}`),
}

// Matcher decides when two requests count as the same.
type Matcher struct {
	Ignore map[string]bool // top-level JSON fields to drop
	Masks  []*regexp.Regexp
}

// NewMatcher adds user masks and ignored fields to the defaults.
func NewMatcher(ignore, masks []string) (*Matcher, error) {
	m := &Matcher{Ignore: map[string]bool{"user": true, "metadata": true}, Masks: defaultMasks[:len(defaultMasks):len(defaultMasks)]}
	for _, f := range ignore {
		m.Ignore[f] = true
	}
	for _, s := range masks {
		re, err := regexp.Compile(s)
		if err != nil {
			return nil, fmt.Errorf("bad mask %q: %w", s, err)
		}
		m.Masks = append(m.Masks, re)
	}
	return m, nil
}

// Decode parses JSON without turning large integers into floats.
func Decode(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON")
	}
	return v, nil
}

func (m *Matcher) mask(v any) any {
	switch x := v.(type) {
	case string:
		x = Scrub(x)
		for _, re := range m.Masks {
			x = re.ReplaceAllString(x, "<*>")
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = m.mask(x[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = m.mask(e)
		}
		return out
	}
	return v
}

// Canonical is the request with noise removed. Go sorts map keys, so field order never matters.
func (m *Matcher) Canonical(raw []byte) any {
	v, err := Decode(raw)
	if err != nil {
		return m.mask(string(raw))
	}
	v = m.mask(v)
	if obj, ok := v.(map[string]any); ok {
		for f := range m.Ignore {
			delete(obj, f)
		}
	}
	return v
}

// Key identifies a request.
func (m *Matcher) Key(path string, raw []byte) string {
	b, _ := json.Marshal(m.Canonical(raw))
	h := sha256.Sum256(append([]byte(path+"\n"), b...))
	return hex.EncodeToString(h[:8])
}

// Flatten turns nested JSON into path → value, for readable diffs.
func Flatten(v any) map[string]string {
	out := map[string]string{}
	var walk func(string, any)
	walk = func(p string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				walk(strings.TrimPrefix(p+"."+k, "."), e)
			}
		case []any:
			for i, e := range x {
				walk(fmt.Sprintf("%s[%d]", p, i), e)
			}
		default:
			b, _ := json.Marshal(x)
			out[p] = string(b)
		}
	}
	walk("", v)
	return out
}

// Change is one field that differs between a recorded and a live request.
type Change struct{ Path, Recorded, Live string }

// Changes lists the differing fields in a stable order. A missing side is empty.
func Changes(recorded, live any) []Change {
	a, b := Flatten(recorded), Flatten(live)
	var out []Change
	for k, v := range a {
		if b[k] != v {
			out = append(out, Change{k, v, b[k]})
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			out = append(out, Change{k, "", v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Load reads a tape and returns calls in the order the requests were made.
func Load(path string) ([]Call, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var calls []Call
	r := bufio.NewReader(f)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var c Call
			if e := json.Unmarshal(line, &c); e != nil {
				return nil, fmt.Errorf("%s line %d: %w", path, n, e)
			}
			calls = append(calls, c)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(calls, func(i, j int) bool { return calls[i].Seq < calls[j].Seq })
	return calls, nil
}

// Writer collects calls and replaces the tape atomically on Close, so an
// interrupted recording never destroys the previous good one.
type Writer struct {
	mu    sync.Mutex
	path  string
	calls []Call
}

func NewWriter(path string, existing []Call) *Writer {
	return &Writer{path: path, calls: append([]Call(nil), existing...)}
}

func (w *Writer) Add(c Call) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, c)
}

func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	sort.SliceStable(w.calls, func(i, j int) bool { return w.calls[i].Seq < w.calls[j].Seq })
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, c := range w.calls {
		if err := enc.Encode(c); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(w.path), 0o755); err != nil {
		return err
	}
	tmp := w.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, w.path)
}
