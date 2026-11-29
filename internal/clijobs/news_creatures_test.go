package clijobs

// News scoring and sighting classification in an area with the creatures module: the creature prompts, chosen by
// Env.Creatures, with canned replies. The UAP prompts stay Python's, byte for byte.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"dixie/internal/jobs"
)

func TestNewsUAPPromptsUnchanged(t *testing.T) {
	for name, c := range map[string]struct{ text, sum string }{
		"score":    {newsScorePrompt, "cbd4365b1871803eb9407eb799c582e0c8abefdff23a09f0f797d751c2963c63"},
		"classify": {newsClassifyPrompt, "b1a534748edd23034b2f998e25db4d5ffa195e04fa35ff2d76bdce580a54f154"},
	} {
		sum := sha256.Sum256([]byte(c.text))
		if got := hex.EncodeToString(sum[:]); got != c.sum {
			t.Errorf("the UAP news %s prompt changed (sha256 %s): it must stay Python's, word for word", name, got)
		}
	}
	uap, cr := &Env{}, &Env{Creatures: true}
	if uap.newsScorePrompt() != newsScorePrompt || uap.newsClassifyPrompt() != newsClassifyPrompt {
		t.Error("an area without the creatures module must get the UAP prompts")
	}
	if cr.newsScorePrompt() == newsScorePrompt || cr.newsClassifyPrompt() == newsClassifyPrompt {
		t.Error("an area with the creatures module must get the creature prompts")
	}
	for _, p := range []string{cr.newsScorePrompt(), cr.newsClassifyPrompt()} {
		if strings.Contains(p, "UAP") || strings.Contains(p, "UFO") {
			t.Errorf("creature prompt has UAP wording: %.80s", p)
		}
	}
	if strings.Count(newsClassifyPromptCreatures, "%s") != 1 || !strings.HasSuffix(newsScorePromptCreatures, "Items:\n") {
		t.Error("the creature prompts must take the items as the UAP ones do")
	}
}

func TestNewsProcessCreatureVariant(t *testing.T) {
	d := newDB(t)
	d.exec(t, `INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://feed.example/rss', 'Wild News')`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link, summary, published) VALUES
		(1, 1, 'a', 'Hikers report tall hairy figure near Mount Hood', 'https://n.example/1', 'Two hikers saw it on Sunday.', now()),
		(2, 1, 'b', 'Council approves new parking rules', 'https://n.example/2', 'Nothing about animals.', now())`)
	fm := newFakeModel(t, d, []canned{
		{Needle: "unknown, unidentified or out-of-place animal", Reply: `{"1": {"kind": "new", "why": "a hiker sighting"},
			"2": {"kind": "none", "why": "parking"}}`},
		{Needle: "research collection on cryptozoology", Reply: `{"scores": [{"n": 1, "score": 3, "why": "a cryptid sighting"},
			{"n": 2, "score": 0, "why": "unrelated"}]}`},
	})
	env := fm.env(d, nil)
	env.Creatures = true
	args, _ := json.Marshal(map[string]any{"new_ids": []int64{1, 2}, "feeds": 1})
	if _, err := NewsProcess(context.Background(), env, args, jobs.Queue{Pool: d.Pool}); err != nil {
		t.Fatal(err)
	}
	var rel1, rel2 int
	var kind1 string
	d.Pool.QueryRow(context.Background(), `SELECT (SELECT relevance FROM rss_items WHERE id=1), (SELECT relevance FROM rss_items WHERE id=2),
		(SELECT coalesce(sighting_kind, '') FROM rss_items WHERE id=1)`).Scan(&rel1, &rel2, &kind1)
	if rel1 != 3 || rel2 != 0 || kind1 != "new" {
		t.Errorf("relevance %d/%d, kind %q", rel1, rel2, kind1)
	}
	for _, r := range fm.requests() {
		if strings.Contains(r.Prompt, "UAP") || strings.Contains(r.Prompt, "UFO") {
			t.Errorf("a creature area sent a UAP prompt: %.100s", r.Prompt)
		}
	}
	if len(fm.requests()) != 2 {
		t.Errorf("%d model calls", len(fm.requests()))
	}
}
