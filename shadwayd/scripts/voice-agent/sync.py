#!/usr/bin/env python3
"""Publish a deployment's voice agent from prompt.md.

The voice agent lives in the calling provider (Retell). This script makes its
instructions, tools and webhook settings come from the repo, so production and
staging agents are reproducible and reviewable. It updates the agent's draft
LLM and agent, publishes, and prints the version to pin in
SHADWAYD_RETELL_AGENT_VERSION.

Usage:
  RETELL_API_KEY=... python3 -I sync.py --agent agent_... --base-url https://api.shadway.com

With --draft it updates the draft without publishing and prints the draft LLM
version, so simulation tests can run against it before any call uses it.

Only the standard library is used. Nothing is printed that holds the key.
"""

import argparse
import json
import os
import pathlib
import sys
import urllib.error
import urllib.request

API = "https://api.retellai.com"

# Every tool waits up to two minutes (an action can place durable work) and
# talks while waiting, so the other person never hears dead air.
TOOL_TIMEOUT_MS = 120_000


def call(key, method, path, body=None):
    req = urllib.request.Request(
        API + path,
        method=method,
        data=None if body is None else json.dumps(body).encode(),
        headers={"Authorization": "Bearer " + key, "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req) as resp:
            raw = resp.read()
            return json.loads(raw) if raw else {}
    except urllib.error.HTTPError as err:
        sys.exit(f"{method} {path}: {err.code} {err.read().decode()[:500]}")


def tools(base):
    return [
        {
            "type": "end_call",
            "name": "end_call",
            "description": "End the call once the objective is done, after leaving a voicemail, or when the conversation is clearly going nowhere. Never end it right after answering a screening prompt; wait for the person.",
            "speak_after_execution": True,
        },
        {
            # Without it the agent can only say digits aloud, which most phone
            # menus ignore.
            "type": "press_digit",
            "name": "press_digit",
            "description": "Press a key on the phone keypad to choose an option in an automated phone menu. Use it only to reach the right person or department. Never use it to wait on hold, to accept a callback or voicemail offer, or to enter account numbers, PINs, card numbers or other payment details.",
            "delay_ms": 1000,
        },
        {
            "type": "custom",
            "name": "shadway_record_consent",
            "url": base + "/ingress/phone/consent",
            "description": "Report the person's answer to whether you may record the call. Call it once, right after they answer.",
            "parameters": {
                "type": "object",
                "required": ["agreed"],
                "properties": {"agreed": {"type": "boolean", "description": "True if they said yes."}},
            },
            "speak_during_execution": False,
            "speak_after_execution": True,
            "timeout_ms": 10_000,
        },
        {
            "type": "custom",
            "name": "shadway_commit",
            "url": base + "/ingress/phone/commit",
            "description": "REQUIRED before you agree to anything binding: a purchase or charge, enrolling in or cancelling something, confirming an appointment, a date or a price, or any promise the company will be held to. Say what you're about to agree to and wait for the result; only go ahead if it allows it.",
            "parameters": {
                "type": "object",
                "required": ["summary"],
                "properties": {
                    "summary": {"type": "string", "description": "One sentence stating exactly what you're about to agree to."},
                    "kind": {"type": "string", "description": "purchase, enrollment, cancellation, appointment or other."},
                    "amount_minor": {"type": "integer", "description": "Money involved in cents, 0 when none."},
                    "effective_date": {"type": "string", "description": "When it takes effect, if a date was discussed."},
                },
            },
            "speak_during_execution": True,
            "speak_after_execution": True,
            "execution_message_description": "A brief natural filler like: one moment, let me just confirm that.",
            "timeout_ms": TOOL_TIMEOUT_MS,
        },
        {
            "type": "custom",
            "name": "shadway_action",
            "url": base + "/ingress/phone/action",
            "description": "Take one of the actions listed under 'Actions you can take'. The result is ok (data has the outcome), pending (still running; say you'll confirm shortly and carry on), denied (say you can't do that) or error (don't claim it worked).",
            "parameters": {
                "type": "object",
                "required": ["action"],
                "properties": {
                    "action": {"type": "string", "description": "The exact action name from the list."},
                    "params": {"type": "object", "description": "The action's arguments, in the shape the list gives."},
                    "use": {"type": "object", "description": "For a lookup: the question you need answered for the person and the short shape the answer should take."},
                },
            },
            "speak_during_execution": True,
            "speak_after_execution": True,
            "execution_message_description": "A brief natural filler like: one moment while I check that.",
            "timeout_ms": TOOL_TIMEOUT_MS,
        },
        {
            "type": "custom",
            "name": "shadway_request_input",
            "url": base + "/ingress/phone/request_input",
            "description": "Ask the company for one value you need and don't have. Tell the person you're checking; the answer arrives later in the call.",
            "parameters": {
                "type": "object",
                "required": ["question", "field"],
                "properties": {
                    "question": {"type": "string", "description": "The question, in one sentence."},
                    "field": {
                        "type": "object",
                        "required": ["name", "kind"],
                        "properties": {
                            "name": {"type": "string", "description": "A short snake_case name for the value."},
                            "label": {"type": "string", "description": "A short label to show."},
                            "kind": {"type": "string", "description": "text, number or code."},
                        },
                    },
                    "expires_in_seconds": {"type": "integer", "description": "How long you can wait. Default 300."},
                },
            },
            "speak_during_execution": True,
            "speak_after_execution": True,
            "execution_message_description": "Something natural like: let me check on that, one moment.",
            "timeout_ms": TOOL_TIMEOUT_MS,
        },
    ]


# The model the agent thinks with, set here so it changes only through review.
# Retell bills it per call minute on Shadway's Retell account. Sonnet follows the
# call rules closely and answers quickly enough for a live conversation; Opus is
# slower to reply and Haiku less reliable on rules like hold and callbacks.
MODEL = "claude-5.5-sonnet"

# Hold queues are often silent and can run long. Retell ends a call after 10
# minutes of silence by default, which would hang up mid-hold; 30 minutes rides
# out a quiet queue while still freeing a line that has really gone dead.
SILENCE_TIMEOUT_MS = 30 * 60 * 1000


def agent_settings(base):
    return {
        "webhook_url": base + "/ingress/phone",
        "webhook_events": ["call_started", "call_ended", "call_analyzed", "transcript_updated"],
        # The workspace's own copy decides retention; the vendor keeps its copy
        # only long enough to debug a recent call.
        "data_storage_retention_days": 7,
        "end_call_after_silence_ms": SILENCE_TIMEOUT_MS,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--agent", required=True, help="The deployment's Retell agent id.")
    ap.add_argument("--base-url", required=True, help="SHADWAYD_PUBLIC_BASE_URL, e.g. https://api.shadway.com")
    ap.add_argument("--draft", action="store_true", help="Update the draft only; don't publish.")
    args = ap.parse_args()
    key = os.environ.get("RETELL_API_KEY")
    if not key:
        sys.exit("RETELL_API_KEY is not set")
    base = args.base_url.rstrip("/")
    prompt = (pathlib.Path(__file__).parent / "prompt.md").read_text()

    agent = call(key, "GET", f"/get-agent/{args.agent}")
    engine = agent["response_engine"]
    if engine.get("type") != "retell-llm":
        sys.exit("the agent does not use a Retell LLM")
    call(key, "PATCH", f"/update-retell-llm/{engine['llm_id']}", {
        "model": MODEL,
        "general_prompt": prompt,
        "general_tools": tools(base),
        "begin_message": "",
        "start_speaker": "user",
    })
    call(key, "PATCH", f"/update-agent/{args.agent}", agent_settings(base))
    if args.draft:
        llm = call(key, "GET", f"/get-retell-llm/{engine['llm_id']}")
        print(f"draft {engine['llm_id']} version {llm.get('version')}")
        return
    call(key, "POST", f"/publish-agent/{args.agent}", {})
    versions = call(key, "GET", f"/get-agent-versions/{args.agent}")
    published = max(v["version"] for v in versions if v.get("is_published"))
    print(f"published {args.agent} version {published}")
    print(f"set SHADWAYD_RETELL_AGENT_VERSION={published}")


if __name__ == "__main__":
    main()
