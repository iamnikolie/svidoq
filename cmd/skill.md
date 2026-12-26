# svidoq — read-only SQL (agent reference)

`svidoq` runs a single read-only statement against a configured database and
prints the result. A write is refused twice: by a parser allowlist, then by a
read-only transaction on the server.

## Shape of an invocation

```
svidoq --config <profile> [--env <env>] <command> <schema> [args] [flags]
```

- **profile** — one workspace (a job, a client). Required; there is no default,
  so a command cannot silently reach the wrong workspace. `SVIDOQ_CONFIG` also
  sets it.
- **env** — an environment inside the profile (a server: `prod`, `staging`).
  Defaults to the profile's `default_env`.
- **schema** — a database on that server. On PostgreSQL too: a schema is a
  database; PostgreSQL's own schemas inside it are reached through
  `search_path` or by qualified names (see "PostgreSQL" below).

The resolved target is printed to stderr before every query
(`→ acme/prod/billing  readonly@tcp(...)/billing`), so there is never doubt
about where a result came from. `--quiet` suppresses it.

## Commands

| Command | Purpose |
|---|---|
| `profiles` | list configured profiles (no profile needed) |
| `envs` | list environments in the profile |
| `schemas` | list schemas reachable in the environment (with `discover`, every database the server shows) |
| `check` | connect to every schema and report what answers: `ok`, `missing` (the server has no such database), `unreachable`, `config` |
| `schema <schema> [--filter NAME]` | the whole database on one page: every table with columns, types, primary and foreign keys |
| `find <name>` | tables and columns by name, across every schema of the environment |
| `diff <[env/]schema> <[env/]schema> [--counts]` | what differs between two databases: tables, columns, types, nullability, row counts |
| `checks [name...] [--list]` | run the profile's saved data checks, print only violations |
| `tables <schema> [--filter LIKE]` | list tables (PostgreSQL: also views and materialized views; `estimated_rows` is the planner's estimate — `count(*)` for an exact number) |
| `describe <schema> <table>` | column name, type, nullability, key, default (PostgreSQL: then constraints and indexes) |
| `query <schema> <sql>` | run one read-only statement |
| `explain <schema> <sql>` | query plan for one read-only statement |
| `config init` | write a starter profile |
| `config show` | resolved profile, passwords masked |
| `skill` | this document |
| `version` | version, to stdout |

## Flags

| Flag | Meaning |
|---|---|
| `--config <name>` | profile; or `SVIDOQ_CONFIG` |
| `--env <name>` | environment within the profile |
| `--json` / `--format table\|json\|csv\|tsv` | output format; default `table` |
| `--limit N` | row cap for this query; clamped at the environment's `max_limit` |
| `--timeout 10s` | per-query deadline; enforced on the server (`max_statement_time` / `MAX_EXECUTION_TIME`, else `KILL QUERY`; PostgreSQL: `statement_timeout`, else a cancel request); clamped at the environment's `max_timeout` (default 5m) |
| `--bytea-hex N` | PostgreSQL: add the hex of a `bytea` value's first N bytes to its `<bytea … bytes>` placeholder |
| `--quiet` | no target line, no row count on stderr |

## What is accepted

This section is MySQL/MariaDB. PostgreSQL has its own lists below.

A **single** statement, one of: `SELECT`, `UNION`/`INTERSECT`/`EXCEPT`, read
`WITH`, `SHOW`, `DESCRIBE`, `EXPLAIN`.

Rejected, with the reason named: every write and DDL, `GRANT`/`REVOKE`, `SET`,
`USE`, `CALL`, `LOAD DATA`, `FLUSH`, `KILL`, transaction control, multiple
statements separated by `;`, `SELECT ... INTO OUTFILE/DUMPFILE` (writes to the
server's filesystem), and locking reads `FOR UPDATE` / `FOR SHARE` /
`LOCK IN SHARE MODE` (they change nothing but stall every writer) — at any
depth: a subquery, a CTE, a `UNION` branch. Also refused: executable comments
`/*! ... */` and `/*M! ... */` anywhere in the text, even inside a string
(rewrite the query without them); `EXPLAIN` over anything but a read
(`EXPLAIN ANALYZE` executes its statement); the functions `LOAD_FILE`,
`GET_LOCK`, `RELEASE_LOCK`, `RELEASE_ALL_LOCKS`, `NEXTVAL`, `SETVAL`,
`BENCHMARK`.

The check is a real SQL parse, not a prefix match, in the session's own
`sql_mode`, so `SELECT`-shaped statements that are not reads are caught.
Everything then runs inside `START TRANSACTION READ ONLY`, so the server
refuses a table write independently. File writes, locks and side-effect
functions are not table writes: only the parse stops them.

## Working with results

- Output is capped. A capped result says so on stderr: `truncated at N rows`.
  Narrow the query rather than raising the cap — that is usually the real fix.
- `--json` puts nothing but JSON on stdout: `{schema, env, columns, rows,
  row_count, truncated, elapsed_ms}`. Warnings go to stderr.
- In `table` output a single row is printed as key/value lines, NULL is printed
  as `NULL` (distinct from an empty string), and newlines inside a value are
  escaped so the alignment survives. CSV/TSV keep real newlines, quoted.

## Recipes

```bash
# orient in an unfamiliar database: one call instead of a describe per table
svidoq --config acme schemas
svidoq --config acme schema billing
svidoq --config acme find client_id            # which databases have such a column
svidoq --config acme tables billing --filter "invoice%"
svidoq --config acme describe billing invoices

# read
svidoq --config acme query billing "SELECT id, total FROM invoices WHERE client_id = 7"
svidoq --config acme --env staging query billing "SELECT COUNT(*) FROM invoices"

# feed a script
ids=$(svidoq --config acme --quiet --format tsv query billing "SELECT id FROM invoices LIMIT 10")

# why is it slow
svidoq --config acme explain billing "SELECT * FROM invoices WHERE client_id = 7"

# is it me or the database
svidoq --config acme check
```

## Exploring

`schema` prints one line per table — read it before writing SQL:

```
invoices: id* bigint, client_id bigint -> clients.id, paid_at timestamptz?
```

`*` primary key, `?` may be NULL, `->` foreign key; a view is marked `(view)`.
Defaults, checks and indexes are in `describe`. `--json` gives the same as an
object, `--format csv` one row per column.

`find` searches names, never data: a plain word matches anywhere in a table or
column name, in any case; with `%` the pattern must match the whole name
(`"%_id"`); `_` is literal. A schema it could not search is named on stderr and
the exit code is 1 — then "no match" is not an answer. A configured database
that does not exist is noted only.

`diff` compares two databases of one profile, each side `schema` or
`env/schema`. Between MySQL and PostgreSQL, types are compared by what they
hold (`varchar`/`text`, `datetime`/`timestamptz`, `tinyint`/`boolean`,
`json`/`jsonb` match); on one engine the spelling must match. Keys, indexes and
defaults are not compared. `--counts` runs `count(*)` on every shared table —
full scans, so think before using it on production. Differences exit 0; a table
that could not be counted exits 1.

## Saved checks

`checks.yaml` next to the profile's `config.yaml` holds queries for what should
not be there. Every returned row is a violation:

```yaml
checks:
  - name: paid-without-date
    description: "a paid invoice has a payment date"   # optional
    schema: billing
    sql: SELECT id FROM invoices WHERE status = 'paid' AND paid_at IS NULL
```

`checks` runs them all (or the named ones) in `--env` or the default
environment, through the same validator, read-only transaction and caps as
`query`. Clean checks print nothing. A violated one prints its row count and
first 5 rows; `DID NOT RUN` means unknown, not clean. Exit code 0 only when all
ran and all are clean, so it fits cron. Not to be confused with `check`, which
tests connections.

## Failure modes worth recognising

| Message | Meaning |
|---|---|
| `statement is not read-only: ...` | layer 1 refused it; the reason names the statement kind |
| `write blocked by the read-only transaction` | layer 1 let something through and the server caught it — report it as a bug |
| `no such database on the server` / `missing` in `check` | the server answered; the profile entry is stale or the database was dropped |
| `max_user_connections` / `too many connections` | the login's connection limit stayed full for 3 s of retries: other svidoq runs are using it; try again |
| `no checks configured` | no `checks.yaml` in the profile directory — see "Saved checks" |
| `the search is incomplete` | `find` could not read some schemas; they are named above it |
| `unknown schema ... (configured: ...)` | typo, or the schema is only defined in another environment |
| `unknown schema ... not a plain database name` | discovery only dials `A-Z a-z 0-9 _ $ -` names |
| `discovery failed: ...` / `(discover)  unreachable` | `SHOW DATABASES` did not answer; configured schemas are still listed |
| `incomplete configuration: no host for ...` | the environment has no `host` and the schema does not override one |
| `password_command failed: ...` | the secret manager refused; its stderr is included, usually "not signed in" |
| `query timed out after Ns: stopped by the server` | ran past `--timeout`; the server stopped it — narrow the query or add an index, do not just raise the timeout |
| `query timed out after Ns: client deadline, KILL QUERY sent` | same, stopped by `KILL QUERY`; nothing is left running |
| `... KILL QUERY <id> failed ...; check PROCESSLIST` | the statement may still be running on the server — look for it in `information_schema.PROCESSLIST` |
| `warning: server ... has no statement timeout` | old server; `--timeout` falls back to `KILL QUERY` only |
| `timeout ... exceeds max_timeout ...; capped at ...` | `--timeout` above the environment's ceiling; the query ran with the ceiling |
| `... sql_mode has ANSI_QUOTES, and a backslash next to double quotes ...` | the session's quoting is ambiguous to the parser; use single-quoted strings |
| `... sql_mode includes ORACLE` (or `MSSQL`) | svidoq cannot parse that grammar; it refuses every statement on such a session |
| `... character set gbk lets a backslash end a multibyte character ...` | the profile's `charset`/`collation` or the server's default is `big5`/`cp932`/`gb18030`/`gbk`/`sjis`; use `utf8mb4` |
| `warning: ...: tls=false, queries and results cross the network in plain text` | the profile turned TLS off for a remote server; drop `tls=false` from `params` |
| `allowCleartextPasswords ... refused without verified TLS` | add `tls=true` to `params`, or reach the server through `ssh:` |
| `... is writable by others` / `... belongs to another user` | the config, its profile directory or `~/.svidoq` could be swapped by someone else; `chmod go-w` it (or fix the owner) |
| `profile name ...: use letters, digits, ...` | a profile is a directory name under `~/.svidoq`, no `/` or `..` |
| `connection failed` | network or credentials — run `check` to see which schemas are reachable |
| `ssh tunnel: ... host key for ... is not in ...` | the SSH host is not in known_hosts; svidoq never adds a key — verify the printed fingerprint, then add it |
| `ssh tunnel: ... HOST KEY MISMATCH ...` | known_hosts holds a different key for the SSH host — stop and find out why |
| `ssh tunnel: handshake ... unable to authenticate` | the SSH key was refused, or `key` points at the wrong file |
| `ssh tunnel: key ... is accessible by others` | the key file's mode lets others read it; `chmod 600` it — svidoq will not use it as is |
| `ssh tunnel: open <addr> via ... refused the forward` | the SSH account may not open that address (sshd `PermitOpen`); check the environment's `host`/`port` |

## PostgreSQL

**Which engine is it.** The target line names it:
`→ erpbase/dev/office  postgres office_ro@10.0.0.5:5432/office`; a MySQL target
shows `user@tcp(host:port)/db`. `check` prints, for PostgreSQL,
`<login> @ <database> (PostgreSQL 18.1), read-only login`.

**Writing SQL for it** — what differs from MySQL:

- identifiers in double quotes (`"MixedCase"`, `"order"`), never backticks;
  unquoted names fold to lower case
- strings in single quotes only (`'it''s'`); `"text"` is a column, not a string
- `LIMIT n OFFSET m` (no `LIMIT m, n`); `ILIKE` for case-insensitive match
- JSON: `doc->'a'` (json), `doc->>'a'` (text), `doc #>> '{a,b}'`, `doc @> '{"k":1}'`, `doc ? 'k'`
- `now()`, `current_date`, `interval '1 day'`, casts with `::` (`'7'::int`)
- `count(*)` is `bigint`; `string_agg(x, ',')` not `GROUP_CONCAT`; `coalesce` not `IFNULL`
- a name in another PostgreSQL schema is qualified: `audit.events`; `tables`
  prints names outside `public` that way, and `describe` takes them as is

**Accepted:** one `SELECT`, `VALUES`, `TABLE t`, set operations
(`UNION`/`INTERSECT`/`EXCEPT`), read `WITH` (also `RECURSIVE`), `SHOW`, and
`EXPLAIN` of a read without `ANALYZE`. Parsed by libpg_query, PostgreSQL's own
grammar: dollar quoting (`$$…$$`), `E'…'` strings, nested comments and `?` as a
JSON operator are read as the server reads them.

**Refused**, with the reason named, at any depth (subquery, CTE, set-operation
branch, function argument, the statement under `EXPLAIN`):

| Refused | Why |
|---|---|
| `INSERT`/`UPDATE`/`DELETE`/`MERGE`, also inside `WITH` | a write |
| DDL, `GRANT`/`REVOKE`, `TRUNCATE`, `COMMENT`, `REINDEX`, `VACUUM`, `ANALYZE`, `CLUSTER`, `REFRESH MATERIALIZED VIEW` | a write or heavy maintenance |
| `SELECT … INTO`, `CREATE TABLE AS` | creates a table |
| `COPY` in every form | server file system, a program on the server |
| `DO`, `CALL`, `PREPARE`/`EXECUTE`/`DEALLOCATE`, `DECLARE`/`FETCH`/`MOVE` | arbitrary code, hidden statements |
| `SET`, `RESET`, `SET ROLE`, `DISCARD`, `LOCK`, `LISTEN`/`NOTIFY`/`UNLISTEN`, `LOAD`, `CHECKPOINT` | session or server state |
| `BEGIN`, `COMMIT`, `ROLLBACK`, `SAVEPOINT`, … | would leave the read-only transaction |
| `FOR UPDATE`, `FOR NO KEY UPDATE`, `FOR SHARE`, `FOR KEY SHARE` | change nothing but stall writers |
| `EXPLAIN ANALYZE`, `EXPLAIN (ANALYZE …)`, `EXPLAIN` of a non-read | executes its statement |
| the functions below, schema-qualified or not | file system, locks, other servers, side effects, SQL hidden in a string |

Refused functions (`*` is any run of characters; `lo_get` stays allowed):
`connectby`, `crosstab*`, `cursor_to_xml*`, `database_to_xml*`, `dblink*`, `lo_*`, `lo_export`, `lo_import`, `loread`, `lowrite`, `nextval`, `pg_advisory_lock*`, `pg_advisory_xact_lock*`, `pg_backup_*`, `pg_cancel_backend`, `pg_copy_*`, `pg_create_*`, `pg_drop_*`, `pg_file_*`, `pg_import_system_collations`, `pg_log_backend_memory_contexts`, `pg_logical_emit_message`, `pg_logical_slot_*`, `pg_ls_*dir`, `pg_ls_dir`, `pg_notify`, `pg_promote`, `pg_read_binary_file`, `pg_read_file`, `pg_reload_conf`, `pg_replication_*`, `pg_rotate_logfile`, `pg_sleep*`, `pg_stat_file`, `pg_stat_reset*`, `pg_switch_wal`, `pg_terminate_backend`, `pg_try_advisory*`, `pg_wal_replay_*`, `query_to_xml*`, `schema_to_xml*`, `set_config`, `setval`, `table_to_xml*`, `ts_rewrite`, `ts_stat`.

That list is a deny-list on top of the read-only transaction. A function with a
side effect that is missing from it is a bug in svidoq: report it.

Everything runs inside `BEGIN TRANSACTION READ ONLY` and is rolled back; the
server refuses a table write on its own. svidoq sets, per transaction only
(`SET LOCAL`, so a PgBouncer in transaction mode works): `statement_timeout`
and `lock_timeout` from `--timeout`, `idle_in_transaction_session_timeout`,
`search_path`, `TimeZone = UTC`, `DateStyle = ISO`. Sessions start with
`application_name=svidoq` and `default_transaction_read_only=on` (dropped
automatically when a pooler refuses it). A login with `rolsuper`,
`rolcreatedb`, `rolcreaterole`, `rolreplication` or `rolbypassrls` gets
`warning: <user> is not a read-only login` on stderr.

**Values**, the same in every format: `json`/`jsonb` as JSON (nested in
`--json`); arrays as JSON arrays; `bytea` never dumped — `<bytea N bytes>` in
tables, `{"bytes": N}` in JSON (`--bytea-hex K` adds the first K bytes);
`timestamptz` as RFC 3339 UTC; `numeric` exact, as text; `uuid`, `inet`,
`interval`, `date` as PostgreSQL prints them; `vector` and `tsvector` cut to a
prefix with their length (`<vector 1536 dims: […]…>`); NULL is `NULL`/`null`.
`explain --json` runs `EXPLAIN (FORMAT JSON)` and nests the plan.

**Failure messages:**

| Message | Meaning |
|---|---|
| `statement is not read-only: …` | layer 1 refused it; the reason names the statement kind or function |
| `write blocked by the read-only transaction` | layer 1 let a write through and the server caught it (SQLSTATE 25006) — report it as a bug |
| `permission denied for table … — the login lacks a grant` | ask for the grant; do not look for another login |
| `relation "…" does not exist — check the name, its schema and search_path` | qualify it (`audit.events`), quote a mixed-case name, or set `search_path` on the schema in the profile |
| `query timed out after Ns: stopped by the server (canceling statement due to statement timeout)` | narrow the query or add an index; do not just raise the timeout |
| `… stopped by the server while waiting for a lock` | a writer holds a lock the read needs; retry later |
| `query timed out after Ns: client deadline, cancel request sent` | the server was asked to stop it over the protocol; nothing is left running |
| `… standard_conforming_strings = off` | the server would lex strings differently from the parser; svidoq refuses to run on such a session |
| `params: "…" is not accepted for postgres` | `params` takes connection settings only (`sslmode`, `sslrootcert`, `connect_timeout`, …), never session settings |
| `warning: …: sslmode=disable, queries and results cross the network in plain text` | drop `sslmode=disable`, or reach the server through `ssh:` |

## Configuration

`~/.svidoq/<profile>/config.yaml` (override the base with `SVIDOQ_HOME`), mode
0600. An environment describes a server; a schema describes a database on it.

```yaml
default_env: prod

environments:
  prod:
    host: db.internal
    user: readonly
    password_command: "op read op://work/db-prod/password"
    limit: 200
    max_limit: 5000
    timeout: 30s
    max_timeout: 5m          # ceiling for --timeout

schemas:
  billing:
    description: "invoices, payments"
  analytics:
    host: analytics-db.internal    # overrides only what differs
```

A PostgreSQL environment (or one schema in a MySQL one) says `driver: postgres`;
the default port is then 5432 and `params` is a URL query (`sslmode=require`):

```yaml
environments:
  dev:
    driver: postgres
    host: 10.0.0.5
    user: office_ro
    password_command: "op read op://work/office-ro/password"
    params: "sslmode=require"
  dev-mysql:                  # the old database, side by side during a migration
    host: 10.0.0.6
    user: readonly
schemas:
  office:
    search_path: public, audit   # optional, default public
```

A direct connection to a remote host uses TLS when the server offers it
(unverified); `tls=true` in `params` verifies the certificate, `tls=false`
warns. `allowAllFiles` is always off. A client character set of `big5`,
`cp932`, `gb18030`, `gbk` or `sjis` is refused. A config is refused when it, its
profile directory or `~/.svidoq` is writable by group or others.

`discover: true` on an environment makes every database the server shows the
user a schema by its own name, so a new database needs no config edit; listed
schemas then only add descriptions and overrides. System schemas are never
listed, and the grant still decides what is readable.

Passwords resolve in this order: the schema's, then the environment's, then
`SVIDOQ_PASSWORD_<ENV>`. At each level: `password` (a literal, used exactly as
written), `password_env` (the name of an environment variable), or
`password_command` (its stdout). Nothing is expanded, so a `$` in a password is
a `$`. A schema may set `url:` for a full DSN, bypassing composition entirely.

An `ssh:` block on an environment makes svidoq forward its connections through
an SSH host itself, for the length of one command — no tunnel to open first.
The environment's `host`/`port` (and a `url:` DSN's address) are then the
database as seen *from the SSH host*, usually `127.0.0.1:3306`:

```yaml
environments:
  dev:
    host: 127.0.0.1           # as seen from the SSH host
    user: readonly
    password_env: DEV_DB_PASSWORD
    ssh:
      host: bastion.internal
      user: tunnel
      key: ~/.ssh/id_ed25519  # optional when ssh-agent holds the key
      # port: 22
      # known_hosts: ~/.ssh/known_hosts
```

The host key must already be in `known_hosts` (a plain key, or an
`@cert-authority` line for a host certificate): an unknown key is refused like
a changed one, and nothing is ever written there. The key file must be private
(mode 600 or 400), as ssh requires. Only TCP forwards are opened —
no shell, no command, no agent forwarding. A passphrase-protected key needs
ssh-agent or `SVIDOQ_SSH_PASSPHRASE`. The target line ends with
`via ssh tunnel@bastion.internal:22`. `readTimeout`/`writeTimeout` DSN params
are refused over SSH; `--timeout` works unchanged.
