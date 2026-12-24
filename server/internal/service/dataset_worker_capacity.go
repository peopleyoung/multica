package service

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	defaultDatasetWorkerConcurrency = 1
	maxDatasetWorkerConcurrency     = 32
)

type DatasetWorkerCapacity struct {
	TxStarter TxStarter
	Queries   *db.Queries
	MaxActive int
}

func ParseDatasetWorkerConcurrency(value string) (int, error) {
	if value == "" {
		return defaultDatasetWorkerConcurrency, nil
	}

	concurrency, err := strconv.Atoi(value)
	if err != nil || concurrency < 1 || concurrency > maxDatasetWorkerConcurrency {
		return 0, errors.New("dataset worker concurrency must be between 1 and 32")
	}
	return concurrency, nil
}

func (c *DatasetWorkerCapacity) BeginClaim(ctx context.Context) (pgx.Tx, *db.Queries, bool, error) {
	if c == nil || c.TxStarter == nil || c.Queries == nil {
		return nil, nil, false, ErrAssetStorageDisabled
	}
	tx, err := c.TxStarter.Begin(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	rollback := func() {
		_ = tx.Rollback(ctx)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('multica_dataset_worker_claim', 0))"); err != nil {
		rollback()
		return nil, nil, false, err
	}
	queries := c.Queries.WithTx(tx)
	active, err := queries.CountActiveNativeDatasetWorkers(ctx)
	if err != nil {
		rollback()
		return nil, nil, false, err
	}
	maxActive := c.MaxActive
	if maxActive < 1 {
		maxActive = defaultDatasetWorkerConcurrency
	}
	if active >= int64(maxActive) {
		rollback()
		return nil, nil, false, nil
	}
	return tx, queries, true, nil
}
