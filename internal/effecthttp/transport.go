package effecthttp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/db"
)

const route = "/v1/reversals"

type effect struct {
	Key      string `json:"effect_key"`
	Purchase string `json:"purchase_id"`
}

func validEffect(e effect) bool {
	id, err := uuid.Parse(e.Purchase)
	return err == nil && e.Purchase == id.String() && e.Key == "reverse-entitlement:"+e.Purchase
}

func Handler(reference db.ReferenceCompensation, token string) http.Handler {
	mux := http.NewServeMux()
	authorize := func(w http.ResponseWriter, r *http.Request) bool {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("POST "+route, func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		var request effect
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request) != nil || !validEffect(request) {
			http.Error(w, "invalid effect", http.StatusBadRequest)
			return
		}
		if err := reference.Reverse(r.Context(), request.Key, request.Purchase); err != nil {
			http.Error(w, "effect unresolved", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		query := r.URL.Query()
		request := effect{query.Get("effect_key"), query.Get("purchase_id")}
		if !validEffect(request) {
			http.Error(w, "invalid effect", http.StatusBadRequest)
			return
		}
		applied, err := reference.Applied(r.Context(), request.Key, request.Purchase)
		if errors.Is(err, db.ErrCompensationConflict) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "effect unresolved", http.StatusServiceUnavailable)
			return
		}
		if !applied {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/provisional-entitlements/{purchase}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !authorize(w, r) {
			return
		}
		active, err := reference.ProvisionalAccess(r.Context(), r.PathValue("purchase"))
		switch {
		case errors.Is(err, db.ErrQuoteMismatch):
			w.WriteHeader(http.StatusBadRequest)
		case err != nil:
			w.WriteHeader(http.StatusServiceUnavailable)
		case !active:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	return mux
}

type Client struct {
	endpoint, token string
	http            *http.Client
}

func NewClient(address, token string) (*Client, error) {
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Scheme != "http" || endpoint.Hostname() != "127.0.0.1" ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Port() == "" ||
		(endpoint.Path != "" && endpoint.Path != "/") || token == "" {
		return nil, fmt.Errorf("explicit loopback compensation endpoint and token required")
	}
	if _, _, err := net.SplitHostPort(endpoint.Host); err != nil {
		return nil, fmt.Errorf("invalid compensation endpoint")
	}
	endpoint.Path = route
	return &Client{endpoint: endpoint.String(), token: token, http: &http.Client{
		Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) Reverse(ctx context.Context, key, purchase string) error {
	request := effect{key, purchase}
	if !validEffect(request) {
		return fmt.Errorf("invalid compensation effect")
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	status, err := c.send(req)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("compensation response HTTP %d", status)
	}
	return nil
}

func (c *Client) Applied(ctx context.Context, key, purchase string) (bool, error) {
	if !validEffect(effect{key, purchase}) {
		return false, fmt.Errorf("invalid compensation effect")
	}
	query := url.Values{"effect_key": {key}, "purchase_id": {purchase}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return false, err
	}
	status, err := c.send(req)
	if err != nil {
		return false, err
	}
	switch status {
	case http.StatusNoContent:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusConflict:
		return false, db.ErrCompensationConflict
	default:
		return false, fmt.Errorf("effect observation HTTP %d", status)
	}
}

func (c *Client) send(req *http.Request) (int, error) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	result, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("compensation endpoint unavailable")
	}
	defer result.Body.Close()
	return result.StatusCode, nil
}
