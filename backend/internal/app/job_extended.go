package app

import (
	"context"
	"slices"

	"finder.local/backend/internal/jobs"
)

func isPurgeJob(kind string) bool {
	return kind == "purge" || kind == "empty"
}

func validateJobEnvelope(input jobs.Request) error {
	if len(input.Items) > 10000 || input.Source != "" && input.Kind != "empty" ||
		input.AutoName && input.Kind != "mkdir" && input.Kind != "create" && input.Kind != "archive" && input.Kind != "extract" ||
		input.Confirmed != isPurgeJob(input.Kind) {
		return errJobInput
	}
	switch input.Kind {
	case "empty":
		if len(input.Items) != 0 {
			return errJobInput
		}
	case "purge":
		if len(input.Items) == 0 {
			return errJobInput
		}
		for _, item := range input.Items {
			if item.TrashID == "" || item.FromSource != "" || item.FromPath != "" || item.ToSource != "" ||
				item.ToPath != "" || item.ArchiveFormat != "" || item.ConflictPolicy != "" || item.Alias != "" ||
				item.Tag != "" || len(item.Paths) > 0 || item.Enabled != nil || item.Size != nil || item.Directory != nil || item.ExistingDirectory {
				return errJobInput
			}
		}
	default:
		if len(input.Items) == 0 && input.UndoJob == "" {
			return errJobInput
		}
	}
	return nil
}

func (a *App) startRetentionWorker() {
	if !slices.ContainsFunc(a.sourceNames, func(name string) bool { return !a.sources[name].ReadOnly }) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.stopRetention = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		a.runRetention(ctx)
	}()
}
