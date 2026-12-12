package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/trace"
)

func (d *DB) CompensationTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct {
		EffectKey, State, RequestDisposition, DestinationDisposition string
		Attempt                                                      int
		RecordedAt                                                   *time.Time
	}
	if err := d.WithContext(ctx).Raw(`SELECT j.effect_key,j.state,COALESCE(o.attempt,0) AS attempt,
		COALESCE(o.request_disposition,'') AS request_disposition,
		COALESCE(o.destination_disposition,'') AS destination_disposition,o.recorded_at
		FROM compensation_jobs j LEFT JOIN compensation_observations o USING(effect_key)
		WHERE j.purchase_id=?
		UNION ALL
		SELECT 'reverse-entitlement:'||p.id::text,'missing_job',0,'','',NULL
		FROM purchases p
		WHERE p.id=? AND p.state IN ('payment_failed','canceled','refunded')
		  AND (EXISTS (SELECT 1 FROM provisional_grant_authorizations g WHERE g.purchase_id=p.id)
		       OR EXISTS (SELECT 1 FROM reference_external_entitlements e WHERE e.purchase_id=p.id))
		  AND NOT EXISTS (SELECT 1 FROM compensation_jobs j
		    WHERE j.purchase_id=p.id AND j.effect_key='reverse-entitlement:'||p.id::text)
		ORDER BY effect_key,attempt`, purchase, purchase).Scan(&rows).Error; err != nil {
		return nil, err
	}
	recorder := trace.NewRecorder(purchase, false)
	events := make([]trace.Event, 0, len(rows))
	for _, row := range rows {
		payload, err := json.Marshal(map[string]any{"effect_key": row.EffectKey, "job_state": row.State, "attempt": row.Attempt,
			"request_disposition": row.RequestDisposition, "destination_disposition": row.DestinationDisposition, "recorded_at": row.RecordedAt})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventCompensationObservation, Origin: trace.OriginMerchantObservation,
			LogicalPurchaseID: purchase, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
