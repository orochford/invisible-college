package dossierchat

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Target says which dossier to add to: an existing one by slug, or a new chat-only one with this title.
type Target struct {
	Slug     string
	NewTitle string
}

// Added is what Add did.
type Added struct {
	Slug, Label string
	IDs         []int64
	Created     bool  // a new chat-only dossier
	Refresh     error // the files or the library copy could not be rewritten (the attachments are stored)
}

// ErrNoDossier: the slug names no dossier of this area.
var ErrNoDossier = errors.New("no such dossier")

// Add files frozen answers into a dossier: each is checked (RunCheck) and stored with the note and who added it,
// then the dossier's files and library document are rewritten.
func Add(ctx context.Context, env Env, to Target, atts []*Attachment, note, by string, co CheckOpts) (*Added, error) {
	if len(atts) == 0 {
		return nil, errors.New("nothing to add: the conversation has no answer yet")
	}
	res := &Added{}
	if strings.TrimSpace(to.NewTitle) != "" {
		slug, err := CreateChatOnly(env.Workspace, to.NewTitle)
		if err != nil {
			return nil, err
		}
		res.Slug, res.Created = slug, true
	} else {
		if _, ok := ReadDossier(env.Workspace, to.Slug); !ok {
			return nil, ErrNoDossier
		}
		res.Slug = to.Slug
	}
	d, _ := ReadDossier(env.Workspace, res.Slug)
	res.Label = d.Label
	if by == "" {
		by = "you"
	}
	note = strings.TrimSpace(note)
	if r := []rune(note); len(r) > 4000 {
		note = string(r[:4000])
	}
	co.By = by
	for _, a := range atts {
		a.Slug, a.Note, a.AddedBy = res.Slug, note, by
		a.Check = RunCheck(ctx, env.Pool, a.Citations, co)
		if err := Insert(ctx, env.Pool, a); err != nil {
			if res.Created && len(res.IDs) == 0 {
				os.Remove(filepath.Join(Dir(env.Workspace), res.Slug+".json"))
			}
			return nil, err
		}
		res.IDs = append(res.IDs, a.ID)
	}
	if env.By == "" {
		env.By = by
	}
	res.Refresh = DoRefresh(ctx, env, res.Slug)
	return res, nil
}
