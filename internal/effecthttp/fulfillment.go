package effecthttp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/db"
)

const fulfillmentRoute = "/v1/fulfillment"

type FulfillmentEffect struct {
	Key       string `json:"effect_key"`
	Purchase  string `json:"purchase_id"`
	Operation string `json:"operation"`
}

func validFulfillment(e FulfillmentEffect) bool {
	id, err := uuid.Parse(e.Purchase)
	return err == nil && id.String() == e.Purchase && (e.Operation == "grant" || e.Operation == "reverse" || e.Operation == "restore" || e.Operation == "revoke_restored") &&
		e.Key == "fulfillment:"+e.Operation+":"+e.Purchase
}

// FulfillmentStore is the reference destination. It has no foreign keys to
// the coordinator and may use an entirely separate PostgreSQL database.
type FulfillmentStore struct {
	DB                           *gorm.DB
	GrantAuthorized              func(context.Context, string, string) (bool, error)
	RestoreAuthorized            func(context.Context, string, string) (bool, error)
	RestoredRevocationAuthorized func(context.Context, string, string) (bool, error)
}

func (s FulfillmentStore) Init(ctx context.Context) error {
	return s.DB.WithContext(ctx).Exec(`
       CREATE TABLE IF NOT EXISTS fulfillment_destination_inbox (
         effect_key TEXT PRIMARY KEY,purchase_id UUID NOT NULL,
         operation TEXT NOT NULL,
         applied_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
       );
       ALTER TABLE fulfillment_destination_inbox DROP CONSTRAINT IF EXISTS fulfillment_destination_inbox_operation_check;
       ALTER TABLE fulfillment_destination_inbox ADD CONSTRAINT fulfillment_destination_inbox_operation_check CHECK (operation IN ('grant','reverse','restore','revoke_restored'));
       CREATE TABLE IF NOT EXISTS fulfillment_destination_entitlements (
         purchase_id UUID PRIMARY KEY,granted_at TIMESTAMPTZ,reversed_at TIMESTAMPTZ
       );
    `).Error
}

func (s FulfillmentStore) Apply(ctx context.Context, e FulfillmentEffect) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL synchronous_commit = on").Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(CAST(? AS text),0))", e.Purchase).Error; err != nil {
			return err
		}
		inserted := tx.Exec(`
            INSERT INTO fulfillment_destination_inbox(effect_key,purchase_id,operation)
            VALUES (?,?,?) ON CONFLICT DO NOTHING
        `, e.Key, e.Purchase, e.Operation)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			return nil
		}
		if e.Operation == "revoke_restored" {
			if s.RestoredRevocationAuthorized == nil {
				return fmt.Errorf("revocation authorization unavailable")
			}
			allowed, err := s.RestoredRevocationAuthorized(ctx, e.Key, e.Purchase)
			if err != nil {
				return err
			}
			if !allowed {
				return fmt.Errorf("revocation has no verified cause")
			}
		}
		if e.Operation == "reverse" || e.Operation == "revoke_restored" {
			return tx.Exec(`
                INSERT INTO fulfillment_destination_entitlements(purchase_id,reversed_at)
                VALUES (?,clock_timestamp()) ON CONFLICT (purchase_id) DO UPDATE
                SET reversed_at=COALESCE(fulfillment_destination_entitlements.reversed_at,EXCLUDED.reversed_at)
            `, e.Purchase).Error
		}
		if e.Operation == "restore" {
			if s.RestoreAuthorized == nil {
				return fmt.Errorf("restoration authorization unavailable")
			}
			allowed, err := s.RestoreAuthorized(ctx, e.Key, e.Purchase)
			if err != nil {
				return err
			}
			if !allowed {
				return fmt.Errorf("restoration has no authenticated correction")
			}
			restored := tx.Exec(`UPDATE fulfillment_destination_entitlements SET reversed_at=NULL
				WHERE purchase_id=? AND granted_at IS NOT NULL AND reversed_at IS NOT NULL`, e.Purchase)
			if restored.Error != nil {
				return restored.Error
			}
			if restored.RowsAffected != 1 {
				return fmt.Errorf("restoration target is missing")
			}
			return nil
		}
		if s.GrantAuthorized == nil {
			return fmt.Errorf("fulfillment authorization source unavailable")
		}
		authorized, err := s.GrantAuthorized(ctx, e.Key, e.Purchase)
		if err != nil {
			return err
		}
		if !authorized {
			return fmt.Errorf("ordinary fulfillment lacks active capture authorization")
		}
		return tx.Exec(`
            INSERT INTO fulfillment_destination_entitlements(purchase_id,granted_at)
            VALUES (?,clock_timestamp()) ON CONFLICT (purchase_id) DO UPDATE
            SET granted_at=COALESCE(fulfillment_destination_entitlements.granted_at,EXCLUDED.granted_at)
            WHERE fulfillment_destination_entitlements.reversed_at IS NULL
        `, e.Purchase).Error
	})
}

type FulfillmentObservation = db.FulfillmentObservation

func (s FulfillmentStore) Observe(ctx context.Context, e FulfillmentEffect) (FulfillmentObservation, error) {
	var seen FulfillmentObservation
	err := s.DB.WithContext(ctx).Raw(`
        SELECT EXISTS (SELECT 1 FROM fulfillment_destination_inbox WHERE effect_key=? AND purchase_id=? AND operation=?) AS applied,
           EXISTS (SELECT 1 FROM fulfillment_destination_entitlements WHERE purchase_id=? AND granted_at IS NOT NULL) AS granted,
           EXISTS (SELECT 1 FROM fulfillment_destination_entitlements WHERE purchase_id=? AND granted_at IS NOT NULL AND reversed_at IS NULL) AS active,
           EXISTS (SELECT 1 FROM fulfillment_destination_entitlements WHERE purchase_id=? AND reversed_at IS NOT NULL) AS reversed
    `, e.Key, e.Purchase, e.Operation, e.Purchase, e.Purchase, e.Purchase).Scan(&seen).Error
	return seen, err
}

func FulfillmentHandler(store FulfillmentStore, token string) http.Handler {
	mux := http.NewServeMux()
	handle := func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var effect FulfillmentEffect
		if r.Method == http.MethodPost {
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&effect) != nil {
				http.Error(w, "invalid effect", http.StatusBadRequest)
				return
			}
		} else {
			query := r.URL.Query()
			effect = FulfillmentEffect{query.Get("effect_key"), query.Get("purchase_id"), query.Get("operation")}
		}
		if !validFulfillment(effect) {
			http.Error(w, "invalid effect", http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPost {
			if err := store.Apply(r.Context(), effect); err != nil {
				http.Error(w, "effect unresolved", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		seen, err := store.Observe(r.Context(), effect)
		if err != nil {
			http.Error(w, "effect unresolved", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(seen)
	}
	mux.HandleFunc("POST "+fulfillmentRoute, handle)
	mux.HandleFunc("GET "+fulfillmentRoute, handle)
	return mux
}

type FulfillmentClient struct{ *Client }

func NewFulfillmentClient(address, token string) (FulfillmentClient, error) {
	client, err := NewClient(address, token)
	if err != nil {
		return FulfillmentClient{}, err
	}
	client.endpoint = strings.TrimSuffix(client.endpoint, route) + fulfillmentRoute
	return FulfillmentClient{client}, nil
}

func (c FulfillmentClient) Apply(ctx context.Context, key, purchase, operation string) error {
	e := FulfillmentEffect{key, purchase, operation}
	if !validFulfillment(e) {
		return fmt.Errorf("invalid fulfillment effect")
	}
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	status, err := c.send(req)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("fulfillment response HTTP %d", status)
	}
	return nil
}

func (c FulfillmentClient) Observe(ctx context.Context, key, purchase, operation string) (FulfillmentObservation, error) {
	var seen FulfillmentObservation
	if !validFulfillment(FulfillmentEffect{key, purchase, operation}) {
		return seen, fmt.Errorf("invalid fulfillment effect")
	}
	query := url.Values{"effect_key": {key}, "purchase_id": {purchase}, "operation": {operation}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return seen, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	response, err := c.http.Do(req)
	if err != nil {
		return seen, fmt.Errorf("fulfillment endpoint unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return seen, fmt.Errorf("fulfillment observation HTTP %d", response.StatusCode)
	}
	err = json.NewDecoder(response.Body).Decode(&seen)
	return seen, err
}
