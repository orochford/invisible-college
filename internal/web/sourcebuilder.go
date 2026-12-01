package web

// Where researchers add sources (News → Sources, Add documents), a short form hands a source the app doesn't
// support yet to the Source builder (the stock agent "source-builder", profiles/invisible-college/profile.toml;
// its tools are internal/tools/sources): it opens a new chat with that agent and the address prefilled
// (/chat?c=new&agent=source-builder&ask=…&url=…, read by chat.html). Shown only where the agent exists and isn't
// hidden.

import (
	"context"
	"strings"
)

// SourceBuilderAgent is the stock agent's name.
const SourceBuilderAgent = "source-builder"

const sourceBuilderAsk = "Help me add a source the app doesn't support yet:"

// sourceBuilderHTML is the form ("" where the area has no Source builder). id makes its input's id unique.
func (s *Server) sourceBuilderHTML(ctx context.Context, t, id string) string {
	if s.Pool == nil || !s.agentOn(SourceBuilderAgent) {
		return ""
	}
	var n int
	if s.Pool.QueryRow(ctx, "SELECT count(*) FROM agents WHERE name=$1 AND NOT archived", SourceBuilderAgent).Scan(&n) != nil || n == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<form class="srcbuilder" method="get" action="/chat" data-source-builder>`)
	b.WriteString(`<input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="c" value="new">`)
	b.WriteString(`<input type="hidden" name="agent" value="` + SourceBuilderAgent + `"><input type="hidden" name="ask" value="` + H(sourceBuilderAsk) + `">`)
	b.WriteString(`<label for="` + H(id) + `" class="k">Add a source the app doesn't support (an archive, an API, a dataset, a site with no feed)? ` +
		`The Source builder looks at it, proposes a way in and sets it up once you agree.</label>`)
	b.WriteString(`<span class="srcbuilder-row"><input id="` + H(id) + `" name="url" type="url" placeholder="https://… (optional)">` +
		`<button class="btn ghost" type="submit" title="Open a chat with the Source builder about this address">Ask the Source builder</button></span></form>`)
	return b.String()
}
