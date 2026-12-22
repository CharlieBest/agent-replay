# agent-replay

**Record an agent's LLM calls once, then replay them in every test run.** Tests are free, offline and give the same result each time. It's one Go binary with no dependencies, and the agent's code doesn't change.

```
$ agent-replay run -tape examples/tapes/v1.jsonl -- pytest -q examples/test_agent.py
1 passed in 0.48s
agent-replay: 3 replayed, 0 recorded, 0 missed, 0 unused
```

It also answers a question unit tests can't: **did the prompt change alter what the agent does?** Here, a "be quicker" prompt gives the same final answer, but the agent has quietly stopped checking who it's talking to:

```
$ agent-replay diff examples/tapes/v1.jsonl examples/tapes/v2.jsonl
TOOL CALLS
  - verify_guest({"ref":"CL-1002","surname":"Okafor"})
    update_booking({"ref":"CL-1002","size":6})

FINAL ANSWER
    unchanged

model calls 3 → 2   errors 0 → 0   tokens in 419 → 187   out 19 → 14
$ echo $?
1
```

An eval that only scores the answer passes this. The diff fails the build.

## How it works
```
              record                               replay
agent ──► agent-replay ──► OpenAI / Anthropic      agent ──► agent-replay ──► tape.jsonl
               │                                                  │
               └──► tape.jsonl (commit it)                        └── no match? explain what changed, exit 1
```
`run` starts a local proxy, points `OPENAI_BASE_URL` and `ANTHROPIC_BASE_URL` at it, runs your command and checks the tape afterwards. Tool calls really run; only the model is replayed.

When a request no longer matches, you get the reason rather than a stale answer:
```
MISS /v1/chat/completions does not match the tape. Closest is call #1, which differs in:
    messages[0].content
      recorded: "… Always verify the guest's surname before changing a booking."
      now:      "… Be quick and avoid unnecessary questions."
```

## Install and use
```bash
go install github.com/CharlieBest/agent-replay/cmd/agent-replay@latest

agent-replay run -tape t.jsonl -mode record -- python agent.py    # calls the real API once
agent-replay run -tape t.jsonl -- pytest                          # offline from now on
agent-replay run -tape t.jsonl -mode auto -- pytest               # replay, and record anything new
agent-replay show t.jsonl                                         # what happened, turn by turn
agent-replay diff old.jsonl new.jsonl                             # exit 1 if the tool calls changed
```

| Flag | |
|---|---|
| `-openai URL` | any OpenAI-compatible upstream, such as `llm-router`, Ollama or DeepSeek |
| `-env NAME=/path` | set another variable to the proxy URL, e.g. `-env LLM_BASE_URL=/v1` |
| `-mask REGEX`, `-ignore FIELD` | ignore text or top-level fields that change on every run |
| `-fault N=429`, `N=cut`, `N=slow:2s` | break the Nth request |
| `-realtime` | replay streams at their original speed |
| `-allow-unused` | don't fail if some recorded calls were never made |

### Breaking things on purpose
Rate limits and dropped connections are hard to test against a real API. Here they happen on demand:
```bash
agent-replay run -tape t.jsonl -fault 1=429 -- pytest    # SDK retries, test passes
agent-replay run -tape t.jsonl -fault 2=cut -- pytest    # stream dies halfway
```
Running the second one on the example agent shows something easy to miss: the OpenAI Python SDK retries a 429 or 503 by itself, but **not a stream that breaks midway**. The example agent crashes, and yours might too.

## Design decisions
- **Green isn't enough.** Agents often catch model errors and carry on, so `run` fails on any unmatched or unused call even when the command itself exits 0.
- **Misses return HTTP 400**, because SDKs retry 409, 429 and 5xx and would hide the problem.
- **Timestamps, UUIDs and tool-call IDs are masked by default; plain dates aren't.** "Book the 24th" and "book the 25th" are different requests. If your system prompt contains today's date, add `-mask 'Today is [0-9-]+'`.
- **Identical requests replay in the order they were recorded**, so a recorded 429 followed by a success replays as exactly that.
- **Tapes are meant for git.** Headers are never stored, and common API key formats are removed from bodies. Personal data in prompts *is* stored, so record with test data, or put `pii-shield` in front.
- **Interrupted responses are never saved**, and the tape file is replaced in one step, so a failed recording can't damage a good tape.

## Limitations
- Replay tests your code, not the model. If the provider changes the model, only a new recording will show it. Use `llm-eval-harness` for quality.
- Parallel agents that send *identical* requests get answers in arrival order, which can vary.
- A secret split across two stream events isn't detected.
- Only POST model calls are handled. Embeddings work, but WebSocket and realtime APIs don't.

## Test
```bash
go test -race ./...
```
The example tapes were recorded from [`examples/fake_model.py`](examples/fake_model.py), a scripted stand-in, so anyone can reproduce them without an API key. The agent uses the real OpenAI SDK.

## Works with
`hospitality-demo-agent` · `llm-router` · `llm-eval-harness` · `llm-redteam` · `llm-observability`

MIT licence.
