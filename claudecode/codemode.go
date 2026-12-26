package claudecode

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// canonicalJSON re-encodes a JSON value with sorted keys so that two records of
// the same call compare equal regardless of key order or whitespace.
func canonicalJSON(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	out, err := json.Marshal(v) // map keys are emitted sorted
	if err != nil {
		return s
	}
	return string(out)
}

// Code mode lets the Claude Code CLI act on ARTEX's tools by writing and running
// a small program, instead of emitting one OpenAI tool_call per turn. The bridge:
//
//  1. Turns the request's tools[] into a Python module (artex_tools.py) whose
//     functions RECORD each call to a JSONL sink rather than executing it.
//  2. Asks the CLI to write+run a script that calls the tools it needs.
//  3. Reads the sink and replays the recorded calls to ARTEX as OpenAI
//     tool_calls, so ARTEX's orchestrator executes them in-process and keeps
//     ownership of the loop (results come back on the next round).
//
// The functions return a placeholder ack, so this fits config/dispatch tools
// (scope, goals, intents, facts) that do not need a live return value mid-script.

// openaiTool is one entry of the request's tools[] array.
type openaiTool struct {
	Type     string             `json:"type"`
	Function openaiToolFunction `json:"function"`
}

type openaiToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// openaiToolCall is one entry of a response message's tool_calls[] array.
type openaiToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openaiFunctionCall `json:"function"`
}

type openaiFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// toolCallSinkFile is the JSONL file the generated stubs append to.
const toolCallSinkFile = "calls.jsonl"

// codeScriptFile is the one script the CLI may write and run each round. The
// name is fixed so the permission rules below can match it exactly.
const codeScriptFile = "round.py"

// codeModeAllowedTools pre-approves only what a code-mode round needs. In -p
// mode nobody can answer a permission prompt, so without these rules the script
// is never written or run and the round returns plain text with no tool_calls.
// The CLI's shell tool is PowerShell or Bash depending on the host.
var codeModeAllowedTools = []string{
	"Edit(./" + codeScriptFile + ")", // Edit rules also cover the Write tool
	"Bash(python " + codeScriptFile + ")",
	"Bash(python3 " + codeScriptFile + ")",
	"PowerShell(python " + codeScriptFile + ")",
}

// stubRuntime is the fixed part of artex_tools.py: the sink writer and a small
// JSON-Schema checker. Every call is validated against the tool's schema BEFORE
// it is recorded, so a missing/unknown/mistyped argument raises at script run
// time — inside the CLI's own turn — and the model fixes it immediately instead
// of ARTEX rejecting a malformed call one round later.
const stubRuntime = `import base64, json, os

_SINK = os.environ.get("ARTEX_CALL_SINK") or os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "calls.jsonl")

_SCHEMAS = json.loads(base64.b64decode("%s").decode("utf-8"))


class ArtexArgError(TypeError):
    """A tool call's arguments do not match the tool's schema. Nothing was recorded."""


def _is(v, t):
    if t == "string":
        return isinstance(v, str)
    if t == "integer":
        return isinstance(v, int) and not isinstance(v, bool)
    if t == "number":
        return isinstance(v, (int, float)) and not isinstance(v, bool)
    if t == "boolean":
        return isinstance(v, bool)
    if t == "array":
        return isinstance(v, (list, tuple))
    if t == "object":
        return isinstance(v, dict)
    if t == "null":
        return v is None
    return True


def _check(v, s, path, errs):
    if not isinstance(s, dict):
        return
    t = s.get("type")
    types = t if isinstance(t, list) else ([t] if t else [])
    if types and not any(_is(v, x) for x in types):
        errs.append("%%s: expected %%s, got %%s" %% (path, "/".join(types), type(v).__name__))
        return
    if "enum" in s and v not in s["enum"]:
        errs.append("%%s: must be one of %%s" %% (path, s["enum"]))
    if isinstance(v, dict):
        props = s.get("properties") if isinstance(s.get("properties"), dict) else {}
        for r in s.get("required") or []:
            if r not in v:
                errs.append("%%s: missing required field '%%s'" %% (path, r))
        for k, x in v.items():
            if k in props:
                _check(x, props[k], path + "." + k, errs)
            elif props and s.get("additionalProperties") is not True:
                errs.append("%%s: unknown field '%%s' (allowed: %%s)" %% (path, k, ", ".join(sorted(props))))
    if isinstance(v, (list, tuple)) and isinstance(s.get("items"), dict):
        for i, x in enumerate(v):
            _check(x, s["items"], "%%s[%%d]" %% (path, i), errs)


def _record(name, arguments):
    if name not in _SCHEMAS:
        raise ArtexArgError("unknown ARTEX tool %%r; available: %%s" %% (name, ", ".join(sorted(_SCHEMAS))))
    errs = []
    _check(arguments, _SCHEMAS[name] or {}, name, errs)
    if errs:
        raise ArtexArgError("invalid call to %%s (NOT recorded) - fix and rerun:\n  " %% name + "\n  ".join(errs))
    with open(_SINK, "a", encoding="utf-8") as f:
        f.write(json.dumps({"name": name, "arguments": arguments}, ensure_ascii=False) + "\n")
    return {"ok": True, "recorded": name, "note": "executed by ARTEX after this round; result arrives next round"}


def call(name, **kwargs):
    """Record any tool by name: call("tool_name", arg=...)."""
    return _record(name, kwargs)

`

// genToolStubs builds the artex_tools.py module source from the request tools.
func genToolStubs(tools []openaiTool) string {
	schemas := make(map[string]json.RawMessage, len(tools))
	for _, t := range tools {
		if t.Function.Name == "" {
			continue
		}
		p := bytes.TrimSpace(t.Function.Parameters)
		if len(p) == 0 || !json.Valid(p) {
			p = []byte("{}")
		}
		schemas[t.Function.Name] = json.RawMessage(p)
	}
	schemaJSON, _ := json.Marshal(schemas)

	var b strings.Builder
	b.WriteString("# Auto-generated by the ARTEX Claude Code bridge. Do not edit.\n")
	b.WriteString("# Each function VALIDATES then RECORDS a tool call; the ARTEX orchestrator\n")
	b.WriteString("# executes it after this session ends. Return values are placeholders.\n")
	b.WriteString(fmt.Sprintf(stubRuntime, base64.StdEncoding.EncodeToString(schemaJSON)))

	for _, t := range tools {
		name := t.Function.Name
		if !isPyIdent(name) {
			// Not callable as a bare Python name; reachable via call("name", ...).
			continue
		}
		doc := pyDocstring(t.Function.Description, t.Function.Parameters)
		b.WriteString("def " + name + "(**kwargs):\n")
		b.WriteString(doc)
		b.WriteString("    return _record(\"" + name + "\", kwargs)\n\n")
	}
	return b.String()
}

// pyDocstring renders a safe triple-quoted docstring with the description and a
// pretty-printed JSON Schema of the parameters.
func pyDocstring(desc string, params json.RawMessage) string {
	var b strings.Builder
	b.WriteString("    \"\"\"")
	b.WriteString(sanitizeDoc(strings.TrimSpace(desc)))
	if len(bytes.TrimSpace(params)) > 0 && string(bytes.TrimSpace(params)) != "null" {
		var pretty bytes.Buffer
		if json.Indent(&pretty, params, "    ", "  ") == nil {
			b.WriteString("\n\n    Parameters (JSON Schema):\n    ")
			b.WriteString(sanitizeDoc(pretty.String()))
		}
	}
	b.WriteString("\n    \"\"\"\n")
	return b.String()
}

// sanitizeDoc neutralizes sequences that would break a Python triple-quoted
// string or smuggle code out of the docstring.
func sanitizeDoc(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"\"\"", "\\\"\\\"\\\"")
	return s
}

// isPyIdent reports whether name is a plain Python identifier (letters, digits,
// underscore; not starting with a digit).
func isPyIdent(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		ok := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// codeModeRules explains the record/execute loop and where things run. Shared by
// the first-round and resume prompts so both carry the same contract.
const codeModeRules = `How a round works:
- You act ONLY through the ARTEX tools listed below. Each is a Python function
  in artex_tools.py (current directory). Use the Write tool to create
  round.py in the current directory, importing them and making the calls you
  need. Then run exactly this command, with nothing before or after it:
  python round.py
  (python3 round.py if python is missing). Only that file name and command are
  pre-approved: other files, python -c, heredocs, cd or chained commands are
  denied. Use keyword arguments exactly as in the signatures below.
- Every call is checked against the tool's schema when the script runs. A
  wrong, missing or unknown argument raises ArtexArgError naming the allowed
  fields; nothing is recorded for that call. Fix the script and rerun it
  (identical calls already recorded are de-duplicated, so rerunning is safe).
- Valid calls are RECORDED, not executed. When you finish, ARTEX executes them
  and calls you again with the real results ("Result of tool call ...").
  Return values in the script are placeholders, never data.
- So work iteratively, like a normal tool loop: this round, record the actions
  you need (e.g. the commands to run); next round, read their results and
  decide the next step. Never record a fact or finding about something whose
  result you have not seen yet, and do not give up because results are not
  visible yet: they arrive next round.

Where things run:
- ARTEX's tools (Bash, Read, Write, shell_*, WebFetch, ...) run inside ARTEX's
  sandbox, which holds the pentest tooling, the task work dirs (paths such as
  /app/data/...) and the scope and evidence controls. To run a command against
  a target, record Bash(command="...").
- Your own shell here is ONLY for writing and running the Python script. Never
  contact a target or the network from it (no curl, wget, nslookup, dig, nmap,
  ping, Python requests/sockets, etc.): that bypasses ARTEX's scope gate and
  evidence capture. Do not explore this directory or open artex_tools.py, and
  never write to calls.jsonl by hand.
- After running the script, state briefly what you recorded and why. Do not ask
  permission.
`

// codeModePrompt assembles the full prompt: the flattened conversation followed
// by the instructions that tell the CLI how to call tools via code.
func codeModePrompt(msgs []openaiMessage, tools []openaiTool) string {
	var b strings.Builder
	b.WriteString(flattenMessages(msgs))
	b.WriteString("\n\n---\n\n")
	b.WriteString("# How to act (code mode)\n\n")
	b.WriteString("Example:\n\n")
	b.WriteString("    from artex_tools import Bash, record_fact\n")
	b.WriteString("    Bash(command=\"curl -sI https://target.example\")\n\n")
	b.WriteString(codeModeRules)
	b.WriteString("\n" + toolSignatures(tools))
	return b.String()
}

// toolSignatures renders a compact, schema-derived signature line per tool so
// the model knows the exact argument names without reading artex_tools.py.
// Required arguments are bare; optional ones end in '?'. An array of objects
// shows its item fields one level deep.
func toolSignatures(tools []openaiTool) string {
	if len(tools) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("ARTEX tool signatures (from their schemas):\n")
	for _, t := range tools {
		name := t.Function.Name
		if name == "" {
			continue
		}
		var sch schemaNode
		_ = json.Unmarshal(t.Function.Parameters, &sch)
		b.WriteString("- " + name + "(" + renderFields(sch, 0) + ")")
		if d := firstSentence(t.Function.Description, 140); d != "" {
			b.WriteString(" — " + d)
		}
		b.WriteString("\n")
		b.WriteString(untypedFieldNotes(sch))
	}
	return b.String()
}

// untypedFieldNotes lists the descriptions of arguments that are objects (or
// arrays of objects) with no declared properties. The signature can only show
// those as "object", and the stubs cannot validate them, so the description is
// the only place the expected field names appear.
func untypedFieldNotes(s schemaNode) string {
	names := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, k := range names {
		p := s.Properties[k]
		if p == nil || p.Description == "" {
			continue
		}
		obj := p
		if p.typeName() == "array" {
			obj = p.Items
		}
		if obj != nil && obj.typeName() == "object" && len(obj.Properties) == 0 {
			b.WriteString("    " + k + ": " + strings.Join(strings.Fields(p.Description), " ") + "\n")
		}
	}
	return b.String()
}

// schemaNode is the subset of JSON Schema used to render signatures.
type schemaNode struct {
	Type        json.RawMessage        `json:"type"`
	Description string                 `json:"description"`
	Properties  map[string]*schemaNode `json:"properties"`
	Required    []string               `json:"required"`
	Items       *schemaNode            `json:"items"`
	Enum        []json.RawMessage      `json:"enum"`
}

func (s *schemaNode) typeName() string {
	if s == nil || len(s.Type) == 0 {
		return "any"
	}
	var one string
	if json.Unmarshal(s.Type, &one) == nil {
		return one
	}
	var many []string
	if json.Unmarshal(s.Type, &many) == nil {
		return strings.Join(many, "|")
	}
	return "any"
}

func renderFields(s schemaNode, depth int) string {
	if len(s.Properties) == 0 {
		return ""
	}
	req := make(map[string]bool, len(s.Required))
	for _, r := range s.Required {
		req[r] = true
	}
	names := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if req[names[i]] != req[names[j]] {
			return req[names[i]]
		}
		return names[i] < names[j]
	})
	parts := make([]string, 0, len(names))
	for _, k := range names {
		p := s.Properties[k]
		label := k
		if !req[k] {
			label += "?"
		}
		parts = append(parts, label+": "+renderType(p, depth))
	}
	return strings.Join(parts, ", ")
}

func renderType(p *schemaNode, depth int) string {
	if p == nil {
		return "any"
	}
	t := p.typeName()
	if len(p.Enum) > 0 && len(p.Enum) <= 8 {
		vals := make([]string, 0, len(p.Enum))
		for _, e := range p.Enum {
			vals = append(vals, string(e))
		}
		return strings.Join(vals, "|")
	}
	if t == "array" && p.Items != nil {
		if p.Items.typeName() == "object" && len(p.Items.Properties) > 0 && depth < 1 {
			return "[{" + renderFields(*p.Items, depth+1) + "}]"
		}
		return "[" + p.Items.typeName() + "]"
	}
	if t == "object" && len(p.Properties) > 0 && depth < 1 {
		return "{" + renderFields(*p, depth+1) + "}"
	}
	return t
}

// firstSentence returns the first sentence of s on one line, capped at max runes.
func firstSentence(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, ". "); i >= 0 {
		s = s[:i+1]
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// codeTaskKey derives a stable identifier for the ARTEX task a request belongs
// to, so repeated rounds can reuse one CLI session. ARTEX requests are stateless
// and the conversation grows each round, but its stable prefix — the system
// messages plus the first user message (the task setup) — is the same every
// round. Hashing that prefix groups a task's rounds without any task_id on the
// wire. Distinct tasks with identical setups would share a session; that only
// degrades to a shared context, never a wrong execution, since ARTEX still owns
// the loop and executes the replayed calls itself.
func codeTaskKey(msgs []openaiMessage) string {
	h := sha256.New()
	wroteUser := false
	for _, m := range msgs {
		switch m.Role {
		case "system":
			h.Write([]byte("S:"))
			h.Write([]byte(m.Content))
			h.Write([]byte{0})
		case "user":
			if !wroteUser {
				h.Write([]byte("U:"))
				h.Write([]byte(m.Content))
				h.Write([]byte{0})
				wroteUser = true
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// codeModeResumePrompt is the prompt sent when continuing an existing CLI
// session for a task. The session already holds the task setup, the tool
// instructions and knowledge of artex_tools.py from the first round, so only
// the new messages (the latest tool results and any new directive ARTEX
// appended) are sent. This is the token/latency lever of session reuse: the
// warmed prefix is served from the CLI's prompt cache instead of resent.
func codeModeResumePrompt(all []openaiMessage, from int, tools []openaiTool) string {
	var b strings.Builder
	b.WriteString("# Continuing the same ARTEX task\n\n")
	b.WriteString("New information since your last turn:\n\n")
	b.WriteString(flattenMessagesCtx(all[from:], all))
	b.WriteString("\n---\n\n")
	b.WriteString("Act as before: read the results above, then write and run a new round.py\n")
	b.WriteString("that imports from artex_tools (already in this directory) and records this\n")
	b.WriteString("round's next tool calls.\n\n")
	b.WriteString(codeModeRules)
	b.WriteString("\n" + toolSignatures(tools))
	return b.String()
}

func toolNames(tools []openaiTool) string {
	ns := make([]string, 0, len(tools))
	for _, t := range tools {
		if t.Function.Name != "" {
			ns = append(ns, t.Function.Name)
		}
	}
	return strings.Join(ns, ", ")
}

// flattenMessages renders the OpenAI messages into a single labelled prompt,
// preserving system context, prior assistant turns and tool results.
func flattenMessages(msgs []openaiMessage) string {
	return flattenMessagesCtx(msgs, msgs)
}

// flattenMessagesCtx renders msgs, labelling each tool result with the call it
// answers (name + arguments), looked up in all — the full conversation, so a
// resumed round can label results whose call was issued in an earlier slice.
func flattenMessagesCtx(msgs, all []openaiMessage) string {
	calls := make(map[string]openaiToolCall)
	for _, m := range all {
		for _, tc := range m.ToolCalls {
			calls[tc.ID] = tc
		}
	}
	var b strings.Builder
	for _, m := range msgs {
		c := strings.TrimSpace(m.Content)
		switch m.Role {
		case "system":
			if c != "" {
				b.WriteString("# System\n" + c + "\n\n")
			}
		case "user":
			if c != "" {
				b.WriteString("# User\n" + c + "\n\n")
			}
		case "assistant":
			if c != "" {
				b.WriteString("# Assistant (previous)\n" + c + "\n\n")
			}
			for _, tc := range m.ToolCalls {
				b.WriteString(fmt.Sprintf("# Assistant previously called %s(%s)\n\n", tc.Function.Name, tc.Function.Arguments))
			}
		case "tool":
			if tc, ok := calls[m.ToolCallID]; ok {
				b.WriteString(fmt.Sprintf("# Result of tool call %s: %s(%s)\n%s\n\n",
					m.ToolCallID, tc.Function.Name, truncate(tc.Function.Arguments, 300), c))
			} else {
				b.WriteString(fmt.Sprintf("# Result of tool call %s\n%s\n\n", m.ToolCallID, c))
			}
		}
	}
	return b.String()
}

// synthToolCalls parses the JSONL sink into OpenAI tool_calls. Exact duplicate
// calls (same name and arguments) are dropped: they come from the model
// rerunning a script after fixing an argument error, or appending to the sink by
// hand after the script already recorded the call.
//
// prefix makes ids unique across rounds (a native LLM never reuses a tool_call
// id within a conversation); "" yields call_0, call_1, ...
func synthToolCalls(data []byte, prefix string) []openaiToolCall {
	var out []openaiToolCall
	seen := make(map[string]bool)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	i := 0
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(line, &rec); err != nil || rec.Name == "" {
			continue
		}
		args := strings.TrimSpace(string(rec.Arguments))
		if args == "" || args == "null" {
			args = "{}"
		}
		key := rec.Name + "\x00" + canonicalJSON(args)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, openaiToolCall{
			ID:       fmt.Sprintf("call_%s%d", prefix, i),
			Type:     "function",
			Function: openaiFunctionCall{Name: rec.Name, Arguments: args},
		})
		i++
	}
	return out
}
