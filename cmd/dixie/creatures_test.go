package main

import (
	"context"
	"os"
	"testing"

	"dixie/internal/testdb"
)

// `serve` puts the starter creature register into an area with the creatures module, once; areas without the
// module get the (empty) tables from the migration only.
func TestServeSeedsTheCreatureRegister(t *testing.T) {
	cfg, _ := testInstall(t)
	dsn := testdb.New(t)
	home := os.Getenv("HOME") // testInstall's
	writeProfile(t, home, "crypto", "features = [\"sightings\", \"creatures\"]\n[app]\ntitle = \"BESTIARY\"\n[storage]\ndatabase = \""+dbName(dsn)+"\"\n")
	ctx := context.Background()
	count := func(only string) (n, entities int) {
		areas, err := openAreas(ctx, cfg, serveOpts{def: "uap", only: []string{only}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			for _, a := range areas {
				if a.pool != nil && a.runner {
					a.pool.Close()
				}
			}
		}()
		for _, a := range areas {
			if a.p.Name == only {
				if a.err != nil {
					t.Fatal(a.err)
				}
				a.pool.QueryRow(ctx, "SELECT count(*), (SELECT count(*) FROM entities WHERE type='creature') FROM creatures").Scan(&n, &entities)
			}
		}
		return
	}
	if n, e := count("crypto"); n != 15 || e != 15 {
		t.Fatalf("crypto register: %d creatures, %d graph nodes", n, e)
	}
	if n, _ := count("uap"); n != 0 {
		t.Fatalf("uap register: %d", n)
	}
	if n, _ := count("crypto"); n != 15 {
		t.Fatalf("crypto register after a second start: %d", n)
	}
}
