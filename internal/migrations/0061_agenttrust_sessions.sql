CREATE TABLE at_principals (
    scope_id uuid NOT NULL,
    id uuid NOT NULL,
    role text NOT NULL CHECK (role IN ('controller', 'auditor')),
    token_digest bytea NOT NULL UNIQUE CHECK (octet_length(token_digest) = 32),
    disabled_at timestamptz,
    PRIMARY KEY (scope_id, id)
);

CREATE TABLE at_agents (
    scope_id uuid NOT NULL,
    id uuid NOT NULL,
    controller_id uuid NOT NULL,
    disabled_at timestamptz,
    PRIMARY KEY (scope_id, id),
    UNIQUE (scope_id, id, controller_id),
    FOREIGN KEY (scope_id, controller_id) REFERENCES at_principals (scope_id, id)
);

CREATE TABLE at_sessions (
    scope_id uuid NOT NULL,
    id uuid NOT NULL,
    agent_id uuid NOT NULL,
    controller_id uuid NOT NULL,
    create_key_digest bytea NOT NULL CHECK (octet_length(create_key_digest) = 32),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at),
    ended_at timestamptz CHECK (ended_at >= created_at),
    terminal_state text CHECK (terminal_state IN ('closed', 'revoked')),
    CHECK ((ended_at IS NULL) = (terminal_state IS NULL)),
    PRIMARY KEY (scope_id, id),
    UNIQUE (scope_id, controller_id, create_key_digest),
    FOREIGN KEY (scope_id, agent_id, controller_id) REFERENCES at_agents (scope_id, id, controller_id)
);

CREATE TABLE at_session_audit (
    scope_id uuid NOT NULL,
    session_id uuid NOT NULL,
    sequence bigint NOT NULL CHECK (sequence > 0),
    actor_id uuid NOT NULL,
    event_type text NOT NULL CHECK (event_type IN ('session.created', 'session.closed', 'session.revoked')),
    observed_at timestamptz NOT NULL,
    previous_hash bytea NOT NULL CHECK (octet_length(previous_hash) = 32),
    hash bytea NOT NULL CHECK (octet_length(hash) = 32),
    PRIMARY KEY (scope_id, session_id, sequence),
    FOREIGN KEY (scope_id, session_id) REFERENCES at_sessions (scope_id, id),
    FOREIGN KEY (scope_id, actor_id) REFERENCES at_principals (scope_id, id)
);
