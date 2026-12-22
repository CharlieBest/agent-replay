"""A small booking agent using the ordinary OpenAI SDK. Nothing here knows about agent-replay."""

import json
import os

from openai import OpenAI

PROMPT = {
    "v1": "You manage restaurant bookings. Always verify the guest's surname before changing a booking.",
    "v2": "You manage restaurant bookings. Be quick and avoid unnecessary questions.",
}[os.getenv("PROMPT_VERSION", "v1")]

BOOKINGS = {"CL-1002": {"surname": "Okafor", "size": 4}}


def verify_guest(ref: str, surname: str) -> dict:
    return {"verified": BOOKINGS.get(ref, {}).get("surname", "").lower() == surname.lower()}


def update_booking(ref: str, size: int) -> dict:
    return {"ok": ref in BOOKINGS, "ref": ref, "size": size}


TOOLS = {"verify_guest": verify_guest, "update_booking": update_booking}
SCHEMA = [
    {"type": "function", "function": {"name": n, "parameters": {"type": "object", "properties": p, "required": list(p)}}}
    for n, p in {
        "verify_guest": {"ref": {"type": "string"}, "surname": {"type": "string"}},
        "update_booking": {"ref": {"type": "string"}, "size": {"type": "integer"}},
    }.items()
]


def ask(question: str, max_steps: int = 6) -> str:
    client = OpenAI()
    messages = [{"role": "system", "content": PROMPT}, {"role": "user", "content": question}]
    for _ in range(max_steps):
        with client.chat.completions.stream(model="demo-model", messages=messages, tools=SCHEMA) as s:
            for _ in s:
                pass
            msg = s.get_final_completion().choices[0].message
        if not msg.tool_calls:
            return msg.content
        messages.append({"role": "assistant", "content": msg.content, "tool_calls": [
            {"id": t.id, "type": "function", "function": {"name": t.function.name, "arguments": t.function.arguments}}
            for t in msg.tool_calls]})
        for t in msg.tool_calls:
            result = TOOLS[t.function.name](**json.loads(t.function.arguments))
            messages.append({"role": "tool", "tool_call_id": t.id, "content": json.dumps(result)})
    raise RuntimeError("agent did not finish")


if __name__ == "__main__":
    print(ask("I'm Mrs Okafor, booking CL-1002. Can you make it 6 people?"))
