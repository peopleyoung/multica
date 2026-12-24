package scheduler

import (
	"context"
	"time"
)

type DataOperationReconciler interface {
	Tick(context.Context) (int, error)
}

type AnnotationReleasePreparationReconciler interface {
	TickReleasePreparation(context.Context) (int, error)
}

func DataOperationJob(service DataOperationReconciler) JobSpec {
	return JobSpec{
		Name:              "data_operation_reconcile",
		Cadence:           15 * time.Second,
		CatchUpMode:       CatchUpLatestOnly,
		CatchUpWindow:     time.Hour,
		RunTimeout:        2*time.Hour + 5*time.Minute,
		StaleTimeout:      2*time.Hour + 10*time.Minute,
		HeartbeatInterval: 15 * time.Second,
		AllowStaleReentry: true,
		MaxAttempts:       1,
		Scopes:            StaticScopes(ScopeGlobal),
		Handler: func(ctx context.Context, _ HandlerInput) (HandlerResult, error) {
			count, err := service.Tick(ctx)
			return HandlerResult{RowsAffected: int64(count)}, err
		},
	}
}

func AnnotationReleasePreparationJob(service AnnotationReleasePreparationReconciler) JobSpec {
	return JobSpec{
		Name:              "annotation_release_prepare",
		Cadence:           15 * time.Second,
		CatchUpMode:       CatchUpLatestOnly,
		CatchUpWindow:     time.Hour,
		RunTimeout:        2*time.Hour + 5*time.Minute,
		StaleTimeout:      2*time.Hour + 10*time.Minute,
		HeartbeatInterval: 15 * time.Second,
		AllowStaleReentry: true,
		MaxAttempts:       1,
		Scopes:            StaticScopes(ScopeGlobal),
		Handler: func(ctx context.Context, _ HandlerInput) (HandlerResult, error) {
			count, err := service.TickReleasePreparation(ctx)
			return HandlerResult{RowsAffected: int64(count)}, err
		},
	}
}
