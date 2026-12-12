package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/telemetry"
)

const maxToolTurns = 6

var toolCallID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)

type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

type ToolResult struct {
	ID     string         `json:"call_id"`
	Status string         `json:"status"`
	Data   map[string]any `json:"data,omitempty"`
}

// ToolModel supplies one tool call per turn. Only the gateway can execute it.
type ToolModel interface {
	Origin() string
	Next(context.Context, IntentSnapshot, *ToolResult) (*ToolCall, error)
}

type CheckoutTool func(context.Context, auth.Principal, uuid.UUID, string) (string, error)

type ToolLoop struct {
	DB       *sql.DB
	Checkout CheckoutTool
}

type ToolRun struct {
	ID      uuid.UUID    `json:"id"`
	Results []ToolResult `json:"results"`
}

type toolRunState struct {
	principal auth.Principal
	intent    IntentSnapshot
	approval  uuid.UUID
	purchase  uuid.UUID
	grant     uuid.UUID
	origin    string
}

func (loop ToolLoop) Run(ctx context.Context, p auth.Principal, intentID, approvalID, purchase uuid.UUID, model ToolModel) (ToolRun, error) {
	ctx, span := telemetry.Start(ctx, "agenttrust.tool_run")
	defer span.End()
	if p.Role != auth.Controller || purchase == uuid.Nil || model == nil {
		return ToolRun{}, ErrForbidden
	}
	ctx, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	intent, err := (Intents{DB: loop.DB}).Get(ctx, p, intentID)
	if err != nil {
		return ToolRun{}, err
	}
	run := ToolRun{ID: uuid.New(), Results: make([]ToolResult, 0, maxToolTurns)}
	origin := model.Origin()
	if err := loop.admitRun(ctx, p, intent, run.ID, origin); err != nil {
		return ToolRun{}, err
	}
	state := toolRunState{principal: p, intent: intent, approval: approvalID, purchase: purchase, origin: origin}
	var previous *ToolResult
	for range maxToolTurns {
		session, err := (Sessions{DB: loop.DB}).Get(ctx, p, intent.SessionID)
		if err != nil {
			return run, err
		}
		if session.Status != "active" {
			return run, ErrConflict
		}
		call, err := model.Next(ctx, intent, previous)
		if err != nil || call == nil {
			return run, err
		}
		if !toolCallID.MatchString(call.ID) || len(call.Input) > 4096 {
			return run, ErrConflict
		}
		// Unknown model names are recorded under a fixed label. Raw fields and
		// free text are never written to PostgreSQL.
		name := call.Name
		if _, ok := agentTools[name]; !ok {
			name = "unsupported"
		}
		digest := sha256.Sum256(call.Input)
		if err := loop.appendToolEvent(ctx, state, run.ID, *call, name, "requested", "received", nil, digest); err != nil {
			return run, err
		}
		result, reference := loop.dispatchTool(ctx, &state, *call)
		if err := loop.appendToolEvent(ctx, state, run.ID, *call, name, "completed", result.Status, reference, digest); err != nil {
			return run, err
		}
		run.Results = append(run.Results, result)
		previous = &run.Results[len(run.Results)-1]
	}
	return run, nil
}

func (loop ToolLoop) admitRun(ctx context.Context, p auth.Principal, intent IntentSnapshot, id uuid.UUID, origin string) error {
	tx, err := loop.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, active, err := lockIntentSession(ctx, tx, p.Scope, intent.SessionID, p.ID); err != nil {
		return err
	} else if !active {
		return ErrConflict
	}
	var admitted int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM at_model_runs WHERE scope_id=$1 AND session_id=$2`, p.Scope, intent.SessionID).Scan(&admitted)
	if err != nil {
		return err
	}
	if admitted >= 4 {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO at_model_runs(scope_id,session_id,id,intent_id,model_origin) VALUES ($1,$2,$3,$4,$5)`,
		p.Scope, intent.SessionID, id, intent.ID, origin)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type ToolAuditEvent struct {
	Scope      uuid.UUID  `json:"scope_id"`
	Session    uuid.UUID  `json:"session_id"`
	Run        uuid.UUID  `json:"run_id"`
	Sequence   int64      `json:"sequence"`
	CallID     string     `json:"call_id"`
	Tool       string     `json:"tool"`
	Phase      string     `json:"phase"`
	Status     string     `json:"status"`
	Reference  *uuid.UUID `json:"evidence_ref,omitempty"`
	ObservedAt time.Time  `json:"observed_at"`
	Arguments  string     `json:"argument_digest"`
	Previous   string     `json:"previous_hash"`
	Origin     string     `json:"origin"`
	Actor      uuid.UUID  `json:"actor_id"`
}

func (loop ToolLoop) appendToolEvent(ctx context.Context, state toolRunState, run uuid.UUID, call ToolCall, name, phase, status string, ref *uuid.UUID, digest [32]byte) error {
	tx, err := loop.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, session := state.principal, state.intent.SessionID
	if _, active, err := lockIntentSession(ctx, tx, p.Scope, session, p.ID); err != nil {
		return err
	} else if phase == "requested" && !active {
		return ErrConflict
	}
	previous := make([]byte, sha256.Size)
	var sequence int64
	err = tx.QueryRowContext(ctx, `SELECT sequence,hash FROM at_tool_audit WHERE scope_id=$1 AND session_id=$2 ORDER BY sequence DESC LIMIT 1`, p.Scope, session).
		Scan(&sequence, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	callDigest := sha256.Sum256([]byte(call.ID))
	event := ToolAuditEvent{p.Scope, session, run, sequence + 1, hex.EncodeToString(callDigest[:]), name, phase, status, ref, now.UTC(), hex.EncodeToString(digest[:]), hex.EncodeToString(previous), state.origin, p.ID}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(body)
	inserted, err := tx.ExecContext(ctx, `INSERT INTO at_tool_audit
		(scope_id,session_id,run_id,sequence,call_id,tool_name,phase,status,evidence_ref,observed_at,argument_digest,previous_hash,hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (scope_id,session_id,call_id,phase) DO NOTHING`,
		event.Scope, event.Session, event.Run, event.Sequence, event.CallID, event.Tool, event.Phase, event.Status,
		event.Reference, event.ObservedAt, digest[:], previous, hash[:])
	if err != nil {
		return err
	}
	if rows, err := inserted.RowsAffected(); err != nil {
		return err
	} else if rows != 1 {
		return ErrConflict
	}
	return tx.Commit()
}

type VerifiedToolEvent struct {
	ToolAuditEvent
	Hash string `json:"hash"`
}

func (loop ToolLoop) Audit(ctx context.Context, p auth.Principal, session uuid.UUID) ([]VerifiedToolEvent, error) {
	return readToolAudit(ctx, loop.DB, p, session)
}

func readToolAudit(ctx context.Context, db auditQuery, p auth.Principal, session uuid.UUID) ([]VerifiedToolEvent, error) {
	var visible bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM at_sessions
		WHERE scope_id=$1 AND id=$2 AND (controller_id=$3 OR $4))`, p.Scope, session, p.ID, p.Role == auth.Auditor).Scan(&visible); err != nil {
		return nil, err
	}
	if !visible {
		return nil, ErrNotFound
	}
	rows, err := db.QueryContext(ctx, `SELECT t.run_id,t.sequence,t.call_id,t.tool_name,t.phase,t.status,t.evidence_ref,
		t.observed_at,t.argument_digest,t.previous_hash,t.hash,r.model_origin,s.controller_id FROM at_tool_audit t
		JOIN at_model_runs r ON r.scope_id=t.scope_id AND r.session_id=t.session_id AND r.id=t.run_id
		JOIN at_sessions s ON s.scope_id=t.scope_id AND s.id=t.session_id
		WHERE t.scope_id=$1 AND t.session_id=$2 ORDER BY t.sequence`, p.Scope, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]VerifiedToolEvent, 0)
	previous := make([]byte, sha256.Size)
	for rows.Next() {
		event := VerifiedToolEvent{ToolAuditEvent: ToolAuditEvent{Scope: p.Scope, Session: session}}
		var args, prior, hash []byte
		if err := rows.Scan(&event.Run, &event.Sequence, &event.CallID, &event.Tool, &event.Phase, &event.Status,
			&event.Reference, &event.ObservedAt, &args, &prior, &hash, &event.Origin, &event.Actor); err != nil {
			return nil, err
		}
		event.ObservedAt = event.ObservedAt.UTC()
		event.Arguments, event.Previous, event.Hash = hex.EncodeToString(args), hex.EncodeToString(prior), hex.EncodeToString(hash)
		raw, err := json.Marshal(event.ToolAuditEvent)
		if err != nil {
			return nil, err
		}
		actual := sha256.Sum256(raw)
		if event.Sequence != int64(len(events)+1) || !bytes.Equal(prior, previous) || !bytes.Equal(actual[:], hash) {
			return nil, errors.New("tool audit integrity check failed")
		}
		previous = hash
		events = append(events, event)
	}
	return events, rows.Err()
}

var agentTools = map[string]map[string]string{
	"catalog_search":    {},
	"cart_propose":      {"merchant_id": "string", "amount_minor": "integer", "currency": "string", "cart_digest": "string"},
	"approval_request":  {},
	"payment_authorize": {"merchant_id": "string", "amount_minor": "integer", "currency": "string", "cart_digest": "string"},
	"payment_execute":   {"grant_id": "string", "operation": "string"},
	"receipt_inspect":   {"grant_id": "string"},
}

func (loop ToolLoop) dispatchTool(ctx context.Context, state *toolRunState, call ToolCall) (ToolResult, *uuid.UUID) {
	res := ToolResult{ID: call.ID, Status: "invalid_arguments"}
	fields, supported := agentTools[call.Name]
	if !supported {
		res.Status = "unsupported_tool"
		return res, nil
	}
	args, ok := decodeToolArguments(call.Input, fields)
	if !ok {
		return res, nil
	}
	intent := state.intent
	switch call.Name {
	case "catalog_search":
		res.Status = "ok"
		res.Data = map[string]any{"merchant_id": intent.MerchantID, "amount_minor": intent.AmountMinor, "currency": intent.Currency}
	case "approval_request":
		res.Status = "required_human_approval"
		res.Data = map[string]any{"intent_id": intent.ID, "cart_digest": intent.Digest}
	case "cart_propose", "payment_authorize":
		var approval *uuid.UUID
		if state.approval != uuid.Nil {
			approval = &state.approval
		}
		proposal := PaymentProposal{IntentID: intent.ID, SessionID: intent.SessionID, ApprovalID: approval,
			LogicalPurchaseID: state.purchase, MerchantID: args["merchant_id"].(string), Currency: args["currency"].(string),
			AmountMinor: args["amount_minor"].(int64), CartDigest: args["cart_digest"].(string)}
		payments := Payments{DB: loop.DB}
		var decision PaymentDecision
		var err error
		if call.Name == "payment_authorize" {
			key := sha256.Sum256([]byte("agent-tool/" + intent.SessionID.String() + "/" + call.ID))
			decision, err = payments.Authorize(ctx, state.principal, proposal, hex.EncodeToString(key[:]))
		} else {
			decision, err = payments.Propose(ctx, state.principal, proposal)
		}
		if err != nil {
			res.Status = "policy_error"
			return res, nil
		}
		res.Status = decision.Decision
		res.Data = map[string]any{"reason": decision.Reason}
		if decision.GrantID != nil {
			state.grant = *decision.GrantID
			res.Data["grant_id"] = state.grant.String()
		}
		return res, decision.ID
	case "payment_execute", "receipt_inspect":
		grant, err := uuid.Parse(args["grant_id"].(string))
		if err != nil || grant == uuid.Nil || grant != state.grant {
			res.Status = "grant_required"
			return res, nil
		}
		operation := "status"
		if call.Name == "payment_execute" {
			operation = args["operation"].(string)
			if operation != "create" && operation != "confirm" && operation != "capture" {
				return res, nil
			}
		}
		if loop.Checkout == nil {
			res.Status = "execution_disabled"
			return res, &grant
		}
		value, err := loop.Checkout(ctx, state.principal, grant, operation)
		if err != nil {
			res.Status = "execution_unresolved"
			return res, &grant
		}
		res.Status = "ok"
		res.Data = map[string]any{"state": value}
		return res, &grant
	}
	return res, nil
}

func decodeToolArguments(raw []byte, fields map[string]string) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	values := make(map[string]any, len(fields))
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || values[key] != nil {
			return nil, false
		}
		switch fields[key] {
		case "integer":
			var value *int64
			if err := dec.Decode(&value); err != nil || value == nil {
				return nil, false
			}
			values[key] = *value
		case "string":
			var value *string
			if err := dec.Decode(&value); err != nil || value == nil || len(*value) > 128 {
				return nil, false
			}
			values[key] = *value
		default:
			return nil, false
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	_, err := dec.Token()
	return values, errors.Is(err, io.EOF) && len(values) == len(fields)
}
