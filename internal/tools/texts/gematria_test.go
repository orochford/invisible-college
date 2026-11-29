package texts

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"dixie/internal/agent"
	"dixie/internal/config"
)

var cases = []struct {
	Text    string   `json:"text"`
	Systems []string `json:"systems"`
}{
	{"אמת", nil}, {"בְּרֵאשִׁית", nil}, {"שלום; מלך ; ", nil}, {"ἸΗΣΟΥΣ", nil}, {"Ἰησοῦς", nil}, {"ΟΔΟΣ ΣΟΦΙΑ", nil},
	{"Abraxas", nil}, {"Abraxas", []string{"greek_isopsephy"}}, {"ΑΒΡΑΞΑΣ; abraxas", []string{"english_ordinal", "greek_isopsephy"}},
	{"ךםןףץ", []string{"hebrew_gadol", "hebrew_katan"}}, {"  ;  ", nil}, {"12345", nil}, {"Hermes Trismegistus", []string{"english_reduction"}},
	{"Mixed אור and λόγος", nil}, {"x", []string{"bogus"}}, {"\u00a0naïve café\u00a0", nil},
}

// TestGematriaMatchesPython runs the plugin's own function in Python on the same inputs (no database: the
// checkout's .env is not loaded).
func TestGematriaMatchesPython(t *testing.T) {
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	in, _ := json.Marshal(cases)
	code := `
import sys, json, asyncio, importlib.util, dotenv
dotenv.load_dotenv = lambda *a, **k: False
spec = importlib.util.spec_from_file_location("dixie_plugin_esoteric_gematria", "profiles/esoteric/plugins/gematria.py")
m = importlib.util.module_from_spec(spec); spec.loader.exec_module(m)
from dixie.tools import ToolError
out = []
for c in json.load(sys.stdin):
    try:
        out.append(asyncio.run(m.gematria(None, c["text"], c["systems"])))
    except ToolError as e:
        out.append("Error: " + str(e))
print(json.dumps(out))
`
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-c", code)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "DATABASE_URL=postgresql://nobody@127.0.0.1:1/dixie_gotest_none", "PYTHONDONTWRITEBYTECODE=1")
	stdin, _ := cmd.StdinPipe()
	go func() { stdin.Write(in); stdin.Close() }()
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("python: %v", err)
	}
	var want []string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		got, err := Gematria(c.Text, c.Systems)
		if err != nil {
			got = "Error: " + err.Error()
		}
		if got != want[i] {
			t.Errorf("%q %v:\n go: %q\npy: %q", c.Text, c.Systems, got, want[i])
		}
	}
}

func TestGematriaTool(t *testing.T) {
	var tool agent.NativeTool
	for _, n := range agent.Natives() {
		if n.Spec.Name == "gematria" {
			tool = n
		}
	}
	if tool.New == nil {
		t.Fatal("gematria not registered")
	}
	ex := tool.New(&agent.NativeEnv{})
	out, _ := ex.Exec(context.Background(), agent.Call{Name: "gematria", Args: json.RawMessage(`{"text":"אמת"}`)})
	if !out.OK || out.Output != "אמת\n  hebrew_standard: 441  (reduced 9)  [א=1 + מ=40 + ת=400]\n  hebrew_gadol: 441  (reduced 9)  [א=1 + מ=40 + ת=400]\n  hebrew_katan: 9  (reduced 9)  [א=1 + מ=4 + ת=4]" {
		t.Fatalf("%+v", out)
	}
	out, _ = ex.Exec(context.Background(), agent.Call{Name: "gematria", Args: json.RawMessage(`{"txt":"x"}`)})
	if out.OK || out.Output != "Error: bad arguments for gematria: gematria() got an unexpected keyword argument 'txt'" {
		t.Fatalf("%+v", out)
	}
	out, _ = ex.Exec(context.Background(), agent.Call{Name: "gematria", Args: json.RawMessage(`{}`)})
	if out.Output != "Error: bad arguments for gematria: gematria() missing 1 required positional argument: 'text'" {
		t.Fatalf("%+v", out)
	}
	out, _ = ex.Exec(context.Background(), agent.Call{Name: "gematria", Args: json.RawMessage(`{"text":" ; "}`)})
	if out.Output != "Error: no text given" {
		t.Fatalf("%+v", out)
	}
}
