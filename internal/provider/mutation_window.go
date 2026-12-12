package provider

import (
	"context"
	"net/http/httptrace"
	"time"
)

type mutationGateKey struct{}
type mutationRequestGateKey struct{}
type mutationWriteObserverKey struct{}
type captureAuthorizationObserverKey struct{}

// MutationRequest is the encoded request just before the adapter sends it.
// Credentials are deliberately excluded.
type MutationRequest struct {
	Method, URL, IdempotencyKey, Form string
}

func WithMutationRequestGate(ctx context.Context, gate func(MutationRequest) error) context.Context {
	return context.WithValue(ctx, mutationRequestGateKey{}, gate)
}

func CheckMutationRequest(ctx context.Context, request MutationRequest) error {
	if gate, ok := ctx.Value(mutationRequestGateKey{}).(func(MutationRequest) error); ok {
		return gate(request)
	}
	return nil
}

// CaptureAuthorization records the authenticated card limits checked before a capture.
type CaptureAuthorization struct {
	PaymentID       string    `json:"payment_id"`
	ChargeID        string    `json:"charge_id"`
	Currency        string    `json:"currency"`
	CapturableMinor int64     `json:"capturable_minor"`
	ObservedAt      time.Time `json:"observed_at"`
	CaptureBefore   time.Time `json:"capture_before"`
}

func WithCaptureAuthorizationObserver(ctx context.Context, observe func(CaptureAuthorization)) context.Context {
	return context.WithValue(ctx, captureAuthorizationObserverKey{}, observe)
}

func ObserveCaptureAuthorization(ctx context.Context, authorization CaptureAuthorization) {
	if observe, ok := ctx.Value(captureAuthorizationObserverKey{}).(func(CaptureAuthorization)); ok {
		observe(authorization)
	}
}

// WithMutationGate installs the managed dispatch journal hook. The transport
// checks its context again after the hook, since journaling can block.
func WithMutationGate(ctx context.Context, gate func() error) context.Context {
	return context.WithValue(ctx, mutationGateKey{}, gate)
}

func WithMutationWriteObserver(ctx context.Context, observe func()) context.Context {
	return context.WithValue(ctx, mutationWriteObserverKey{}, observe)
}

// TraceMutationWrite attaches the write observer to the mutation request only.
// Read-only preflight requests may share the same context.
func TraceMutationWrite(ctx context.Context) context.Context {
	observe, ok := ctx.Value(mutationWriteObserverKey{}).(func())
	if !ok {
		return ctx
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			observe()
		}
	}})
}

func CheckMutationGate(ctx context.Context) error {
	check := func() error {
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
	if err := check(); err != nil {
		return err
	}
	if gate, ok := ctx.Value(mutationGateKey{}).(func() error); ok {
		if err := gate(); err != nil {
			return err
		}
	}
	return check()
}
