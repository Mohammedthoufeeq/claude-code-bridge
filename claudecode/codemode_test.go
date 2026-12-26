package claudecode

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testTools() []openaiTool {
	return []openaiTool{
		{Type: "function", Function: openaiToolFunction{
			Name:        "add_task_scope",
			Description: "Add a scope entry to the task.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string"},"value":{"type":"string"}},"required":["kind","value"]}`),
		}},
		{Type: "function", Function: openaiToolFunction{
			Name:        "set_goals",
			Description: `Set goals. Note: """ should not break the stub.`,
			Parameters:  json.RawMessage(`{"type":"object"}`),
		}},
	}
}

func TestGenToolStubs(t *testing.T) {
	src := genToolStubs(testTools())
	for _, want := range []string{
		"def add_task_scope(**kwargs):",
		"def set_goals(**kwargs):",
		"def call(name, **kwargs):",
		"def _record(name, arguments):",
		`return _record("add_task_scope", kwargs)`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("stub missing %q\n---\n%s", want, src)
		}
	}
	// Triple quotes from a description must not escape the docstring.
	if strings.Contains(src, `""" should not break`) {
		t.Errorf("unescaped triple quote leaked into stub:\n%s", src)
	}
}

func TestIsPyIdent(t *testing.T) {
	cases := map[string]bool{
		"add_task_scope": true,
		"mcp__srv__tool": true,
		"set_goals":      true,
		"2bad":           false,
		"has-dash":       false,
		"has space":      false,
		"":               false,
	}
	for name, want := range cases {
		if got := isPyIdent(name); got != want {
			t.Errorf("isPyIdent(%q)=%v want %v", name, got, want)
		}
	}
}

func TestSynthToolCalls(t *testing.T) {
	sink := `{"name":"add_task_scope","arguments":{"kind":"root_domain","value":"example.com"}}
{"name":"set_goals","arguments":{"goals":[{"description":"find origin"}]}}

{"garbage without name":true}
{"name":"call_noargs"}
`
	calls := synthToolCalls([]byte(sink), "")
	if len(calls) != 3 {
		t.Fatalf("got %d calls, want 3: %+v", len(calls), calls)
	}
	if calls[0].Function.Name != "add_task_scope" || calls[0].ID != "call_0" {
		t.Errorf("call0 wrong: %+v", calls[0])
	}
	if calls[2].Function.Name != "call_noargs" || calls[2].Function.Arguments != "{}" {
		t.Errorf("empty-args call should default to {}: %+v", calls[2])
	}
	// Arguments must be valid JSON strings.
	for _, c := range calls {
		if !json.Valid([]byte(c.Function.Arguments)) {
			t.Errorf("invalid JSON arguments: %q", c.Function.Arguments)
		}
	}
}

func TestCodeModePromptMentionsTools(t *testing.T) {
	msgs := []openaiMessage{
		{Role: "system", Content: "You are the ARTEX planner."},
		{Role: "user", Content: "Pentest example.com"},
		{Role: "tool", ToolCallID: "call_7", Content: "scope added"},
	}
	p := codeModePrompt(msgs, testTools())
	for _, want := range []string{
		"You are the ARTEX planner.",
		"Pentest example.com",
		"Result of tool call call_7",
		"artex_tools.py",
		"- add_task_scope(kind: string, value: string)",
		"- set_goals()",
		"record Bash(command=",
		"contact a target or the network",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestResumeLabelsResultsWithCall(t *testing.T) {
	all := []openaiMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "probing", ToolCalls: []openaiToolCall{{ID: "call_ab_0", Type: "function",
			Function: openaiFunctionCall{Name: "Skill", Arguments: `{"name":"recon"}`}}}},
		{Role: "tool", ToolCallID: "call_ab_0", Content: "skill body"},
	}
	p := codeModeResumePrompt(all, 3, testTools())
	if !strings.Contains(p, `# Result of tool call call_ab_0: Skill({"name":"recon"})`) {
		t.Errorf("resumed result not labelled with its call:\n%s", p)
	}
}

func TestToolSignatures(t *testing.T) {
	tools := []openaiTool{{Type: "function", Function: openaiToolFunction{
		Name:        "insert_assets",
		Description: "Register assets in bulk. More text here.",
		Parameters: json.RawMessage(`{"type":"object","required":["assets"],"properties":{
			"assets":{"type":"array","items":{"type":"object","properties":{
				"type":{"type":"string","enum":["ip","subdomain"]},"domain":{"type":"string"},"ip":{"type":"string"}}}},
			"note":{"type":"string"}}}`),
	}}}
	got := toolSignatures(tools)
	want := `- insert_assets(assets: [{domain?: string, ip?: string, type?: "ip"|"subdomain"}], note?: string) — Register assets in bulk.`
	if !strings.Contains(got, want) {
		t.Errorf("signature mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestSynthToolCallsDedup(t *testing.T) {
	sink := `{"name":"Bash","arguments":{"command":"id","timeout_ms":5}}
{"name":"Bash","arguments":{"timeout_ms":5, "command":"id"}}
{"name":"Bash","arguments":{"command":"whoami"}}
`
	calls := synthToolCalls([]byte(sink), "r9_")
	if len(calls) != 2 {
		t.Fatalf("want 2 calls after dedup, got %d: %+v", len(calls), calls)
	}
	if calls[1].ID != "call_r9_1" {
		t.Errorf("ids must stay sequential after dedup: %+v", calls)
	}
}

// TestStubValidation runs the generated artex_tools.py under a real Python to
// prove bad arguments raise and good ones are recorded. Skipped without Python.
func TestStubValidation(t *testing.T) {
	// On Windows "python3" is often the Microsoft Store alias stub, so take the
	// first candidate that actually runs.
	py := ""
	for _, c := range []string{"python", "python3"} {
		if p, err := exec.LookPath(c); err == nil && exec.Command(p, "-c", "import json").Run() == nil {
			py = p
			break
		}
	}
	if py == "" {
		t.Skip("python not available")
	}
	dir := t.TempDir()
	tools := []openaiTool{
		{Type: "function", Function: openaiToolFunction{Name: "get_worker_output",
			Parameters: json.RawMessage(`{"type":"object","required":["intent_id"],"properties":{"intent_id":{"type":"integer"}}}`)}},
		{Type: "function", Function: openaiToolFunction{Name: "insert_assets",
			Parameters: json.RawMessage(`{"type":"object","properties":{"assets":{"type":"array","items":{"type":"object","properties":{"type":{"type":"string"},"domain":{"type":"string"}}}}}}`)}},
	}
	if err := os.WriteFile(filepath.Join(dir, "artex_tools.py"), []byte(genToolStubs(tools)), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `
import artex_tools as a
bad = 0
for f in (lambda: a.get_worker_output(),
          lambda: a.get_worker_output(intent_id="7"),
          lambda: a.insert_assets(assets=[{"type": "subdomain", "value": "x.example"}]),
          lambda: a.call("nope")):
    try:
        f()
    except a.ArtexArgError as e:
        bad += 1
        print("ERR", e)
a.get_worker_output(intent_id=7)
a.insert_assets(assets=[{"type": "subdomain", "domain": "x.example"}])
print("bad", bad)
`
	if err := os.WriteFile(filepath.Join(dir, "s.py"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "s.py")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "ARTEX_CALL_SINK="+filepath.Join(dir, "calls.jsonl"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "bad 4") {
		t.Errorf("expected 4 rejected calls:\n%s", out)
	}
	for _, want := range []string{"missing required field 'intent_id'", "expected integer", "unknown field 'value'", "unknown ARTEX tool"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	data, _ := os.ReadFile(filepath.Join(dir, "calls.jsonl"))
	if calls := synthToolCalls(data, ""); len(calls) != 2 {
		t.Errorf("want 2 recorded calls, got %d: %s", len(calls), data)
	}
}

// Without these approvals the CLI cannot write or run the script in -p mode and
// every code-mode round comes back as plain text with no tool_calls.
func TestCodeModeArgsPreapproveScript(t *testing.T) {
	c, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(c.codeModeArgs("p", ""), " ")
	for _, want := range codeModeAllowedTools {
		if !strings.Contains(got, want) {
			t.Errorf("code-mode args missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "--dangerously-skip-permissions") {
		t.Errorf("code mode must not skip permissions by default: %s", got)
	}
	if plain := strings.Join(c.buildArgs("p", "", false), " "); strings.Contains(plain, codeScriptFile) {
		t.Errorf("approvals leaked into normal requests: %s", plain)
	}
	if !strings.Contains(codeModeRules, "python "+codeScriptFile) {
		t.Errorf("prompt does not name the approved command")
	}
}

// ARTEX declares goals as an array of bare objects and names the fields only in
// the description, so the prompt must carry that description.
func TestToolSignaturesDescribeUntypedObjects(t *testing.T) {
	got := toolSignatures([]openaiTool{{Type: "function", Function: openaiToolFunction{
		Name:       "set_goals",
		Parameters: json.RawMessage(`{"type":"object","properties":{"goals":{"type":"array","items":{"type":"object"},"description":"Each element: text (required)"},"task_id":{"type":"string","description":"optional id"}}}`),
	}}})
	if !strings.Contains(got, "goals: Each element: text (required)") {
		t.Errorf("missing field note: %s", got)
	}
	if strings.Contains(got, "optional id") {
		t.Errorf("typed argument should not get a note: %s", got)
	}
}
