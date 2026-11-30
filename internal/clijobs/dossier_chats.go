package clijobs

// The chat answers filed into a dossier (internal/dossierchat): the build appends their section to the dossier's
// files and library document (dosBuild), and dosRefresh rewrites those without a build when the attachments
// change: the .md is its generated part plus the section, the .html is made from that .md as the build makes it,
// the .json keeps the build's keys with "chats" last, and the library document is ingested again (re-chunked
// and embedded) under the same source key, so search finds what was added.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dixie/internal/dossierchat"
	"dixie/internal/extract"
)

func init() {
	dossierchat.Refresh = func(ctx context.Context, d dossierchat.Env, slug string) error {
		env := &Env{Pool: d.Pool, Workspace: d.Workspace, Embed: d.Models, WorkerURL: d.Worker}
		by := d.By
		if by == "" {
			by = "web"
		}
		return env.dosRefresh(ctx, slug, by)
	}
}

// dosOrdered parses a JSON value keeping object key order (jdict), numbers as int64 or float64.
func dosOrdered(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var val func() (any, error)
	val = func() (any, error) {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch x := t.(type) {
		case json.Delim:
			switch x {
			case '{':
				out := jdict{}
				for d.More() {
					k, err := d.Token()
					if err != nil {
						return nil, err
					}
					v, err := val()
					if err != nil {
						return nil, err
					}
					out = append(out, jkv{k.(string), v})
				}
				_, err := d.Token()
				return out, err
			case '[':
				out := []any{}
				for d.More() {
					v, err := val()
					if err != nil {
						return nil, err
					}
					out = append(out, v)
				}
				_, err := d.Token()
				return out, err
			}
		case json.Number:
			if i, err := x.Int64(); err == nil {
				return i, nil
			}
			f, err := x.Float64()
			return f, err
		}
		return t, nil
	}
	v, err := val()
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trailing data")
	}
	return v, nil
}

// dosPlain is a parsed value as plain Go maps (for the library document's meta).
func dosPlain(v any) any {
	switch x := v.(type) {
	case jdict:
		m := map[string]any{}
		for _, kv := range x {
			m[kv.K] = dosPlain(kv.V)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = dosPlain(e)
		}
		return out
	}
	return v
}

// dosChatsJSON is dossierchat.JSON as the dumper takes it.
func dosChatsJSON(atts []*dossierchat.Attachment) []any {
	var conv func(v any) any
	conv = func(v any) any {
		switch x := v.(type) {
		case [][2]any:
			d := jdict{}
			for _, kv := range x {
				d = append(d, jkv{kv[0].(string), conv(kv[1])})
			}
			return d
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = conv(e)
			}
			return out
		}
		return v
	}
	out := []any{}
	for _, o := range dossierchat.JSON(atts) {
		out = append(out, conv(o))
	}
	return out
}

// dosItemsJSON is dossierchat.ItemsJSON as the dumper takes it.
func dosItemsJSON(items []*dossierchat.Item) []any {
	out := []any{}
	for _, o := range dossierchat.ItemsJSON(items) {
		d := jdict{}
		for _, kv := range o {
			v := kv[1]
			if l, ok := v.([]any); ok {
				v = l
			}
			d = append(d, jkv{kv[0].(string), v})
		}
		out = append(out, d)
	}
	return out
}

// dosWithChats is the .json meta with the items added by hand as "items" and the attachments as "chats", last
// (none: the key is left out).
func dosWithChats(meta jdict, atts []*dossierchat.Attachment, items ...*dossierchat.Item) jdict {
	out := jdict{}
	for _, kv := range meta {
		if kv.K != "chats" && kv.K != "items" {
			out = append(out, kv)
		}
	}
	if len(items) > 0 {
		out = append(out, jkv{"items", dosItemsJSON(items)})
	}
	if len(atts) > 0 {
		out = append(out, jkv{"chats", dosChatsJSON(atts)})
	}
	return out
}

func dosHTMLFile(label, md string) string {
	return strings.Replace(strings.Replace(dosHTMLPage, "{title}", dosHTMLEscape("Dossier: "+label), 1), "{body}",
		dosMarkdownToHTML(md), 1)
}

// dosRefresh rewrites dossier slug's files and library document from its attachments.
func (e *Env) dosRefresh(ctx context.Context, slug, createdBy string) error {
	if !dossierchat.ValidSlug(slug) {
		return fmt.Errorf("no such dossier")
	}
	dir := filepath.Join(e.Workspace, "dossiers")
	jpath := filepath.Join(dir, slug+".json")
	raw, err := os.ReadFile(jpath)
	if err != nil {
		return fmt.Errorf("no such dossier")
	}
	v, err := dosOrdered(raw)
	if err != nil {
		return fmt.Errorf("dossier %s: %v", slug, err)
	}
	meta, ok := v.(jdict)
	if !ok {
		return fmt.Errorf("dossier %s: its .json is not an object", slug)
	}
	str := func(k string) string {
		x, _ := meta.get(k)
		s, _ := x.(string)
		return s
	}
	label := str("label")
	if label == "" {
		label = slug
	}
	chatOnly, _ := meta.get("chat_only")
	mdPath := filepath.Join(dir, slug+".md")
	var base string
	if b, err := os.ReadFile(mdPath); err == nil {
		base = dossierchat.Base(string(b))
	}
	if strings.TrimSpace(base) == "" && chatOnly == true {
		base = dossierchat.ChatOnlyMarkdown(label, str("made"))
	}
	extra, items, atts, err := dossierchat.Appendix(ctx, e.Pool, slug)
	if err != nil {
		return err
	}
	md := base + extra
	if err := os.WriteFile(mdPath, []byte(md), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, slug+".html"), []byte(dosHTMLFile(label, md)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(jpath, []byte(dosASCIIJSON(pyDumpIndent(dosWithChats(meta, atts, items...), 1))), 0o644); err != nil {
		return err
	}
	// the library document, as the build ingests it
	coll, err := e.dosEnsureCollection(ctx)
	if err != nil {
		return err
	}
	srcMeta := map[string]any{"dossier": slug}
	for _, k := range []string{"query", "event_ids", "check"} {
		if x, ok := meta.get(k); ok {
			srcMeta[k] = dosPlain(x)
		}
	}
	if chatOnly == true {
		srcMeta["chat_only"] = true
	}
	srcMeta["chats"] = int64(len(atts))
	if len(items) > 0 {
		srcMeta["items"] = int64(len(items))
	}
	published := dosNow().Format(time.DateOnly)
	if m := str("made"); len(m) >= 10 {
		published = m[:10]
	}
	src := &extract.Source{Title: "Dossier: " + label, Kind: "report", Pages: []extract.Page{{Label: "dossier", Text: md}},
		Published: published, Meta: srcMeta}
	_, _, err = e.ingestSource(ctx, src, "dossier:"+slug, []string{"dossier"}, createdBy, &coll)
	return err
}
