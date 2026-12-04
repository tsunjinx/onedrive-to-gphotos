package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"od2gp/internal/googlephotos"
)

// WaitForVideos checks saved processing items until all reach a terminal state.
// Run must succeed first; this does not automatically retry interrupted uploads.
func (e *Engine) WaitForVideos(ctx context.Context, meta *Meta) error {
	return e.waitForVideos(ctx, meta, waitContext)
}

func (e *Engine) waitForVideos(ctx context.Context, meta *Meta, wait func(context.Context, time.Duration) error) error {
	for delay := 30 * time.Second; ; delay = min(delay*2, 5*time.Minute) {
		if err := ctx.Err(); err != nil {
			return err
		}
		counts, err := e.Store.StateCounts()
		if err != nil {
			return err
		}
		pending := counts["processing"]
		if pending == 0 {
			return nil
		}
		fmt.Fprintf(e.Progress, "%d videos still processing; checking again in %s. Ctrl+C saves progress and exits.\n", pending, delay)
		if err := wait(ctx, delay); err != nil {
			return err
		}
		if err := e.pollProcessing(ctx, meta); err != nil {
			return err
		}
	}
}

func (e *Engine) pollProcessing(ctx context.Context, meta *Meta) error {
	type procItem struct {
		id   int64
		item Item
	}
	var items []procItem
	if err := e.Store.LoadRecords("processing", func(id int64, _ string, plain []byte) error {
		var item Item
		if err := json.Unmarshal(plain, &item); err != nil {
			return err
		}
		items = append(items, procItem{id: id, item: item})
		return nil
	}); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	batcher, canBatch := e.Photos.(interface {
		BatchGet(context.Context, []string) (map[string]googlephotos.Media, error)
	})
	if canBatch && len(items) > 1 {
		for start := 0; start < len(items); start += 50 {
			end := min(start+50, len(items))
			chunk := items[start:end]
			mediaIDs := make([]string, 0, len(chunk))
			for _, p := range chunk {
				if p.item.MediaID != "" {
					mediaIDs = append(mediaIDs, p.item.MediaID)
				}
			}
			if len(mediaIDs) > 0 {
				if found, err := batcher.BatchGet(ctx, mediaIDs); err == nil {
					for i := range chunk {
						m, ok := found[chunk[i].item.MediaID]
						if !ok || m.Metadata.Video == nil {
							continue
						}
						switch m.Metadata.Video.Status {
						case "READY":
							chunk[i].item.State = "completed"
							chunk[i].item.Reason = ""
						case "FAILED":
							chunk[i].item.State = "processing_failed"
							chunk[i].item.Reason = "Google could not process this video"
						default:
							continue
						}
						if err := e.Store.Save(chunk[i].id, chunk[i].item.State, &chunk[i].item); err != nil {
							return err
						}
					}
					continue
				}
			}
			for i := range chunk {
				if err := e.transferWithRetries(ctx, meta, chunk[i].id, &chunk[i].item); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i := range items {
		if err := e.transferWithRetries(ctx, meta, items[i].id, &items[i].item); err != nil {
			return err
		}
	}
	return nil
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
