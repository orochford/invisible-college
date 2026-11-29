package sourcecheck

import (
	"context"
	"time"
)

// ArticleRef is an article the application holds for a URL.
type ArticleRef struct {
	ID        any // the application's key (an int document id in Dixie)
	URL       string
	Title     *string
	Summary   *string
	Published *string
	MatchedBy string // uri | canonical | alias
}

// Host is what the package needs from the application it runs in (host.Host). None of it calls a model.
type Host interface {
	Site() string
	LookupArticle(ctx context.Context, canonicalURL string, variants []string) (*ArticleRef, error)
	StoredText(ctx context.Context, a *ArticleRef) (*string, error)
	Store() Store
	Reserve(provider string) string // "" when allowed, else the reason
	Fetchers() []Fetcher
}

// JevHost is the optional model reader for jev_paraphrase; its reading never enters a verdict.
type JevHost interface {
	Jev(ctx context.Context, state *Obj, questions *Obj, useCase string) (*Obj, error)
}

// ReputationHost is the optional outlet lookup for the mbfc_reputation enricher.
type ReputationHost interface {
	Reputation(ctx context.Context, urls []string) (*Obj, error)
}

// TellsHost is the optional AI-tells scan for the ai_tells enricher.
type TellsHost interface {
	AITells(ctx context.Context, text string) (*Obj, error)
}

// Now is the clock (UTC); tests replace it.
var Now = func() time.Time { return time.Now().UTC() }

func nowISO() string { return Now().UTC().Format("2006-01-02T15:04:05Z") }
