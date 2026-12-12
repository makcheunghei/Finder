package app

import (
	"context"
	"errors"
	"time"

	"finder.local/backend/internal/trash"
)

const retentionInterval = 5 * time.Second

func (a *App) runRetention(ctx context.Context) {
	ticker := time.NewTicker(retentionInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := a.sweepRetention(ctx, time.Now()); err != nil && ctx.Err() == nil {
			a.log.Printf("trash retention reconciliation: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) sweepRetention(ctx context.Context, now time.Time) error {
	// Retention owns its clock. A sweep uses one instant for both candidate
	// selection and the expiration policy check inside the writer transaction.
	service := trash.Service{DB: a.db, Sources: a.sources, Now: func() time.Time { return now }}
	recoveryErr := service.RecoverCleanup(ctx)
	for _, name := range a.sourceNames {
		if a.sources[name].ReadOnly {
			continue
		}
		if err := service.Expire(ctx, name, now); err != nil && ctx.Err() == nil {
			a.log.Printf("expire trash on %q: %v", name, err)
		}
	}
	return errors.Join(recoveryErr, ctx.Err())
}
