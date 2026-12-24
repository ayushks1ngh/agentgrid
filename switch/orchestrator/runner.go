package orchestrator

import (
	"context"
	"log/slog"
	"time"
)

// RunResumer sweeps for stuck transactions every interval until ctx ends.
// minAge keeps it from racing the request that is still running Pay. Anything
// left in a mid-Pay state for abandonAge or more is taken over, because its Pay
// died with its process (see RecoverAbandoned); abandonAge must be far above
// the longest a Pay can take.
func (o *Orchestrator) RunResumer(ctx context.Context, interval, minAge, abandonAge time.Duration, limit int, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// A pass looks at up to limit payments; keep going while it was full, so a
			// backlog after an outage clears in one tick instead of limit per tick.
			var moved int
			var err error
			for pass := 0; pass < 20; pass++ {
				processed, m, e := o.ResumeStuckN(ctx, minAge, limit)
				moved += m
				if e != nil {
					err = e
				}
				if processed < limit || ctx.Err() != nil {
					break
				}
			}
			switch {
			case err != nil:
				log.Warn("resume sweep", "moved", moved, "err", err.Error())
			case moved > 0:
				log.Info("resume sweep", "moved", moved)
			}
			taken, err := o.RecoverAbandoned(ctx, abandonAge, limit)
			switch {
			case err != nil:
				log.Warn("recover abandoned", "taken", taken, "err", err.Error())
			case taken > 0:
				log.Warn("took over transactions whose switch process died mid-payment", "taken", taken)
			}
		}
	}
}
