package news

import (
	"context"

	"dixie/internal/jobs"
)

// Priorities of news.images jobs (lower runs first): new items' pictures before anything else in the lane, a
// catch-up's next page after everything else.
const (
	ImagesNewPriority      = 50
	ImagesBackfillPriority = 150
)

// QueueImages queues pictures for newly stored items right away, in jobs of NewItemsPerRun, ahead of any
// catch-up page (every new item, however many: none is left for a later backfill).
func QueueImages(ctx context.Context, q jobs.Queue, ids []int64, by string) error {
	for len(ids) > 0 {
		n := min(len(ids), NewItemsPerRun)
		if _, err := q.EnqueueOpts(ctx, "news.images", map[string]any{"ids": ids[:n]}, by,
			jobs.Opts{Priority: ImagesNewPriority}); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}
