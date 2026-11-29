package library

import "testing"

func TestKnowledgeParity(t *testing.T) {
	d := newDB(t)
	seedLibrary(t, d)
	calls := []tcall{
		call("list_annotations", ""),
		call("list_annotations", `{"document_id": 1}`),
		call("list_annotations", `{"tag": "#Disc", "limit": 0}`),
		call("list_annotations", `{"kind": "question"}`),
		call("list_annotations", `{"document_id": 3}`),
		call("search_annotations", `{"query": "bright disc\ncheck the date"}`),
		call("search_annotations", `{"query": "scale", "document_id": 1, "top_k": 1}`),
		call("search_knowledge", `{"query": "close encounters kind"}`),
		call("search_knowledge", `{"query": "Budapest disc", "top_k": 2, "tags": ["records"]}`),
		call("search_knowledge", `{"query": "Ruppelt", "collections": ["PURSUE releases"]}`),
		call("search_knowledge", `{"query": "Ruppelt", "collections": ["*"]}`),
		call("search_knowledge", `{"query": "Ruppelt", "collections": ["nope"]}`),
		call("search_knowledge", `{"query": "anything", "document_id": 3}`),
		call("search_knowledge", `{"query": "zzz", "tags": ["no-such-tag"]}`),
		call("search_knowledge", `{"query": "Grusch"}`, 1),
		call("search_knowledge", `{}`),
	}
	gol := goTools(t, d, calls)
	py := pyTools(t, d, calls, "")
	same(t, calls, py, gol)
}

func TestKnowledgeWritesParity(t *testing.T) {
	calls := []tcall{
		call("annotate", `{"document_id": 1, "quote": "physical traces", "note": "traces!", "tags": ["Evidence", "evidence"]}`),
		call("annotate", `{"document_id": 1, "quote": "CLOSE   encounters\nof the THIRD", "kind": "question", "page": 4}`),
		call("annotate", `{"document_id": 1, "quote": "hynek named", "page": 4}`),
		call("annotate", `{"document_id": 1, "quote": "not in the text"}`),
		call("annotate", `{"document_id": 99, "quote": "x"}`),
		call("annotate", `{"document_id": 4, "quote": "Ruppelt coined"}`),
		call("update_annotation", `{"annotation_id": 1, "note": "new note", "add_tags": ["A b"], "remove_tags": ["scale"]}`),
		call("update_annotation", `{"annotation_id": 2, "kind": "note"}`),
		call("update_annotation", `{"annotation_id": 99}`),
		call("delete_annotation", `{"annotation_id": 3}`),
		call("delete_annotation", `{"annotation_id": 3}`),
		call("list_annotations", ""),
		call("search_annotations", `{"query": "traces"}`),
		call("save_note", `{"title": "Finding", "text": "  Hynek and Ruppelt both worked on Blue Book.  ", "tags": ["osint", "Finding"]}`),
		call("save_note", `{"title": "Finding", "text": "Replaced text.", "tags": ["extra"]}`),
		call("save_note", `{"title": "Empty", "text": "   "}`),
		call("update_document", `{"document_id": 3, "title": "Renamed notes", "add_tags": ["New Tag"], "remove_tags": ["nothing"]}`),
		call("update_document", `{"document_id": 2, "text": "Completely new text for the memo."}`),
		call("update_document", `{"document_id": 2, "text": "   "}`),
		call("update_document", `{"document_id": 99}`),
		call("read_pages", `{"document_id": 2}`),
		call("list_documents", ""),
	}
	dp, dg := newDB(t), newDB(t)
	seedLibrary(t, dp)
	seedLibrary(t, dg)
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, document_id, page_idx, start_offset, end_offset, quote, note, kind, tags, created_by, embedding::text FROM annotations ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, title, source, tags, created_by, kind, collection_id FROM documents ORDER BY id", dp, dg)
	sameRows(t, "SELECT document_id, idx, content, embedding::text, page_idx FROM chunks ORDER BY document_id, idx", dp, dg)
	sameRows(t, "SELECT document_id, idx, label, text FROM doc_pages ORDER BY document_id, idx", dp, dg)
	sameRows(t, "SELECT model, kind, prompt_tokens FROM llm_usage ORDER BY id", dp, dg)
}
