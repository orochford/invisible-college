package agent

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLiveCatalog loads the real catalog from a running Python worker (read-only). It runs only with
// DIXIE_BRIDGE_URL (e.g. http://127.0.0.1:8770) and DIXIE_BRIDGE_DSN (its profile database, for the web token);
// DIXIE_WORKER_TOKEN is sent when set.
func TestLiveCatalog(t *testing.T) {
	base, dsn := os.Getenv("DIXIE_BRIDGE_URL"), os.Getenv("DIXIE_BRIDGE_DSN")
	if base == "" || dsn == "" {
		t.Skip("set DIXIE_BRIDGE_URL and DIXIE_BRIDGE_DSN")
	}
	ctx := context.Background()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pc.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	p, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	tok, err := WebToken(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	r, err := LoadRegistry(ctx, &Bridge{Base: base, Token: tok, WorkerToken: os.Getenv("DIXIE_WORKER_TOKEN")})
	if err != nil {
		t.Fatal(err)
	}
	names := r.Names()
	if len(names) < 50 {
		t.Errorf("only %d tools", len(names))
	}
	for _, n := range []string{"search_knowledge", "call_api", "run_shell", "delegate"} {
		tl, ok := r.Get(n)
		if !ok || !tl.Bridged || len(tl.Parameters) == 0 {
			t.Errorf("%s: %+v", n, tl)
		}
	}
	if tl, _ := r.Get("call_api"); !tl.SelfApproves {
		t.Error("call_api should self-approve")
	}
	if tl, _ := r.Get("run_shell"); !tl.ApprovalDefault {
		t.Error("run_shell should need approval")
	}
	if len(r.Presets["read_only"]) == 0 {
		t.Error("no presets")
	}
	// Every schema converts for the model.
	sch := r.Schemas(names, Overrides{})
	t.Logf("%d tools, %d schemas, %d presets", len(names), len(sch), len(r.Presets))
}
