// Package proxy is the HTTP server that sits where the model API would be.
package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CharlieBest/agent-replay/internal/tape"
)

const maxBody = 64 << 20

type Mode int

const (
	Replay Mode = iota // never touches the network
	Record             // always calls the real API
	Auto               // replays what it can, records the rest
)

// Fault makes the Nth request misbehave.
type Fault struct {
	Status int           // return this status
	Cut    bool          // drop the connection halfway through the response
	Delay  time.Duration // wait first
}

// ParseFaults reads "2=429", "3=cut", "4=slow:2s".
func ParseFaults(specs []string) (map[int]Fault, error) {
	out := map[int]Fault{}
	for _, s := range specs {
		n, what, ok := strings.Cut(s, "=")
		i, err := strconv.Atoi(n)
		if !ok || err != nil || i < 1 {
			return nil, fmt.Errorf("bad fault %q: want N=429, N=cut or N=slow:2s", s)
		}
		var f Fault
		if d, isSlow := strings.CutPrefix(what, "slow:"); isSlow {
			if f.Delay, err = time.ParseDuration(d); err != nil {
				return nil, fmt.Errorf("bad fault %q: %w", s, err)
			}
		} else if what == "cut" {
			f.Cut = true
		} else if f.Status, err = strconv.Atoi(what); err != nil || f.Status < 400 || f.Status > 599 {
			return nil, fmt.Errorf("bad fault %q: want N=429, N=cut or N=slow:2s", s)
		}
		out[i] = f
	}
	return out, nil
}

type Options struct {
	Mode      Mode
	Matcher   *tape.Matcher
	Calls     []tape.Call  // the loaded tape
	Writer    *tape.Writer // nil in Replay mode
	OpenAI    string       // upstream base, without /v1
	Anthropic string
	Faults    map[int]Fault
	Realtime  bool // reproduce the original streaming delays
	Client    *http.Client
}

// Miss is a request the tape has no answer for.
type Miss struct {
	Path    string
	Nearest int // seq of the closest recorded request, -1 if none
	Changes []tape.Change
}

func (m Miss) String() string {
	if m.Nearest < 0 {
		return fmt.Sprintf("no recorded call to %s", m.Path)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s does not match the tape. Closest is call #%d, which differs in:", m.Path, m.Nearest)
	for i, c := range m.Changes {
		if i == 5 {
			fmt.Fprintf(&b, "\n    … and %d more", len(m.Changes)-5)
			break
		}
		fmt.Fprintf(&b, "\n    %s\n      recorded: %s\n      now:      %s", c.Path, clip(c.Recorded), clip(c.Live))
	}
	return b.String()
}

func clip(s string) string {
	if s == "" {
		return "(absent)"
	}
	if r := []rune(s); len(r) > 160 {
		return string(r[:160]) + "…"
	}
	return s
}

type Status struct {
	Served, Recorded, Unused int
	Misses                   []Miss
}

type Proxy struct {
	Options
	mu       sync.Mutex
	queues   map[string][]int // key → indexes into Calls, in recorded order
	used     []bool
	requests int
	nextSeq  int
	served   int
	recorded int
	misses   []Miss
}

func New(o Options) *Proxy {
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 10 * time.Minute}
	}
	p := &Proxy{Options: o, queues: map[string][]int{}, used: make([]bool, len(o.Calls)), nextSeq: 1}
	for i, c := range o.Calls {
		k := o.Matcher.Key(c.Path, c.Request)
		p.queues[k] = append(p.queues[k], i)
		p.nextSeq = max(p.nextSeq, c.Seq+1)
	}
	return p
}

func (p *Proxy) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := Status{Served: p.served, Recorded: p.recorded, Misses: append([]Miss(nil), p.misses...)}
	if p.Mode != Record {
		for _, u := range p.used {
			if !u {
				s.Unused++
			}
		}
	}
	return s
}

// take returns the next recorded answer. Identical requests get their answers in the
// order they were recorded; when those run out, the last one repeats.
func (p *Proxy) take(key string) (tape.Call, bool) {
	q := p.queues[key]
	if len(q) == 0 {
		return tape.Call{}, false
	}
	i := q[0]
	if len(q) > 1 {
		p.queues[key] = q[1:]
	}
	p.used[i] = true
	p.served++
	return p.Calls[i], true
}

func (p *Proxy) miss(path string, body []byte) Miss {
	live := p.Matcher.Canonical(body)
	best := Miss{Path: path, Nearest: -1}
	for _, c := range p.Calls {
		if c.Path != path {
			continue
		}
		ch := tape.Changes(p.Matcher.Canonical(c.Request), live)
		if best.Nearest < 0 || len(ch) < len(best.Changes) {
			best.Nearest, best.Changes = c.Seq, ch
		}
	}
	return best
}

func fail(w http.ResponseWriter, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error", "error": map[string]any{"type": kind, "message": msg}})
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "unsupported", "agent-replay only handles POST model calls")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	p.mu.Lock()
	p.requests++
	fault, faulty := p.Faults[p.requests]
	p.mu.Unlock()
	if faulty && fault.Delay > 0 {
		select {
		case <-time.After(fault.Delay):
		case <-r.Context().Done():
			return
		}
	}
	if faulty && fault.Status > 0 {
		// Does not use up a recorded answer, so a retry still gets the real one.
		w.Header().Set("Retry-After", "0")
		fail(w, fault.Status, "injected_fault", fmt.Sprintf("agent-replay injected HTTP %d", fault.Status))
		return
	}

	p.mu.Lock()
	var call tape.Call
	hit := false
	if p.Mode != Record {
		call, hit = p.take(p.Matcher.Key(r.URL.Path, body))
	}
	seq := p.nextSeq
	if !hit && p.Mode != Replay {
		p.nextSeq++
	}
	var m Miss
	if !hit && p.Mode == Replay {
		m = p.miss(r.URL.Path, body)
		p.misses = append(p.misses, m)
	}
	p.mu.Unlock()

	switch {
	case hit:
		p.play(w, r, call, faulty && fault.Cut)
	case p.Mode == Replay:
		// 400, because SDKs retry 409, 429 and 5xx.
		fail(w, http.StatusBadRequest, "replay_miss", m.String())
	default:
		p.forward(w, r, body, seq)
	}
}

func (p *Proxy) play(w http.ResponseWriter, r *http.Request, c tape.Call, cut bool) {
	if c.ContentType != "" {
		w.Header().Set("Content-Type", c.ContentType)
	}
	w.Header().Set("X-Agent-Replay", strconv.Itoa(c.Seq))
	rc := http.NewResponseController(w)
	if len(c.Chunks) == 0 {
		w.Header().Set("Content-Length", strconv.Itoa(len(c.Body)))
		w.WriteHeader(c.Status)
		if cut {
			_, _ = io.WriteString(w, c.Body[:len(c.Body)/2])
			_ = rc.Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, c.Body)
		return
	}
	w.WriteHeader(c.Status)
	for i, ch := range c.Chunks {
		if cut && i >= (len(c.Chunks)+1)/2 {
			panic(http.ErrAbortHandler) // closes the connection mid-stream
		}
		if p.Realtime {
			select {
			case <-time.After(time.Duration(ch.MS) * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		if _, err := io.WriteString(w, ch.Data); err != nil {
			return
		}
		_ = rc.Flush()
	}
}

// Headers that describe one hop, plus Accept-Encoding: dropping it lets Go
// decompress, so tapes stay readable.
var skip = map[string]bool{"Connection": true, "Keep-Alive": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true, "Accept-Encoding": true, "Content-Length": true, "Host": true}

func (p *Proxy) target(r *http.Request) (string, error) {
	base := p.OpenAI
	if strings.HasSuffix(r.URL.Path, "/messages") || r.Header.Get("Anthropic-Version") != "" {
		base = p.Anthropic
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("bad upstream %q", base)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + r.URL.Path
	u.RawQuery = r.URL.RawQuery
	return u.String(), nil
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, body []byte, seq int) {
	target, err := p.target(r)
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream", err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream", err.Error())
		return
	}
	for k, v := range r.Header {
		if !skip[k] {
			req.Header[k] = v
		}
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream", err.Error())
		return
	}
	defer resp.Body.Close()

	// Only the scrubbed body and the content type are stored. Headers carry the API key.
	c := tape.Call{Seq: seq, Path: r.URL.Path, Request: scrubJSON(body), Status: resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type")}
	for _, h := range []string{"Content-Type", "Retry-After"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if strings.HasPrefix(c.ContentType, "text/event-stream") {
		err = copyEvents(w, resp.Body, &c)
	} else {
		var b []byte
		b, err = io.ReadAll(resp.Body)
		_, _ = w.Write(b)
		c.Body = tape.Scrub(string(b))
	}
	if err != nil {
		// An interrupted answer must not become the expected one, and the client
		// must see a broken connection rather than a tidy but short reply.
		panic(http.ErrAbortHandler)
	}
	p.mu.Lock()
	p.recorded++
	p.mu.Unlock()
	p.Writer.Add(c)
}

func scrubJSON(body []byte) json.RawMessage {
	s := []byte(tape.Scrub(string(body)))
	var out bytes.Buffer
	if json.Compact(&out, s) != nil {
		q, _ := json.Marshal(string(s))
		return q
	}
	return out.Bytes()
}

// copyEvents relays a stream event by event and records each with its delay.
func copyEvents(w http.ResponseWriter, src io.Reader, c *tape.Call) error {
	rc := http.NewResponseController(w)
	r := bufio.NewReader(src)
	last := time.Now()
	var ev bytes.Buffer
	flush := func() error {
		if ev.Len() == 0 {
			return nil
		}
		now := time.Now()
		c.Chunks = append(c.Chunks, tape.Chunk{MS: now.Sub(last).Milliseconds(), Data: tape.Scrub(ev.String())})
		last = now
		_, err := w.Write(ev.Bytes())
		ev.Reset()
		_ = rc.Flush()
		return err
	}
	for {
		line, err := r.ReadBytes('\n')
		ev.Write(line)
		if len(line) > 0 && len(bytes.TrimRight(line, "\r\n")) == 0 {
			if e := flush(); e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return flush()
		}
		if err != nil {
			return err
		}
	}
}
