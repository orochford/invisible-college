package clijobs

// Attaching a file to a document that lacks it. The starter pack ships its PURSUE and AARO documents as text
// only: each keeps meta.sha256 and meta.library_path, not the file. When an import meets a file whose content
// matches such a document (internal/docfile.Lookup), the file is put at the document's place in the library and
// recorded there, as the reader's "Link the file" does; nothing is read again and nothing is embedded again, the
// text and vectors are already there. Page images and word boxes come from the file on demand, so a PDF needs
// nothing more; a video gets its keyframes back (the pack drops them), which `dixie frames --doc N` also does for
// a file attached on the Add documents page.

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"dixie/internal/docfile"
	"dixie/internal/extract"
	"dixie/internal/paths"
)

func init() {
	register(&Command{
		Name: "frames",
		Opts: []Opt{Int("--doc", 0), Int("--max-frames", 24)},
		Run: func(ctx context.Context, env *Env, a Args) (any, error) {
			id := int64(a.Int("doc"))
			if id <= 0 {
				return nil, valueError("frames needs --doc <document id>")
			}
			var raw []byte
			if err := env.Pool.QueryRow(ctx, "SELECT meta FROM documents WHERE id=$1", id).Scan(&raw); err != nil {
				return nil, valueError("no document %d", id)
			}
			ref := docfile.FromJSON(raw)
			path := ref.Find(docfile.Roots(env.Workspace))
			if path == "" {
				return nil, valueError("document %d's file is not on this computer", id)
			}
			n, err := env.rebuildFrames(ctx, id, path, ref.SHA256, a.Int("max_frames"))
			if err != nil {
				return nil, err
			}
			env.Sayf("document %d: %d keyframe(s)", id, n)
			return n, nil
		},
	})
}

// rebuildFrames takes up to maxFrames keyframes from a video (as the import does, without describing them: the
// descriptions are in the text already) and records them in the document's meta (frames, library_frames).
func (e *Env) rebuildFrames(ctx context.Context, docID int64, path, sha string, maxFrames int) (int, error) {
	if !extract.Video[extract.Suffix(path)] {
		return 0, nil
	}
	m, err := extract.Probe(ctx, path)
	if err != nil {
		return 0, err
	}
	duration, _ := m["duration"].(float64)
	if duration <= 0 {
		return 0, nil
	}
	key := sha
	if len(key) > 16 {
		key = key[:16]
	}
	if key == "" {
		key = fmt.Sprintf("doc-%d", docID)
	}
	frames, err := extractFrames(ctx, path, duration, max(maxFrames, 1), filepath.Join(e.Workspace, "media", key))
	if err != nil || len(frames) == 0 {
		return 0, err
	}
	abs := make([]string, len(frames))
	rel := make([]string, len(frames))
	anyRel := false
	for i, f := range frames {
		abs[i] = f.Text
		rel[i] = paths.LibraryRel(f.Text)
		anyRel = anyRel || rel[i] != ""
	}
	set := map[string]any{"frames": abs}
	if anyRel {
		set["library_frames"] = rel
	}
	js, _ := json.Marshal(set)
	if _, err := e.Pool.Exec(ctx, `UPDATE documents SET meta = meta || $2::jsonb WHERE id=$1`, docID, string(js)); err != nil {
		return 0, err
	}
	return len(frames), nil
}

// attach puts f at the matching document's place in the library and records it; a video's keyframes are made
// again. move: f is the app's own copy (unpacked from an uploaded zip), so it is moved, not copied. The message
// is for the file's line in the import's output.
func (e *Env) attach(ctx context.Context, f string, m *docfile.Match, move bool, maxFrames int, res *fileResult) {
	target, err := docfile.Place(m.ID, m.Ref, f, move)
	if err == nil {
		err = docfile.Record(ctx, e.Pool, m.ID, m.Ref, target)
	}
	if err != nil {
		res.Status, res.Message = "failed", Trunc("could not attach it to document "+fmt.Sprint(m.ID)+": "+pyExcText(err), 400)
		return
	}
	id := m.ID
	res.Status, res.DocID, res.Title = "attached", &id, m.Title
	res.Message = "attached to an existing document: " + m.Title
	if extract.Video[extract.Suffix(target)] {
		if n, err := e.rebuildFrames(ctx, m.ID, target, m.Ref.SHA256, maxFrames); err != nil {
			res.Message += "; keyframes could not be made (" + oneLine(err) + ")"
			res.Warnings++
		} else if n > 0 {
			res.Message += fmt.Sprintf("; %d keyframe(s)", n)
		}
	}
}
