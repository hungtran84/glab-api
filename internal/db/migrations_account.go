package db

func init() {
	migrations = append(migrations,
		migration{
			version: 2,
			name:    "account_credits_history",
			sqlite: `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	provider TEXT NOT NULL DEFAULT 'google',
	name TEXT NOT NULL DEFAULT '',
	avatar_url TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL DEFAULT 'user',
	status TEXT NOT NULL DEFAULT 'active',
	balance INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	last_login_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS credit_ledger (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	delta INTEGER NOT NULL,
	reason TEXT NOT NULL,
	ref_id TEXT NOT NULL DEFAULT '',
	idempotency_key TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_credit_ledger_user_created ON credit_ledger(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS lab_runs (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	scenario_id TEXT NOT NULL,
	labsession_name TEXT NOT NULL DEFAULT '',
	cost INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'Provisioning',
	started_at TEXT NOT NULL,
	ready_at TEXT,
	ended_at TEXT,
	end_reason TEXT NOT NULL DEFAULT '',
	check_passed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_lab_runs_user_started ON lab_runs(user_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_lab_runs_session ON lab_runs(labsession_name);
`,
			pg: `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	provider TEXT NOT NULL DEFAULT 'google',
	name TEXT NOT NULL DEFAULT '',
	avatar_url TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL DEFAULT 'user',
	status TEXT NOT NULL DEFAULT 'active',
	balance INTEGER NOT NULL DEFAULT 0,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_login_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS credit_ledger (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	delta INTEGER NOT NULL,
	reason TEXT NOT NULL,
	ref_id TEXT NOT NULL DEFAULT '',
	idempotency_key TEXT NOT NULL UNIQUE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_credit_ledger_user_created ON credit_ledger(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS lab_runs (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	scenario_id TEXT NOT NULL,
	labsession_name TEXT NOT NULL DEFAULT '',
	cost INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'Provisioning',
	started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	ready_at TIMESTAMPTZ,
	ended_at TIMESTAMPTZ,
	end_reason TEXT NOT NULL DEFAULT '',
	check_passed BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX IF NOT EXISTS idx_lab_runs_user_started ON lab_runs(user_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_lab_runs_session ON lab_runs(labsession_name);
`,
		},
		migration{
			version: 3,
			name:    "credit_packages_orders_schema",
			sqlite: `
CREATE TABLE IF NOT EXISTS packages (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	coins INTEGER NOT NULL,
	price_cents INTEGER NOT NULL,
	currency TEXT NOT NULL DEFAULT 'USD',
	active INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS orders (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	package_id TEXT NOT NULL REFERENCES packages(id),
	coins INTEGER NOT NULL,
	amount_cents INTEGER NOT NULL,
	currency TEXT NOT NULL DEFAULT 'USD',
	provider TEXT NOT NULL DEFAULT '',
	provider_order_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	created_at TEXT NOT NULL,
	paid_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_orders_user_created ON orders(user_id, created_at DESC);
`,
			pg: `
CREATE TABLE IF NOT EXISTS packages (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	coins INTEGER NOT NULL,
	price_cents INTEGER NOT NULL,
	currency TEXT NOT NULL DEFAULT 'USD',
	active BOOLEAN NOT NULL DEFAULT TRUE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS orders (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	package_id TEXT NOT NULL REFERENCES packages(id),
	coins INTEGER NOT NULL,
	amount_cents INTEGER NOT NULL,
	currency TEXT NOT NULL DEFAULT 'USD',
	provider TEXT NOT NULL DEFAULT '',
	provider_order_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	paid_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_orders_user_created ON orders(user_id, created_at DESC);
`,
		},
	)
}
