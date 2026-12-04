package drivemigration

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io"
	"od2gp/internal/googledrive"
	"od2gp/internal/journal"
	"od2gp/internal/staging"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type Engine struct {
	sent        atomic.Int64
	latency     atomic.Int64
	requests    atomic.Int64
	retryDelay  func(int) time.Duration
	Store       *journal.Store
	Source      Source
	Destination Destination
	Meta        *Meta
	Directory   string
	Workers     int
	Auto        bool
	Progress    io.Writer
	Wait        func(context.Context, time.Duration) error
	mu          sync.Mutex
	pause       time.Time
	idMu        sync.Mutex
	idPool      []string
}

func (e *Engine) nextTargetID(ctx context.Context) (string, error) {
	e.idMu.Lock()
	if len(e.idPool) > 0 {
		id := e.idPool[0]
		e.idPool = e.idPool[1:]
		e.idMu.Unlock()
		return id, nil
	}
	e.idMu.Unlock()
	if batcher, ok := e.Destination.(interface {
		GenerateIDs(context.Context, int) ([]string, error)
	}); ok {
		ids, err := batcher.GenerateIDs(ctx, 100)
		if err != nil {
			return "", err
		}
		e.idMu.Lock()
		e.idPool = append(e.idPool, ids[1:]...)
		e.idMu.Unlock()
		return ids[0], nil
	}
	return e.Destination.GenerateID(ctx)
}

type taskHeap []*task

func (h taskHeap) Len() int { return len(h) }
func (h taskHeap) Less(i, j int) bool {
	if h[i].n.Source.IsDir != h[j].n.Source.IsDir {
		return h[i].n.Source.IsDir
	}
	if h[i].n.Source.Size != h[j].n.Source.Size {
		return h[i].n.Source.Size < h[j].n.Source.Size
	}
	return h[i].id < h[j].id
}
func (h taskHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *taskHeap) Push(x any)   { *h = append(*h, x.(*task)) }
func (h *taskHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return item
}

func wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (e *Engine) gate(ctx context.Context) error {
	e.mu.Lock()
	pause := e.pause
	e.mu.Unlock()
	w := e.Wait
	if w == nil {
		w = wait
	}
	if d := time.Until(pause); d > 0 {
		return w(ctx, d)
	}
	return ctx.Err()
}
func (e *Engine) paused(until time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if until.After(e.pause) {
		e.pause = until
		e.Meta.PauseUntil = until
		return e.Store.Save(0, "drive-job", e.Meta)
	}
	return nil
}

type task struct {
	id int64
	n  Node
}
type result struct {
	task
	err error
}

func (e *Engine) Run(ctx context.Context) error {
	if e.Meta.Kind != Kind || !e.Meta.InventoryComplete {
		return errors.New("Drive inventory is incomplete")
	}
	if e.Workers < 1 || e.Workers > 8 {
		return errors.New("workers must be 1-8")
	}
	if e.Progress == nil {
		e.Progress = io.Discard
	}
	e.sent.Store(0)
	e.latency.Store(0)
	e.requests.Store(0)
	e.pause = e.Meta.PauseUntil
	if source, ok := e.Source.(interface {
		ConfigureRetry(func(context.Context) error, func(time.Time) error)
	}); ok {
		source.ConfigureRetry(e.gate, e.paused)
	}
	ids, err := e.Store.IDs()
	if err != nil {
		return err
	}
	nodes := map[string]*task{}
	for _, id := range ids {
		var n Node
		if err = e.Store.Load(id, &n); err != nil {
			return err
		}
		if n.State == "blocked" {
			n.State = "retry"
			n.RetryAt = time.Time{}
			if err = e.save(id, &n); err != nil {
				return err
			}
		}
		if n.State == "completed" || n.State == "skipped" {
			if err = os.Remove(e.stagePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		nodes[n.Source.Path] = &task{id, n}
	}
	known := map[string]bool{}
	for _, t := range nodes {
		known[e.stagePath(t.id)] = true
	}
	files, err := filepath.Glob(filepath.Join(e.Directory, "stage-*.bin"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if !known[f] {
			return errors.New("unrecognized staging file; intervention required")
		}
	}
	var used int64
	allocated := map[int64]int64{}
	for _, t := range nodes {
		info, err := os.Lstat(e.stagePath(t.id))
		if err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("unsafe staging file")
			}
			allocated[t.id] = info.Size()
			used += info.Size()
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if used > e.Meta.CacheBytes {
		return errors.New("saved staging exceeds cap; intervention required")
	}
	free, err := staging.Free(e.Directory)
	if err != nil {
		return err
	}
	if free < 128<<20 {
		return errors.New("insufficient local disk reserve")
	}
	capacity := min(e.Meta.CacheBytes, used+int64(free-(128<<20)))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan task)
	done := make(chan result, 8)
	var pool sync.WaitGroup
	for range 8 {
		pool.Go(func() {
			for t := range work {
				err := e.transfer(ctx, t.id, &t.n)
				done <- result{t, err}
			}
		})
	}
	active := map[int64]bool{}
	count := 0
	defer func() { cancel(); close(work); pool.Wait() }()
	tuner := NewTuner(time.Now())
	limit := e.Workers
	if e.Auto {
		limit = tuner.Limit
	}
	// Build parent->children index and ready min-heap once so scheduling stays O(N log N)
	// instead of rescanning and resorting all nodes on every completion or ticker tick.
	children := make(map[string][]*task)
	ready := &taskHeap{}
	heap.Init(ready)
	delayed := make(map[int64]*task)
	var blockedFolders []*task
	unresolved, blocked, completed := 0, 0, 0
	var confirmedBytes int64
	now := time.Now()
	enqueue := func(t *task, now time.Time) {
		if t.n.State == "completed" || t.n.State == "skipped" || t.n.State == "blocked" || active[t.id] {
			return
		}
		if t.n.Source.Path != "" {
			p := nodes[t.n.Parent]
			if p == nil || p.n.State != "completed" {
				return
			}
			t.n.ParentTarget = p.n.TargetID
		} else if t.n.ParentTarget == "" {
			t.n.ParentTarget = e.Meta.RootParentID
		}
		if now.Before(t.n.RetryAt) {
			delayed[t.id] = t
			return
		}
		delete(delayed, t.id)
		heap.Push(ready, t)
	}
	for _, t := range nodes {
		if t.n.Source.Path != "" {
			if _, ok := nodes[t.n.Parent]; !ok {
				return errors.New("journal parent missing")
			}
			children[t.n.Parent] = append(children[t.n.Parent], t)
		}
		if t.n.State == "completed" || t.n.State == "skipped" {
			completed++
			if !t.n.Source.IsDir {
				confirmedBytes += t.n.Source.Size
			}
			continue
		}
		unresolved++
		if t.n.State == "blocked" {
			blocked++
			if t.n.Source.IsDir {
				blockedFolders = append(blockedFolders, t)
			}
			continue
		}
		enqueue(t, now)
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	started := time.Now()
	lastPrint := time.Time{}
	lastMetrics := started
	for {
		if err := ctx.Err(); err != nil {
			for count > 0 {
				<-done
				count--
			}
			return err
		}
		if unresolved == 0 {
			return nil
		}
		now = time.Now()
		for id, t := range delayed {
			if !now.Before(t.n.RetryAt) {
				delete(delayed, id)
				heap.Push(ready, t)
			}
		}
		dispatched := false
		var deferred []*task
		for count < limit && ready.Len() > 0 {
			e.mu.Lock()
			paused := time.Now().Before(e.pause)
			e.mu.Unlock()
			if paused {
				break
			}
			t := heap.Pop(ready).(*task)
			if t.n.State == "completed" || t.n.State == "skipped" || t.n.State == "blocked" || active[t.id] {
				continue
			}
			required := int64(0)
			if !t.n.Source.IsDir {
				required = staging.Required(t.n.Source.Size)
			}
			extra := max(int64(0), required-allocated[t.id])
			if extra > capacity-used {
				deferred = append(deferred, t)
				continue
			}
			used += extra
			allocated[t.id] += extra
			active[t.id] = true
			count++
			work <- *t
			dispatched = true
		}
		for _, t := range deferred {
			heap.Push(ready, t)
		}
		if blocked > 0 && count == 0 && ready.Len() == 0 && len(delayed) == 0 && blocked == unresolved {
			return fmt.Errorf("%d items require intervention; progress retained", blocked)
		}
		if !dispatched && count == 0 && ready.Len() > 0 {
			e.mu.Lock()
			paused := time.Now().Before(e.pause)
			e.mu.Unlock()
			if !paused && len(delayed) == 0 {
				return errors.New("retained staging prevents progress; intervention required")
			}
		}
		if count == 0 && len(blockedFolders) > 0 { // Mark descendants of blocked parents explicitly, without stopping independent delayed tasks.
			changed := false
			queue := blockedFolders
			blockedFolders = nil
			for len(queue) > 0 {
				parent := queue[0]
				queue = queue[1:]
				for _, child := range children[parent.n.Source.Path] {
					if child.n.State == "completed" || child.n.State == "skipped" || child.n.State == "blocked" {
						continue
					}
					child.n.State = "blocked"
					child.n.Reason = "parent requires intervention"
					delete(delayed, child.id)
					if err = e.save(child.id, &child.n); err != nil {
						return err
					}
					blocked++
					changed = true
					if child.n.Source.IsDir {
						queue = append(queue, child)
					}
				}
			}
			if changed {
				continue
			}
		}
		select {
		case r := <-done:
			count--
			delete(active, r.id)
			t := nodes[r.n.Source.Path]
			t.n = r.n
			if r.err != nil {
				var api *googledrive.Error
				var temporary interface{ SourceTemporary() bool }
				var sourcePause interface{ RetryTime() time.Time }
				retry := errors.As(r.err, &api) && api.Temporary() || errors.As(r.err, &temporary) && temporary.SourceTemporary() || errors.As(r.err, &sourcePause)
				if errors.Is(r.err, context.Canceled) {
					return r.err
				}
				t.n.Reason = r.err.Error()
				if retry {
					t.n.State = "retry"
					t.n.Attempts++
					delay := time.Second * time.Duration(1<<min(t.n.Attempts, 8))
					if api != nil && api.Code != 0 {
						delay = max(delay, 30*time.Second)
					}
					delay = min(delay, 5*time.Minute)
					if e.retryDelay != nil {
						delay = e.retryDelay(t.n.Attempts)
					}
					t.n.RetryAt = time.Now().Add(delay)
					if sourcePause != nil && sourcePause.RetryTime().After(t.n.RetryAt) {
						t.n.RetryAt = sourcePause.RetryTime()
					}
					if api != nil && api.RetryAt.After(t.n.RetryAt) {
						t.n.RetryAt = api.RetryAt
					}
					if api != nil && (api.Code == 429 || api.Reason == "rateLimitExceeded" || api.Reason == "userRateLimitExceeded" || api.Reason == "dailyLimitExceeded") {
						if err = e.paused(t.n.RetryAt); err != nil {
							return err
						}
					}
				} else {
					t.n.State = "blocked"
					blocked++
					if t.n.Source.IsDir {
						blockedFolders = append(blockedFolders, t)
					}
				}
				if e.Auto {
					var reason string
					limit, reason = tuner.Observe(time.Now(), 0, false, true)
					if reason != "" {
						fmt.Fprintf(e.Progress, "Auto-workers: %d (%s)\n", limit, reason)
					}
				}
				fmt.Fprintf(e.Progress, "%q: %s; state=%s, retry=%s\n", t.n.Source.Path, t.n.Reason, t.n.State, t.n.RetryAt.Format(time.RFC3339))
				if err = e.save(t.id, &t.n); err != nil {
					return err
				}
				if t.n.State == "retry" {
					enqueue(t, time.Now())
				}
				if api != nil && (api.Code == 401 || api.Code == 403 && (api.Reason == "storageQuotaExceeded" || api.Reason == "insufficientPermissions")) {
					return r.err
				}
				var reconnect interface{ RequireReconnect() bool }
				if errors.As(r.err, &reconnect) && reconnect.RequireReconnect() {
					return r.err
				}
			} else {
				used -= allocated[t.id]
				delete(allocated, t.id)
				unresolved--
				completed++
				if !t.n.Source.IsDir {
					confirmedBytes += t.n.Source.Size
				} else {
					now := time.Now()
					for _, child := range children[t.n.Source.Path] {
						enqueue(child, now)
					}
				}
			}
		case <-ticker.C:
			now := time.Now()
			seconds := max(0.001, now.Sub(lastMetrics).Seconds())
			lastMetrics = now
			transferred := e.sent.Swap(0)
			duration := time.Duration(e.latency.Swap(0))
			requests := int(e.requests.Swap(0))
			e.mu.Lock()
			recovering := e.pause.After(now)
			e.mu.Unlock()
			next := time.Time{}
			if recovering {
				e.mu.Lock()
				next = e.pause
				e.mu.Unlock()
			}
			for _, t := range delayed {
				if t.n.RetryAt.After(now) {
					recovering = true
					if !next.After(now) || t.n.RetryAt.Before(next) {
						next = t.n.RetryAt
					}
				}
			}
			if e.Auto {
				pressure := used >= capacity && count < limit
				var reason string
				limit, reason = tuner.ObserveTransfer(now, transferred, duration, requests, pressure, recovering)
				if reason != "" {
					fmt.Fprintf(e.Progress, "Auto-workers: %d (%s)\n", limit, reason)
				}
			}
			waiting := time.Duration(0)
			if next.After(now) {
				waiting = next.Sub(now).Round(time.Second)
			}
			mode := "fixed"
			if e.Auto {
				mode = "auto"
			}
			fmt.Fprintf(e.Progress, "Drive metrics: w:%d/%d(%s) %.1fMiB/s cache:%.1f/%.1fGiB wait:%s\n", count, limit, mode, float64(transferred)/seconds/(1<<20), float64(used)/(1<<30), float64(capacity)/(1<<30), waiting)
			if time.Since(lastPrint) > 10*time.Second {
				fmt.Fprintf(e.Progress, "Drive progress: %d/%d entries, remaining %d, %.2f GiB confirmed, workers %d/%d, elapsed %s\n", completed, len(nodes), unresolved, float64(confirmedBytes)/(1<<30), count, limit, time.Since(started).Round(time.Second))
				lastPrint = time.Now()
			}
		case <-ctx.Done():
		}
	}
}
