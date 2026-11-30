package clijobs

// Job news.images: card pictures for news items whose feed gives none (internal/news/imagefetch.go), and each
// item's site logo for its tile (internal/news/tile.go). Queued by news.fetch and the news page's subscribe for
// the new items as soon as they are stored (at news.NewItemsPerRun per job, ahead of other picture work), by
// the page's "Fetch missing pictures" and once by migrations 0013/0014 for a full catch-up. A catch-up does one
// page of news.BackfillPerRun items (newest first, at a polite pace per site) and queues itself again for the
// next while items are left, behind any new items' job. Runs in a lane of its own, so it never holds up the
// scoring. Google News links are resolved to the publisher's page with resolveAggregator (the same as
// news.sightings) and the publisher's URL is kept in resolved_link.

import (
	"context"
	"encoding/json"
	"fmt"

	"dixie/internal/jobs"
	"dixie/internal/news"
)

// newsImageCache and newsIconCache are where the job keeps thumbnails and logos (tests point them at a
// temporary folder).
var (
	newsImageCache = news.DefaultImageCache
	newsIconCache  = news.DefaultIconCache
)

// NewsImagesJob is the Go executor's handler for kind news.images. Args: {"ids": [...]} for those items, or
// {"all": true} / {"backfill": true} (a catch-up: every item still without a picture, newest first, a page per
// job), or {"limit": n} (one bounded run).
func NewsImagesJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		return NewsImages(ctx, s, raw, nil)
	}
}

// NewsImages runs one news.images job; f (nil: the default fetcher) lets tests set the pace.
func NewsImages(ctx context.Context, s Setup, raw json.RawMessage, f *news.ImageFetcher) (news.ImageRun, error) {
	var args struct {
		IDs      []int64 `json:"ids"`
		Limit    int     `json:"limit"`
		All      bool    `json:"all"`
		Backfill bool    `json:"backfill"`
	}
	json.Unmarshal(raw, &args)
	all := (args.All || args.Backfill) && len(args.IDs) == 0
	limit := args.Limit
	if len(args.IDs) > 0 {
		limit = min(len(args.IDs), news.BackfillPerRun)
	}
	if all {
		limit = news.BackfillPerRun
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
	if f.Icons == nil {
		f.Icons = newsIconCache()
	}
	if f.Resolve == nil {
		f.Resolve = resolveAggregator
	}
	run, err := f.Run(ctx, s.Pool, news.ImageOpts{IDs: args.IDs, Limit: limit})
	if err != nil || run.Checked == 0 {
		return run, err
	}
	// more to do: the next page as a job of its own, so new items' pictures (queued meanwhile) go first
	again := (all && run.More) || (len(args.IDs) > 0 && run.Left)
	if again {
		prio := news.ImagesBackfillPriority
		if !all {
			prio = news.ImagesNewPriority
		}
		next := map[string]any{"all": true}
		if !all {
			next = map[string]any{"ids": args.IDs}
		}
		id, qerr := jobs.Queue{Pool: s.Pool}.EnqueueOpts(context.WithoutCancel(ctx), "news.images", next, "news.images",
			jobs.Opts{Priority: prio})
		if qerr != nil {
			return run, qerr
		}
		run.Summary += fmt.Sprintf("; the rest continue in job %d", id)
	}
	return run, nil
}
