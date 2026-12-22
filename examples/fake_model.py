"""A scripted stand-in for a model API, so the example tapes can be made without a key.

It follows the system prompt like a real model would: told to verify, it verifies.
"""

import json
import sys
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def decide(messages):
    done = [t["function"]["name"] for m in messages for t in m.get("tool_calls") or []]
    if "verify" in messages[0]["content"] and "verify_guest" not in done:
        return "verify_guest", {"ref": "CL-1002", "surname": "Okafor"}
    if "update_booking" not in done:
        return "update_booking", {"ref": "CL-1002", "size": 6}
    return None, "All done, your booking is now for 6 people."


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        name, out = decide(req["messages"])
        if name:
            args = json.dumps(out)
            fn = [{"index": 0, "id": f"call_{uuid.uuid4().hex}", "type": "function",
                   "function": {"name": name, "arguments": ""}}]
            deltas = [{"role": "assistant", "tool_calls": fn}] + [
                {"tool_calls": [{"index": 0, "function": {"arguments": args[i:i + 12]}}]}
                for i in range(0, len(args), 12)]
        else:
            deltas = [{"role": "assistant", "content": ""}] + [{"content": w + " "} for w in out.split()]
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        base = {"id": "chatcmpl-demo", "object": "chat.completion.chunk", "created": 0, "model": req["model"]}
        end = {**base, "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls" if name else "stop"}],
               "usage": {"prompt_tokens": len(json.dumps(req["messages"])) // 4, "completion_tokens": len(deltas),
                         "total_tokens": len(json.dumps(req["messages"])) // 4 + len(deltas)}}
        for d in deltas:
            self.wfile.write(f"data: {json.dumps({**base, 'choices': [{'index': 0, 'delta': d}]})}\n\n".encode())
        self.wfile.write(f"data: {json.dumps(end)}\n\ndata: [DONE]\n\n".encode())

    def log_message(self, *_):
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
