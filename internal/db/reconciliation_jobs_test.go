package db

import (
	"encoding/json"
	"testing"
	"time"

	"intentguard.ai/internal/reconcile"
)

func TestReconciliationQueuePostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0002_reconciliation_jobs.sql")
	id, err := d.EnqueueReconciliation(ctx, reconcile.Evidence{PurchaseID: "integration", AsOf: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := d.Exec("DELETE FROM reconciliation_jobs WHERE id = ?", id).Error; err != nil {
			t.Error(err)
		}
	}()
	processed, err := d.ProcessReconciliation(ctx)
	if err != nil || !processed {
		t.Fatalf("processed=%v err=%v", processed, err)
	}
	status, err := d.ReconciliationStatus(ctx, id)
	if err != nil || status.Status != "completed" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	var report reconcile.Report
	if err := json.Unmarshal(status.Result, &report); err != nil || len(report.Findings) != 10 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
