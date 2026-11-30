package clijobs

// Job news.images: card pictures for news items whose feed gives none (internal/news/imagefetch.go). Queued by
// news.fetch and the news page's subscribe for the new items (at most news.NewItemsPerRun), by the page's
// "Fetch missing pictures" and once by migration 0013 for the newest items (news.BackfillPerRun). Runs in a lane
// of its own, so it never holds up the scoring. Google News links are resolved to the publisher's page with
// resolveAggregator (the same as news.sightings) and the publisher's URL is kept in resolved_link.

import (
	"context"
	"encoding/json"

	"dixie/internal/jobs"
	"dixie/internal/news"
)

// newsImageCache is where the job keeps thumbnails (tests point it at a temporary folder).
var newsImageCache = news.DefaultImageCache

// NewsImagesJob is the Go executor's handler for kind news.images. Args: {"ids": [...]} for those items, or
// {"limit": n} (a backfill: any items still without a picture, newest first); limit is capped.
func NewsImagesJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		return NewsImages(ctx, s, raw, nil)
	}
}

// NewsImages runs one news.images job; f (nil: the default fetcher) lets tests set the pace.
func NewsImages(ctx context.Context, s Setup, raw json.RawMessage, f *news.ImageFetcher) (news.ImageRun, error) {
	var args struct {
		IDs   []int64 `json:"ids"`
		Limit int     `json:"limit"`
	}
	json.Unmarshal(raw, &args)
	limit := args.Limit
	if len(args.IDs) > 0 {
		limit = min(len(args.IDs), news.NewItemsPerRun*2)
	}
	if limit <= 0 {
		limit = news.NewItemsPerRun
	}
	limit = min(limit, news.BackfillPerRun)
	if f == nil {
		f = &news.ImageFetcher{}
	}
	if f.Cache.Dir == "" {
		f.Cache = newsImageCache()
	}
	if f.Resolve == nil {
		f.Resolve = resolveAggregator
	}
	return f.Run(ctx, s.Pool, news.ImageOpts{IDs: args.IDs, Limit: limit})
}
