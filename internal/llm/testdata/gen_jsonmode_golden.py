# Regenerates jsonmode_golden.json from the Python code: cd /tmp && ~/dixie/.venv/bin/python -I ~/dixie/internal/llm/testdata/gen_jsonmode_golden.py ~/dixie/internal/llm/testdata/jsonmode_golden.json
import json, sys
sys.path.insert(0, "/home/orochford/dixie")
from dixie.agent_loop import _json_mode_messages
tools = [
 {"type":"function","function":{"name":"search_knowledge","description":"Search the library for passages relevant to a query. Returns numbered passages with document titles and locations; use it before answering factual questions — always.","parameters":{"type":"object","properties":{"query":{"type":"string","description":"q"},"k":{"type":"integer"},"tags":{"type":["array","null"]},"mode":{"enum":["a","b"]}},"required":["query"]}}},
 {"type":"function","function":{"name":"read_file","description":"Read a file.","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}},
]
msgs = [
 {"role":"system","content":"You are Dixie."},
 {"role":"user","content":"Find “Roswell” notes"},
 {"role":"assistant","content":"Looking it up","tool_calls":[{"id":"c1","type":"function","function":{"name":"search_knowledge","arguments":"{\"query\": \"Roswell \\u00e9t\\u00e9\", \"k\": 5, \"w\": 1.50, \"z\": 1e20, \"n\": null}"}}]},
 {"role":"tool","tool_call_id":"c1","content":"[1] Roswell, p.3"},
 {"role":"assistant","content":None,"tool_calls":[{"id":"c2","type":"function","function":{"name":"read_file","arguments":""}}]},
 {"role":"tool","tool_call_id":"c2","content":"ok"},
]
out = _json_mode_messages(msgs, tools)
names = [t["function"]["name"] for t in tools]
branches = [{"type": "object", "properties": {
    "thought": {"type": "string"},
    "action": {"const": t["function"]["name"]},
    "args": {**t["function"]["parameters"], "additionalProperties": False}},
    "required": ["thought", "action", "args"], "additionalProperties": False} for t in tools]
branches.append({"type": "object", "properties": {
    "thought": {"type": "string"}, "action": {"const": "final"}, "answer": {"type": "string"}},
    "required": ["thought", "action", "answer"], "additionalProperties": False})
schema = {"anyOf": branches}
json.dump({"tools": tools, "messages": msgs, "out": out, "schema": json.dumps(schema, separators=(",", ":"))}, open(sys.argv[1], "w"), indent=1)
