package library

// ingest_url, ingest_file (dixie/tools.py) and news_save (news_tools.py), on the importer's Go port of
// RAG.ingest_target and rss.save_item (internal/clijobs).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
)

func init() {
	add("ingest_url", params("", "url!", "tags", "title", "collection"), ingestURLTool)
	add("ingest_file", params("", "path!", "tags", "collection"), ingestFileTool)
	add("news_save", params("", "item_id!", "collection"), newsSaveTool)
}

// asToolErr is `except ValueError as exc: raise ToolError(str(exc))`.
func asToolErr(err error) error {
	var pe *clijobs.PyError
	if errors.As(err, &pe) && pe.Type == "ValueError" {
		return toolErr("%s", pe.Msg)
	}
	return err
}

// place is tools._place: move a newly stored document into a collection and say where it is.
func (t *tc) place(ctx context.Context, docID int64, collection *string) (string, error) {
	if collection != nil && *collection != "" {
		c, err := ensureCollection(ctx, t.db(), strings.TrimFunc(*collection, pyIsSpace), "")
		if err != nil {
			return "", err
		}
		if c == nil {
			return "", fmt.Errorf("'NoneType' object has no attribute 'id'")
		}
		if _, err := t.db().Exec(ctx, "UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])",
			[]int64{docID}, c.ID); err != nil {
			return "", err
		}
		return " in collection '" + c.Name + "'", nil
	}
	var name *string
	err := t.db().QueryRow(ctx, "SELECT c.name FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id=$1", docID).Scan(&name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if deref(name) != "" {
		return " in collection '" + *name + "'", nil
	}
	return " (in no collection: use move_to_collection to shelve it)", nil
}

func docIDText(id int64) string {
	if id == 0 {
		return "None"
	}
	return fmt.Sprint(id)
}

func ingestURLTool(ctx context.Context, t *tc, a *Args) (string, error) {
	u, err := a.Str("url", "")
	if err != nil {
		return "", err
	}
	tags, err := a.Strs("tags")
	if err != nil {
		return "", err
	}
	title, err := a.StrP("title")
	if err != nil {
		return "", err
	}
	coll, err := a.StrP("collection")
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return "", toolErr("only http(s) URLs")
	}
	if t.env.Models == nil {
		return "", toolErr("knowledge base unavailable")
	}
	id, n, srcTitle, err := clijobs.IngestTarget(ctx, t.jobsEnv(), u, tags, t.agentName(), nil)
	if err != nil {
		return "", asToolErr(err)
	}
	if deref(title) != "" && id != 0 {
		if _, err := t.db().Exec(ctx, "UPDATE documents SET title=coalesce($2,title), updated_at=now() WHERE id=$1", id, *title); err != nil {
			return "", err
		}
	}
	where := ""
	if id != 0 {
		if where, err = t.place(ctx, id, coll); err != nil {
			return "", err
		}
	}
	shown := srcTitle
	if deref(title) != "" {
		shown = *title
	}
	return fmt.Sprintf("Stored '%s' as doc %s (%d chunks)%s.", shown, docIDText(id), n, where), nil
}

func ingestFileTool(ctx context.Context, t *tc, a *Args) (string, error) {
	path, err := a.Str("path", "")
	if err != nil {
		return "", err
	}
	tags, err := a.Strs("tags")
	if err != nil {
		return "", err
	}
	coll, err := a.StrP("collection")
	if err != nil {
		return "", err
	}
	p, err := agent.ResolveInWorkspace(t.env.Workspace, path)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
		return "", toolErr("'%s' is not a file", path)
	}
	if t.env.Models == nil {
		return "", toolErr("knowledge base unavailable")
	}
	id, n, title, err := clijobs.IngestTarget(ctx, t.jobsEnv(), p, tags, t.agentName(), nil)
	if err != nil {
		return "", err
	}
	where := ""
	if id != 0 {
		if where, err = t.place(ctx, id, coll); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Stored '%s' as doc %s (%d chunks)%s.", title, docIDText(id), n, where), nil
}

func newsSaveTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("item_id", 0)
	if err != nil {
		return "", err
	}
	coll, err := a.Str("collection", "")
	if err != nil {
		return "", err
	}
	if t.env.Models == nil {
		return "", toolErr("knowledge base unavailable")
	}
	doc, err := clijobs.SaveNewsItem(ctx, t.jobsEnv(), id, coll, t.agentName())
	if err != nil {
		return "", asToolErr(err)
	}
	return fmt.Sprintf("item %d saved as library doc %d; read_pages(document_id=%d) reads it", id, doc, doc), nil
}
