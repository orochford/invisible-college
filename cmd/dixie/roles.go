package main

import (
	"context"
	"log"
	"sort"
	"strings"
	"time"

	"dixie/internal/modelroles"
	"dixie/internal/web"
)

// watchRoles fills the Automatic model roles of every served area at start (migrating older databases once),
// then again whenever what is available changes: a key added, removed or rejected, a local model installed or
// removed, a model server on this computer started or stopped. Checked every interval; pinned roles are never
// touched (internal/modelroles).
func watchRoles(ctx context.Context, servers func() []*web.Server, interval time.Duration) {
	last := ""
	for {
		snap := web.Roles.Snap(ctx)
		fp := modelroles.Fingerprint(snap.Models) + "\n" + keyPrint(snap.Keys)
		if fp != last {
			if changes, err := web.ApplyRoles(ctx, servers()); err != nil {
				log.Printf("model roles: %v", err)
			} else {
				last = fp
				if len(changes) > 0 {
					log.Printf("model roles: %s", strings.Join(changes, ", "))
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// keyPrint: each provider's key fingerprint and check status (never the key).
func keyPrint(keys map[string]modelroles.KeyState) string {
	var out []string
	for id, k := range keys {
		out = append(out, id+"="+k.Hash+":"+k.Status)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}
