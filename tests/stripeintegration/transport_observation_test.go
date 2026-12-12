package stripeintegration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

type stripePhaseKey struct{}

type stripePhase struct {
	Operation string `json:"operation"`
	Purchase  string `json:"purchase_id"`
}

type observationTransportFunc func(*http.Request) (*http.Response, error)

func (fn observationTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestStripePOSTRecorder(t *testing.T) {
	var forwarded int
	recorder := &stripePOSTRecorder{next: observationTransportFunc(func(req *http.Request) (*http.Response, error) {
		forwarded++
		return &http.Response{StatusCode: http.StatusOK}, nil
	})}
	phase := stripePhase{Operation: "winner_checkout", Purchase: "winner"}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPost} {
		ctx := context.Background()
		if forwarded < 2 {
			ctx = context.WithValue(ctx, stripePhaseKey{}, phase)
		}
		req, err := http.NewRequestWithContext(ctx, method, "https://api.stripe.com/v1/payment_intents?ignored=private", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer private")
		req.Header.Set("Idempotency-Key", "example")
		if _, err := recorder.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
	}
	posts := recorder.snapshot()
	if forwarded != 3 || len(posts) != 2 {
		t.Fatalf("forwarded %d requests, recorded %d POSTs", forwarded, len(posts))
	}
	if posts[0].stripePhase != phase || posts[1].stripePhase != (stripePhase{}) {
		t.Fatalf("bad request attribution: %+v", posts)
	}
	if posts[0].Path != "/v1/payment_intents" || posts[0].Method != http.MethodPost || posts[0].Started.IsZero() ||
		posts[0].KeyFingerprint != "50d858e0985ecc7f60418aaf0cc5ab587f42c2570a884095a9e8ccacd0f6545c" {
		t.Fatalf("bad redacted observation: %+v", posts[0])
	}
}

type stripePOST struct {
	stripePhase
	Method         string    `json:"method"`
	Path           string    `json:"path"`
	Started        time.Time `json:"started_at"`
	KeyFingerprint string    `json:"idempotency_key_sha256,omitempty"`
}

type stripePOSTRecorder struct {
	next  http.RoundTripper
	mu    sync.Mutex
	posts []stripePOST
}

func (r *stripePOSTRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		phase, _ := req.Context().Value(stripePhaseKey{}).(stripePhase)
		post := stripePOST{stripePhase: phase, Method: req.Method, Path: req.URL.EscapedPath(), Started: time.Now().UTC()}
		if key := req.Header.Get("Idempotency-Key"); key != "" {
			sum := sha256.Sum256([]byte(key))
			post.KeyFingerprint = hex.EncodeToString(sum[:])
		}
		r.mu.Lock()
		r.posts = append(r.posts, post)
		r.mu.Unlock()
	}
	return r.next.RoundTrip(req)
}

func (r *stripePOSTRecorder) snapshot() []stripePOST {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.posts)
}
