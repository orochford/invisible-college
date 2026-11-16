"""The agent loop: stream a completion, execute any tool calls, feed results back, repeat."""
from __future__ import annotations

from collections.abc import AsyncIterator
from dataclasses import dataclass

import json

import litellm

from . import tools as toolkit
from . import usage
from .llm import ModelRef
from .tools import ToolContext


@dataclass
class TextDelta:
    text: str


@dataclass
class ReasoningDelta:
    """The model's reasoning ("thinking") text, streamed before or between its answer and tool calls."""
    text: str


@dataclass
class ToolCall:
    id: str
    name: str
    args: dict
    label: str


@dataclass
class ToolResult:
    id: str
    name: str
    ok: bool
    output: str


@dataclass
class Final:
    text: str          # text of the last assistant segment
    full_text: str     # all assistant text across steps
    steps: int
    budget_hit: bool = False   # the turn ran out of tool steps before finishing


Event = TextDelta | ReasoningDelta | ToolCall | ToolResult | Final


def _assistant_message(msg) -> dict:
    out: dict = {"role": "assistant", "content": msg.content or ""}
    if msg.tool_calls:
        out["tool_calls"] = [
            {"id": tc.id, "type": "function",
             "function": {"name": tc.function.name, "arguments": tc.function.arguments or "{}"}}
            for tc in msg.tool_calls
        ]
    return out


async def _stream_step(model: "str | ModelRef", messages: list[dict], temperature: float,
                       tools: list[dict] | None, meta: tuple = ("chat", None, None),
                       max_tokens: int | None = None) -> AsyncIterator[TextDelta | object]:
    """Yield TextDeltas while streaming, then yield the assembled message object last."""
    import time
    ref = model if isinstance(model, ModelRef) else ModelRef(model)
    started = time.monotonic()
    kwargs: dict = {**ref.kwargs(), "messages": messages, "temperature": temperature, "stream": True,
                    "stream_options": {"include_usage": True}}
    if tools:
        kwargs["tools"] = tools
    if max_tokens:
        kwargs["max_tokens"] = max_tokens
    chunks = []
    try:
        response = await litellm.acompletion(**kwargs)
        async for chunk in response:
            chunks.append(chunk)
            delta = chunk.choices[0].delta if chunk.choices else None
            thought = getattr(delta, "reasoning_content", None) if delta is not None else None
            if thought:
                yield ReasoningDelta(thought)
            text = getattr(delta, "content", None) if delta is not None else None
            if text:
                yield TextDelta(text)
    except Exception:
        # failed calls still show on the Usage tab (as errors), so a broken model is visible there
        await usage.record(usage.from_usage(None, ref.model, *meta, started, ok=False))
        raise
    built = litellm.stream_chunk_builder(chunks, messages=messages)
    await usage.record(usage.from_usage(getattr(built, "usage", None), ref.model, *meta, started))
    yield built.choices[0].message


def _json_mode_messages(messages: list[dict], tool_specs: list[dict]) -> list[dict]:
    """Rewrite an OpenAI-style transcript for a model without native tool calling."""
    lines = []
    for t in tool_specs:
        f = t["function"]
        props = f["parameters"].get("properties", {})
        req = set(f["parameters"].get("required", []))
        args = ", ".join(f"{k}{'' if k in req else '?'}: {v.get('type', 'any')}" for k, v in props.items())
        lines.append(f"- {f['name']}({args}): {f['description'][:140]}")
    protocol = (
        "\n\nYou act by replying with ONE JSON object and nothing else.\n"
        'To use a tool: {"thought": "<why>", "action": "<tool name>", "args": {...}}\n'
        'To answer the user: {"thought": "<why>", "action": "final", "answer": "<your answer in Markdown>"}\n'
        "Use a tool whenever you need facts about the system; never invent command output.\n"
        "Available tools:\n" + "\n".join(lines))
    out: list[dict] = []
    for m in messages:
        if m["role"] == "system":
            out.append({"role": "system", "content": m["content"] + protocol})
        elif m["role"] == "tool":
            out.append({"role": "user", "content": f"TOOL RESULT:\n{m['content']}"})
        elif m["role"] == "assistant" and m.get("tool_calls"):
            tc = m["tool_calls"][0]["function"]
            out.append({"role": "assistant", "content": json.dumps(
                {"thought": m.get("content") or "", "action": tc["name"], "args": json.loads(tc["arguments"] or "{}")})})
        else:
            out.append({"role": m["role"], "content": m.get("content") or ""})
    return out


async def _json_step(model: "ModelRef", messages: list[dict], temperature: float,
                     tools: list[dict] | None, meta: tuple = ("chat", None, None)) -> AsyncIterator[TextDelta | object]:
    """One step for models without native tool calls: schema-constrained JSON action."""
    from types import SimpleNamespace
    import time
    import uuid

    started = time.monotonic()

    names = [t["function"]["name"] for t in tools or []]
    # One branch per tool so the grammar pins each tool's exact argument names and types.
    branches = [{"type": "object", "properties": {
        "thought": {"type": "string"},
        "action": {"const": t["function"]["name"]},
        "args": {**t["function"]["parameters"], "additionalProperties": False}},
        "required": ["thought", "action", "args"], "additionalProperties": False} for t in tools or []]
    branches.append({"type": "object", "properties": {
        "thought": {"type": "string"}, "action": {"const": "final"}, "answer": {"type": "string"}},
        "required": ["thought", "action", "answer"], "additionalProperties": False})
    schema = {"anyOf": branches}
    try:
        response = await litellm.acompletion(
            **model.kwargs(), messages=_json_mode_messages(messages, tools or []), temperature=temperature,
            max_tokens=1024,
            response_format={"type": "json_schema", "json_schema": {"name": "action", "schema": schema}})
    except Exception:
        await usage.record(usage.from_usage(None, model.model, *meta, started, ok=False))
        raise
    await usage.record(usage.from_usage(response.usage, model.model, *meta, started))
    raw = response.choices[0].message.content or "{}"
    try:
        data = json.loads(raw)
    except json.JSONDecodeError:
        data = {"action": "final", "answer": raw}
    action = data.get("action", "final")
    if action == "final" or action not in names:
        text = data.get("answer") or data.get("thought") or raw
        yield TextDelta(text)
        yield SimpleNamespace(content=text, tool_calls=None)
        return
    call = SimpleNamespace(id=f"call_{uuid.uuid4().hex[:8]}",
                           function=SimpleNamespace(name=action, arguments=json.dumps(data.get("args") or {})))
    yield SimpleNamespace(content=data.get("thought") or "", tool_calls=[call])


async def run_agent(model: "str | ModelRef", messages: list[dict], ctx: ToolContext,
                    temperature: float = 0.7) -> AsyncIterator[Event]:
    """Run an agent turn to completion. `messages` is extended in place with the transcript."""
    schemas = toolkit.schemas_for(ctx.agent.tools)
    segments: list[str] = []
    route = offline_route(model)
    if route:
        async for ev in offline_answer(ctx, messages, route, segments, 1, chosen=route == "chosen"):
            yield ev
        return
    for step in range(1, ctx.max_steps + 1):
        seg: list[str] = []
        msg = None
        json_mode = isinstance(model, ModelRef) and model.tool_mode == "json" and bool(schemas)
        step_fn = _json_step if json_mode else _stream_step
        meta = (ctx.kind, ctx.agent.name, ctx.task_id)
        try:
            async for item in step_fn(model, messages, temperature, schemas or None, meta):
                if isinstance(item, TextDelta):
                    seg.append(item.text)
                    yield item
                elif isinstance(item, ReasoningDelta):
                    yield item
                else:
                    msg = item
        except Exception as exc:
            reason = provider_down(model, exc)
            if not reason or seg:
                raise
            mark_down(reason)
            async for ev in offline_answer(ctx, messages, reason, segments, step):
                yield ev
            return
        text = "".join(seg) or ("" if json_mode else (msg.content or ""))
        if text:
            segments.append(text)
        if not msg.tool_calls:
            messages.append({"role": "assistant", "content": text})
            yield Final(text=text, full_text="\n\n".join(segments), steps=step)
            return
        messages.append(_assistant_message(msg))
        for tc in msg.tool_calls:
            name = tc.function.name
            raw = tc.function.arguments or "{}"
            spec = toolkit.REGISTRY.get(name)
            try:
                preview_args = json.loads(raw) if raw.strip() else {}
            except Exception:
                preview_args = {"raw": raw}
            label = spec.describe_call(preview_args) if spec else f"{name}(?)"
            yield ToolCall(id=tc.id, name=name, args=preview_args, label=label)
            ok, output, _ = await toolkit.execute(ctx, name, raw)
            yield ToolResult(id=tc.id, name=name, ok=ok, output=output)
            messages.append({"role": "tool", "tool_call_id": tc.id, "content": output})

    # Step budget exhausted: force a final answer without tools.
    messages.append({"role": "user", "content":
                     "Tool budget exhausted. Stop calling tools and give your best answer now: what you "
                     "established, then list plainly what is still to do, so the user can tell you to continue."})
    seg = []
    async for item in _stream_step(model, messages, temperature, None, (ctx.kind, ctx.agent.name, ctx.task_id)):
        if isinstance(item, TextDelta):
            seg.append(item.text)
            yield item
        elif isinstance(item, ReasoningDelta):
            yield item
    text = "".join(seg)
    segments.append(text)
    messages.append({"role": "assistant", "content": text})
    yield Final(text=text, full_text="\n\n".join(segments), steps=ctx.max_steps + 1, budget_hit=True)


OFFLINE_PROMPT = (
    "You are a research assistant answering from a private library while the main model is offline. Answer the "
    "question only from the numbered passages below and cite them like [1]. If they don't answer it, say so "
    "plainly and say what to search for. Be concise.")


def provider_down(model: "str | ModelRef", exc: Exception) -> str | None:
    """Why a hosted model can't be reached (out of credits, auth, outage, network), or None if this is some other
    error or the model is already local. Only then does a chat turn fall back to the offline model."""
    from .config import settings
    ref = model if isinstance(model, ModelRef) else ModelRef(model)
    if not settings.dixie_fallback_model or ref.api_base or ref.alias == settings.dixie_fallback_model:
        return None
    status = getattr(exc, "status_code", None) or getattr(getattr(exc, "response", None), "status_code", None)
    text = str(exc)
    if isinstance(status, int) and (status in (401, 402, 403, 429) or status >= 500):
        return f"HTTP {status}" + (" Payment Required: out of credits" if status == 402 else "")
    if "Payment Required" in text or "pre-paid credits" in text:
        return "HTTP 402 Payment Required: out of credits"
    name = type(exc).__name__
    if any(w in name.lower() for w in ("connection", "timeout", "serviceunavailable", "internalserver", "ratelimit",
                                       "authentication")):
        return name
    return None


DOWN_FOR = 300          # after a hosted failure, go straight to the offline model for this many seconds
_down: dict = {}        # {"until": monotonic deadline, "reason": str, "at": "HH:MM"}


def mark_down(reason: str) -> None:
    import time
    from datetime import datetime
    _down.update(until=time.monotonic() + DOWN_FOR, reason=reason, at=datetime.now().strftime("%H:%M"))


def hosted_down() -> str | None:
    """Reason the hosted models were found down in the last DOWN_FOR seconds, else None."""
    import time
    if _down and time.monotonic() < _down["until"]:
        return f"{_down['reason']}, since {_down['at']}; retrying in {int(_down['until'] - time.monotonic()) // 60 + 1} min"
    return None


def offline_route(model: "str | ModelRef") -> str | None:
    """'chosen' when the offline model was selected (/model offline), a reason when hosted models were just
    found down, else None (normal turn)."""
    from .config import settings
    ref = model if isinstance(model, ModelRef) else ModelRef(model)
    fb = settings.dixie_fallback_model
    if not fb:
        return None
    if ref.alias == fb:
        return "chosen"
    if not ref.api_base:
        return hosted_down()
    return None


async def offline_answer(ctx: ToolContext, messages: list[dict], reason: str, segments: list[str],
                         step: int, chosen: bool = False) -> AsyncIterator[Event]:
    """The hosted model is down: answer the question once with the local fallback model from the few best
    library passages, without tools or history (a small CPU model reads ~10-100 tokens a second, so the prompt
    stays near 2K tokens). Says so at the top of the reply, so a weaker answer is never mistaken for the usual."""
    from . import llm
    from .config import settings
    question = next((m["content"] for m in reversed(messages)
                     if m["role"] == "user" and isinstance(m.get("content"), str)), "")[:4000]
    try:
        ref = await llm.resolve(ctx.repo, settings.dixie_fallback_model)
    except llm.ModelUnavailable as exc:
        text = f"_The hosted model is unavailable ({reason}) and the offline model isn't set up: {exc}_"
        yield TextDelta(text)
        yield Final(text=text, full_text="\n\n".join([*segments, text]), steps=step)
        return
    passages = []
    if ctx.rag is not None and question:
        try:
            passages = await ctx.rag.search(question, settings.dixie_fallback_passages)
        except Exception:
            passages = []
    who = f"{ref.alias}** ({ref.model.split('/')[-1]})" if ref.alias else f"{ref.model}**"
    how = (f"from the {len(passages)} best library passage(s), without tools or earlier messages: slower and "
           f"less thorough than usual.")
    notice = (f"_Offline model selected: answering with **{who} {how} `/model big` switches back._\n\n" if chosen
              else f"_Hosted model unavailable ({reason}). Answering offline with **{who} {how}_\n\n")
    yield TextDelta(notice)
    body = "\n\n".join(f"[{i + 1}] {c.document_title}, {c.where}:\n{' '.join(c.content.split())[:1200]}"
                        for i, c in enumerate(passages)) or "(no passages found)"
    msgs = [{"role": "system", "content": OFFLINE_PROMPT},
            {"role": "user", "content": f"Passages:\n\n{body}\n\nQuestion: {question}"}]
    seg: list[str] = []
    try:
        async for item in _stream_step(ref, msgs, 0.3, None, (ctx.kind, ctx.agent.name, ctx.task_id),
                                       max_tokens=settings.dixie_fallback_max_tokens):
            if isinstance(item, TextDelta):
                seg.append(item.text)
                yield item
    except Exception as exc:
        err = f"\n\n_The offline model failed too: {type(exc).__name__}: {str(exc)[:200]}_"
        seg.append(err)
        yield TextDelta(err)
    text = notice + "".join(seg)
    if passages:
        refs = "\n".join(f"[{i + 1}] doc {c.document_id}: {c.document_title}, {c.where}" for i, c in enumerate(passages))
        tail = f"\n\n**Passages used**\n{refs}"
        text += tail
        yield TextDelta(tail)
    messages.append({"role": "assistant", "content": text})
    yield Final(text=text, full_text="\n\n".join([*segments, text]), steps=step)
