// Command agent-replay records an agent's model calls and replays them in tests.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/CharlieBest/agent-replay/internal/diff"
	"github.com/CharlieBest/agent-replay/internal/proxy"
	"github.com/CharlieBest/agent-replay/internal/tape"
	"github.com/CharlieBest/agent-replay/internal/wire"
)

const usage = `agent-replay: record an agent's LLM calls once, replay them for free in every test run

  agent-replay run  -tape t.jsonl [flags] -- pytest      run a command against the tape
  agent-replay serve -tape t.jsonl [flags]               run the proxy on its own
  agent-replay show t.jsonl                              what happened, turn by turn
  agent-replay diff old.jsonl new.jsonl [-json]          did the agent behave differently?

Modes (-mode): replay (default, offline) · record (call the real API) · auto (replay, record misses)
Exit codes: 0 ok · 1 behaviour changed / tape mismatch · 2 usage or setup error · otherwise the command's own
`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

func main() { os.Exit(run(os.Args[1:])) }

func die(err error) int {
	fmt.Fprintln(os.Stderr, "agent-replay:", err)
	return 2
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "run", "serve":
		return proxyCmd(args[0], args[1:])
	case "show":
		return show(args[1:])
	case "diff":
		return diffCmd(args[1:])
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	}
	fmt.Fprint(os.Stderr, usage)
	return 2
}

func proxyCmd(cmd string, args []string) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	path := fs.String("tape", "", "tape file (required)")
	mode := fs.String("mode", "replay", "replay, record or auto")
	listen := fs.String("listen", "127.0.0.1:0", "address to listen on (serve: try 127.0.0.1:8095)")
	oa := fs.String("openai", "https://api.openai.com", "OpenAI-compatible upstream, without /v1")
	an := fs.String("anthropic", "https://api.anthropic.com", "Anthropic upstream")
	realtime := fs.Bool("realtime", false, "replay streams at their original speed")
	allowUnused := fs.Bool("allow-unused", false, "do not fail when recorded calls were never made")
	var ignore, masks, faults, env list
	fs.Var(&ignore, "ignore", "top-level request field to ignore when matching (repeatable)")
	fs.Var(&masks, "mask", "regex for text to ignore when matching (repeatable)")
	fs.Var(&faults, "fault", "break the Nth request: N=429, N=cut, N=slow:2s (repeatable)")
	fs.Var(&env, "env", "extra variable to set to the proxy URL, e.g. LLM_BASE_URL=/v1 (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *path == "" {
		return die(errors.New("-tape is required"))
	}
	if cmd == "run" && fs.NArg() == 0 {
		return die(errors.New("nothing to run: put the command after --"))
	}
	m, err := tape.NewMatcher(ignore, masks)
	if err != nil {
		return die(err)
	}
	opts := proxy.Options{Matcher: m, OpenAI: *oa, Anthropic: *an, Realtime: *realtime}
	if opts.Faults, err = proxy.ParseFaults(faults); err != nil {
		return die(err)
	}
	switch *mode {
	case "replay":
		opts.Mode = proxy.Replay
	case "record":
		opts.Mode = proxy.Record
	case "auto":
		opts.Mode = proxy.Auto
	default:
		return die(fmt.Errorf("unknown mode %q", *mode))
	}
	if opts.Mode != proxy.Record {
		opts.Calls, err = tape.Load(*path)
		if err != nil && !(opts.Mode == proxy.Auto && errors.Is(err, os.ErrNotExist)) {
			return die(fmt.Errorf("%w (record it first with -mode record)", err))
		}
	}
	if opts.Mode != proxy.Replay {
		opts.Writer = tape.NewWriter(*path, opts.Calls)
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return die(err)
	}
	p := proxy.New(opts)
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	base := "http://" + ln.Addr().String()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := 0
	if cmd == "serve" {
		fmt.Fprintf(os.Stderr, "agent-replay: %s on %s\n", *mode, base)
		<-ctx.Done()
	} else {
		code = runChild(ctx, fs.Args(), base, env, opts.Mode == proxy.Replay)
	}
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shut)

	st := p.Status()
	if opts.Writer != nil {
		if st.Recorded == 0 && opts.Mode == proxy.Record {
			fmt.Fprintln(os.Stderr, "agent-replay: no calls were made, tape left unchanged")
		} else if err := opts.Writer.Close(); err != nil {
			return die(err)
		}
	}
	fmt.Fprintf(os.Stderr, "agent-replay: %d replayed, %d recorded, %d missed, %d unused\n",
		st.Served, st.Recorded, len(st.Misses), st.Unused)
	for _, miss := range st.Misses {
		fmt.Fprintln(os.Stderr, "  MISS", miss)
	}
	if code == 0 && (len(st.Misses) > 0 || (st.Unused > 0 && !*allowUnused && cmd == "run")) {
		// Agents often swallow model errors, so a green command is not proof.
		return 1
	}
	return code
}

func runChild(ctx context.Context, args []string, base string, extra []string, offline bool) int {
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
	c.WaitDelay = 5 * time.Second
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.Env = append(os.Environ(), "OPENAI_BASE_URL="+base+"/v1", "ANTHROPIC_BASE_URL="+base)
	for _, e := range extra {
		name, suffix, _ := strings.Cut(e, "=")
		c.Env = append(c.Env, name+"="+base+suffix)
	}
	if offline { // SDKs refuse to start without a key, even though none is needed
		for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
			if os.Getenv(k) == "" {
				c.Env = append(c.Env, k+"=replay")
			}
		}
	}
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.ExitCode() < 0 {
			return 130
		}
		return ee.ExitCode()
	}
	if err != nil {
		return die(err)
	}
	return 0
}

func show(args []string) int {
	if len(args) != 1 {
		return die(errors.New("usage: show t.jsonl"))
	}
	calls, err := tape.Load(args[0])
	if err != nil {
		return die(err)
	}
	for _, c := range calls {
		t := wire.Parse(c)
		stream := ""
		if len(c.Chunks) > 0 {
			stream = " stream"
		}
		fmt.Printf("#%d %s %d%s  %s  in %d out %d\n", c.Seq, c.Path, c.Status, stream, t.Model, t.In, t.Out)
		for _, tc := range t.ToolCalls {
			fmt.Printf("    → %s\n", tc)
		}
		if t.Text != "" {
			fmt.Printf("    %q\n", t.Text)
		}
	}
	return 0
}

func diffCmd(args []string) int {
	asJSON := false
	var files []string
	for _, a := range args {
		if a == "-json" || a == "--json" {
			asJSON = true
		} else {
			files = append(files, a)
		}
	}
	if len(files) != 2 {
		return die(errors.New("usage: diff old.jsonl new.jsonl [-json]"))
	}
	old, err := tape.Load(files[0])
	if err != nil {
		return die(err)
	}
	cur, err := tape.Load(files[1])
	if err != nil {
		return die(err)
	}
	r := diff.Compare(old, cur)
	if asJSON {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		_ = e.Encode(r)
	} else {
		r.Print(os.Stdout)
	}
	if r.ToolsChanged { // reworded answers are reported but do not fail
		return 1
	}
	return 0
}
