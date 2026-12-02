package app

import (
	"context"
	"time"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const defaultRecordMaintenanceTimeout = 5 * time.Second

func maintainRecords(parent context.Context, recorder *routing.Recorder, timeout time.Duration, prune func(context.Context) error) {
	if parent.Err() != nil {
		return
	}
	if timeout <= 0 {
		timeout = defaultRecordMaintenanceTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	err := prune(ctx)
	// Stopping the instance is not a storage failure.
	if parent.Err() == nil {
		recorder.ObserveMaintenance(ctx, err)
	}
}
