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
- **schema** — a database on that server.

The resolved target is printed to stderr before every query
(`→ acme/prod/billing  readonly@tcp(...)/billing`), so there is never doubt
about where a result came from. `--quiet` suppresses it.

## Commands

| Command | Purpose |
|---|---|
| `profiles` | list configured profiles (no profile needed) |
| `envs` | list environments in the profile |
| `schemas` | list schemas reachable in the environment (with `discover`, every database the server shows) |
| `check` | connect to every schema and report what answers |
| `tables <schema> [--filter LIKE]` | list tables |
| `describe <schema> <table>` | column name, type, nullability, key, default |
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
| `--timeout 10s` | per-query deadline; enforced on the server (`max_statement_time` / `MAX_EXECUTION_TIME`, else `KILL QUERY`); clamped at the environment's `max_timeout` (default 5m) |
| `--quiet` | no target line, no row count on stderr |

## What is accepted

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
# orient in an unfamiliar database
svidoq --config acme schemas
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

## Failure modes worth recognising

| Message | Meaning |
|---|---|
| `statement is not read-only: ...` | layer 1 refused it; the reason names the statement kind |
| `write blocked by the read-only transaction` | layer 1 let something through and the server caught it — report it as a bug |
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
