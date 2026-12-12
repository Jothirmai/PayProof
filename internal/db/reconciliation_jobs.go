package db

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"intentguard.ai/internal/reconcile"
)

type reconciliationJob struct {
	ID       string
	Evidence string
}

// EnqueueReconciliation persists an evidence snapshot for offline evaluation.
func (d *DB) EnqueueReconciliation(ctx context.Context, e reconcile.Evidence) (string, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	err = d.WithContext(ctx).Exec(
		"INSERT INTO reconciliation_jobs (id, evidence) VALUES (?, CAST(? AS jsonb))", id, string(data),
	).Error
	if err != nil {
		return "", err
	}
	return id, nil
}

// ProcessReconciliation locks one pending job through result commit. A rolled
// back transaction leaves the job available to this worker or another worker.
func (d *DB) ProcessReconciliation(ctx context.Context) (bool, error) {
	processed := false
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job reconciliationJob
		err := tx.Table("reconciliation_jobs").Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ?", "queued").Order("created_at, id").Take(&job).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}

		var evidence reconcile.Evidence
		err = json.Unmarshal([]byte(job.Evidence), &evidence)
		var report *reconcile.Report
		if err == nil {
			report, err = reconcile.Evaluate(evidence)
		}
		update := map[string]interface{}{"finished_at": gorm.Expr("now()")}
		if err != nil {
			update["status"] = "failed"
			update["error"] = err.Error()
		} else {
			data, err := json.Marshal(report)
			if err != nil {
				return err
			}
			update["status"] = "completed"
			update["result"] = gorm.Expr("CAST(? AS jsonb)", string(data))
		}
		if err := tx.Table("reconciliation_jobs").Where("id = ?", job.ID).Updates(update).Error; err != nil {
			return err
		}
		processed = true
		return nil
	})
	return processed && err == nil, err
}

type ReconciliationJobStatus struct {
	ID     string          `json:"id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty" gorm:"-"`
	Error  string          `json:"error,omitempty"`
}

func (d *DB) ReconciliationStatus(ctx context.Context, id string) (ReconciliationJobStatus, error) {
	var row struct {
		ID         string
		Status     string
		ResultJSON string
		Error      string
	}
	err := d.WithContext(ctx).Table("reconciliation_jobs").
		Select("id, status, COALESCE(result::text, '') AS result_json, COALESCE(error, '') AS error").
		Where("id = ?", id).Take(&row).Error
	return ReconciliationJobStatus{ID: row.ID, Status: row.Status, Result: json.RawMessage(row.ResultJSON), Error: row.Error}, err
}
