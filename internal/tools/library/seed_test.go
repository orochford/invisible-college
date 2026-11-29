package library

import (
	"testing"

	"dixie/internal/rag"
)

// seedLibrary fills a test database with collections, documents, pages, chunks (with the fake worker's
// embeddings) and annotations.
func seedLibrary(t *testing.T, d *tdb) {
	t.Helper()
	d.exec(t, `INSERT INTO collections(id, name, slug, kind, description, settings) VALUES
		(1, 'UFO books', 'ufo-books', 'books', 'Books on the shelf', '{"ocr": "auto", "vision": false, "pages": 40}'),
		(2, 'PURSUE releases', 'pursue-releases', 'records', '', '{}'),
		(3, 'Empty one', 'empty-one', 'research', '', '{}')`)
	d.exec(t, `SELECT setval('collections_id_seq', 10)`)
	docs := []struct {
		id                               int64
		title, source, kind, author, pub string
		tags                             []string
		coll                             any
		meta                             string
		pages                            [][2]string
	}{
		{1, "The UFO Experience", "/lib/hynek.pdf", "pdf", "J. Allen Hynek", "1972-05-01", []string{"books", "hynek"}, 1,
			`{"size": 123456}`, [][2]string{{"i", "Preface. The study of UFOs is a serious matter."},
				{"1", "Chapter One. Close encounters of the first kind are sightings at close range."},
				{"2", "Close encounters of the second kind leave physical traces such as burned ground."},
				{"3", "The third kind: occupants are reported. Hynek named the scale in 1972."}}},
		{2, "Memo on Budapest disc", "/lib/memo.pdf", "pdf", "", "1962", []string{"records"}, 2, `{"size": 2048, "media": {"duration": 3725.5}}`,
			[][2]string{{"1", "MEMORANDUM FOR THE RECORD\nSUBJECT: Unidentified flying objects observed over Budapest.\nTwo witnesses saw a bright disc."}}},
		{3, "Field notes", "note://Field notes", "note", "", "", nil, nil, `{}`,
			[][2]string{{"1", "Grusch testified to the House Oversight Committee in July 2023."}}},
		{4, "Ruppelt report", "https://example.org/ruppelt", "web", "Edward Ruppelt", "1956-01-01T00:00:00", []string{"web", "blue-book"}, 2, `{}`,
			[][2]string{{"1", "Project Blue Book collected reports.\r\nRuppelt coined the term UFO."}, {"A-1", "Appendix A lists cases."}}},
	}
	for _, x := range docs {
		var author, pub any
		if x.author != "" {
			author = x.author
		}
		if x.pub != "" {
			pub = x.pub
		}
		tags := x.tags
		if tags == nil {
			tags = []string{}
		}
		d.exec(t, `INSERT INTO documents(id, title, source, tags, created_by, kind, author, published, meta, collection_id, updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10, '2026-03-0`+string(rune('0'+x.id))+` 12:00:00+00')`,
			x.id, x.title, x.source, tags, map[bool]any{true: "dixie", false: nil}[x.id == 3], x.kind, author, pub, x.meta, x.coll)
		for i, p := range x.pages {
			d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES($1,$2,$3,$4)`, x.id, i, p[0], p[1])
			d.exec(t, `INSERT INTO chunks(document_id, idx, content, embedding, page_idx) VALUES($1,$2,$3,$4::text::vector,$5)`,
				x.id, i, p[1], rag.VectorLiteral(fakeVector(p[1])), i)
		}
	}
	// a document without pages (chunks only)
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta, updated_at) VALUES(5, 'Old chunks only', 'old://x', '{}', 'text', '{}', '2025-12-31 23:30:00+00')`)
	d.exec(t, `INSERT INTO chunks(document_id, idx, content, embedding) VALUES(5, 0, 'first part', $1::text::vector), (5, 1, 'second part', $2::text::vector)`,
		rag.VectorLiteral(fakeVector("first part")), rag.VectorLiteral(fakeVector("second part")))
	d.exec(t, `SELECT setval('documents_id_seq', 100)`)
	anns := []struct {
		doc, page             int64
		quote, note, kind, by string
		tags                  []string
	}{
		{1, 1, "Close encounters of the first kind", "the scale starts here", "highlight", "you", []string{"scale"}},
		{1, 3, "occupants are reported", "", "question", "dixie", nil},
		{2, 0, "bright disc", "check the date", "note", "you", []string{"budapest", "disc"}},
		{4, 1, "Appendix A", "", "highlight", "you", nil},
	}
	for _, a := range anns {
		tags := a.tags
		if tags == nil {
			tags = []string{}
		}
		d.exec(t, `INSERT INTO annotations(document_id, page_idx, start_offset, end_offset, quote, note, kind, tags, created_by, embedding)
			VALUES($1,$2,0,$3,$4,$5,$6,$7,$8,$9::text::vector)`, a.doc, a.page, len(a.quote), a.quote, a.note, a.kind, tags, a.by,
			rag.VectorLiteral(fakeVector(a.quote+"\n"+a.note)))
	}
	d.exec(t, `INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools) VALUES
		('researcher', 'small', 'You research things carefully and cite every source you use, always, with page numbers where there are page numbers, and you never make up a quote or a citation. Long prompt.', 0.3, true, '{search_knowledge,read_pages}')`)
}
