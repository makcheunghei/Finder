package app

import (
	"context"
	"errors"

	"finder.local/backend/internal/policy"
)

func (a *App) checkGrayShareRoot(ctx context.Context, share previewShare) error {
	if share.settings.ShareType != "normal" {
		return errNotFound
	}
	opened, err := a.previewSharedTarget(ctx, share, "/", policy.View)
	if errors.Is(err, errForbidden) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	return opened.target.File.Close()
}
