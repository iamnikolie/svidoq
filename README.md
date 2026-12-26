# svidoq

[![CI](https://github.com/iamnikolie/svidoq/actions/workflows/ci.yml/badge.svg)](https://github.com/iamnikolie/svidoq/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/iamnikolie/svidoq.svg)](https://pkg.go.dev/github.com/iamnikolie/svidoq)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Read-only SQL for agents. A database an agent can question without flooding its
context, leaking your credentials, or reaching the wrong server.

Named for the Ukrainian *свідок* — a witness. A witness sees everything and
changes nothing, and what it gives you is testimony about what was.

Sibling of [`fibery-cli`](https://github.com/iamnikolie/fibery-cli),
[`gitlab-cli`](https://github.com/iamnikolie/gitlab-cli),
[`slack-cli`](https://github.com/iamnikolie/slack-cli) and
[`dziga`](https://github.com/iamnikolie/dziga): same doctrine — plain text on
stdout, nothing costs context until it is called.

```bash
svidoq --config acme --env prod query billing "SELECT id, total FROM invoices WHERE client_id = 7"
```

## Why not just let the agent run `mysql`?

Four reasons, and only one of them is about writes.

**Your credentials stay out of the transcript.** When an agent runs
`mysql -h prod -u app -p'hunter2'`, that password is now in the conversation, in
the shell history, and in every log that conversation touches. Here the agent
names a schema; it never sees a DSN.

**Results are capped and timed.** The daily failure of a database in an agent
loop is not a dropped table, it is forty thousand rows landing in a context
window, or one unbounded scan pinning a server. Every query has a row cap and a
deadline, and a truncated result says so.

**The wrong server is hard to reach.** A profile must be named explicitly —
there is no default — and every query prints the workspace, environment and
database it resolved to.

**Writes are refused twice.** Two independent layers, below — each covers
something the other does not, so read what each one stops.

If you can provision a `SELECT`-only database user, do that too: a grant is
stronger than any client-side check, because it holds for every client. This
tool is for the common case where you cannot — a shared application credential
you do not own — and for the three problems a grant does not solve at all.

## The read-only guarantee

**Layer 1 — the statement is parsed.** Not prefix-matched, parsed, with the
TiDB MySQL parser. Only `SELECT`, set operations, read `WITH`, `SHOW`,
`DESCRIBE` and `EXPLAIN` node types are accepted, and only one statement per
call. Every node is checked, not just the top one — each branch of a
`UNION`/`INTERSECT`/`EXCEPT`, every subquery and CTE, the statement under
`EXPLAIN`. That catches what a `^SELECT` check waves through:

```
SELECT * FROM t INTO OUTFILE '/tmp/x'    → writes to the server's filesystem
SELECT 1; DROP TABLE t                   → two statements, one of them fatal
SELECT * FROM t FOR UPDATE               → changes nothing, stalls every writer
SELECT 1 UNION SELECT a FROM t INTO ...  → the same, hidden in a branch
SELECT 1 /*M! INTO OUTFILE '/tmp/x' */   → a comment to the parser, code to MariaDB
EXPLAIN ANALYZE DELETE FROM t            → executes the DELETE it explains
SELECT GET_LOCK('x', 10)                 → a lock that outlives the statement
```

Executable comments (`/*! */`, `/*M! */`) are refused wherever they appear.
`EXPLAIN` is accepted over reads only. `LOAD_FILE`, `GET_LOCK`, `RELEASE_LOCK`,
`RELEASE_ALL_LOCKS`, `NEXTVAL`, `SETVAL` and `BENCHMARK` are refused. The
statement is parsed in the session's own `sql_mode`, the way the server will
read it; a session in `ORACLE` or `MSSQL` mode is refused, since the parser
cannot follow that grammar. So is a client character set in which a backslash
can end a multibyte character — `big5`, `cp932`, `gb18030`, `gbk`, `sjis` —
whether the DSN asks for it or the server picks it: there the server and the
parser would disagree on where a string ends. Use `utf8mb4`.

**Layer 2 — the server refuses anyway.** Everything runs inside
`START TRANSACTION READ ONLY`. If layer 1 ever let a table write through, MySQL
rejects it with error 1792. The two layers share no code, and the integration
suite verifies layer 2 by deliberately bypassing layer 1.

Layer 2 stops writes to **tables**. A file written with `INTO OUTFILE`, a lock,
a sequence advanced — none of these is a transactional write, so layer 1 alone
stands in their way. That is one more reason to pair svidoq with a
`SELECT`-only grant without the `FILE` privilege where you can.

## The timeout is enforced on the server

A client-side deadline alone does not stop a query: the driver hangs up, and
the server keeps executing a statement that has not produced output yet — an
aggregate can run on for hours. So `--timeout` is applied twice:

- **A server-side cap, set per session**, sized to land just before the
  deadline (connect and setup round trips are subtracted):
  `max_statement_time` on MariaDB, `MAX_EXECUTION_TIME` on MySQL (which caps
  `SELECT` only). The server stops the statement and svidoq reports
  `query timed out after 5s: stopped by the server`.
- **`KILL QUERY` if the client deadline fires first** — a non-`SELECT` on MySQL,
  or a server that has neither variable (svidoq warns about that on stderr).
  It goes over a second short connection; any account may kill its own
  threads. The error then reads `... client deadline, KILL QUERY sent`, or says
  the kill failed and to check `PROCESSLIST`.

## Install

**Homebrew:**

```bash
brew trust iamnikolie/tap   # Homebrew 6 refuses untrusted third-party taps
brew tap iamnikolie/tap
brew install iamnikolie/tap/svidoq
```

**Prebuilt binary** — from [Releases](https://github.com/iamnikolie/svidoq/releases):

```bash
tar xzf svidoq_*_darwin_arm64.tar.gz
sudo mv svidoq /usr/local/bin/
```

**With Go** (1.26+):

```bash
go install github.com/iamnikolie/svidoq@latest
```

## Setup

```bash
svidoq config init --config acme     # writes ~/.svidoq/acme/config.yaml
$EDITOR ~/.svidoq/acme/config.yaml
svidoq --config acme check           # does every schema answer?
```

A **profile** is one workspace — a job, a client, a machine. Inside it an
**environment** is a server and a **schema** is a database on that server, so
adding a schema is one line, not one line per environment:

```yaml
default_env: prod

environments:
  prod:
    host: db.internal
    user: readonly
    password_command: "op read op://work/db-prod/password"
    limit: 200        # default rows per query
    max_limit: 5000   # ceiling for --limit
    timeout: 30s
    max_timeout: 5m   # ceiling for --timeout (default 5m)
  staging:
    host: db-staging.internal
    user: readonly
    password_env: ACME_STAGING_PASSWORD

schemas:
  billing:
    description: "invoices, payments"
  analytics:
    description: "event rollups"
    host: analytics-db.internal    # overrides only what differs
```

Nothing about your workspaces lives in this repository, and the password need
not live on disk: `password_command` reads it from a secret manager at query
time, `password_env` names an environment variable, and `SVIDOQ_PASSWORD_<ENV>`
is the last fallback. A literal `password` is used exactly as written — nothing
is expanded, so a `$` in a generated password stays a `$`. The file is created
0600, and a config is refused when it, its profile directory or `~/.svidoq` is
writable by group or others, or belongs to another user: its
`password_command` runs as you. A profile name is a plain directory name
(`A-Z a-z 0-9 . _ -`).

A direct connection to another machine uses TLS whenever the server offers it
— encrypted, though the certificate is not verified, since a managed
database's CA is rarely in the system store. Put `tls=true` in `params` to
verify it. `tls=false` is honoured with a warning on stderr;
`allowCleartextPasswords` is refused unless TLS is verified; `allowAllFiles`
is always off. Loopback, unix sockets and SSH tunnels are left as they are.

### Discovery

When the grant already describes what is readable, listing every database in
the file is busywork that goes stale the day someone creates a new one. Set
`discover: true` on an environment and every database the server shows the
user becomes a schema, by its own name:

```yaml
environments:
  dev:
    host: 127.0.0.1
    user: readonly
    password_command: "security find-generic-password -s dev-db -w"
    discover: true

schemas:
  billing:
    description: "invoices, payments"   # listed schemas still annotate and override
```

`schemas` and `check` then ask the server (`SHOW DATABASES`), drop its own
system schemas, and merge the answer with what is listed. Discovery is per
environment, never inherited by another, and it only dials plain names
(`A-Z a-z 0-9 _ $ -`) — a schema argument cannot append driver parameters to
the connection. Pair it with a grant that is itself read-only: discovery widens
what can be *named*, the server still decides what can be *read*.

### Through an SSH host

A database that listens only on its own server's loopback is usually reached
through a tunnel someone opened first. svidoq can open it itself: give the
environment an `ssh:` block, and every command forwards its connections through
that host for as long as it runs, then closes the forward.

```yaml
environments:
  dev:
    host: 127.0.0.1                # the database, as seen from the SSH host
    port: 3306
    user: readonly
    password_env: DEV_DB_PASSWORD
    ssh:
      host: bastion.internal
      user: tunnel
      key: ~/.ssh/id_ed25519       # optional when ssh-agent holds the key
      # port: 22
      # known_hosts: ~/.ssh/known_hosts
```

`host` and `port` keep naming the database; with `ssh:` they name it as the
SSH host sees it. The tunnel is in-process (`golang.org/x/crypto/ssh`), and
deliberately narrow:

- **Strict host keys.** The SSH host's key must already be in `known_hosts`.
  An unknown key is refused exactly like a changed one, the fingerprint is
  printed so you can check it, and svidoq never writes to the file. An
  `@cert-authority` line works too: the host's certificate is checked against
  that CA.
- **Forwards only.** svidoq opens TCP forwards and nothing else — no shell, no
  command, no agent forwarding. An account limited to forwarding (sshd
  `PermitOpen 127.0.0.1:3306`, `ForceCommand /usr/sbin/nologin`) is all it
  needs, and is what to give it.
- **Bounded.** Connect, handshake, ssh-agent calls and every forward share the
  connect timeout; a silent server or a stuck agent cannot hold a command past
  it, and the end of the command aborts a connect still in progress.
- **Private keys stay private.** Like ssh, svidoq refuses a key file that its
  group or others can read or write, and says to `chmod 600` it rather than
  changing it.

A passphrase-protected key needs ssh-agent or `SVIDOQ_SSH_PASSPHRASE`. The
agent, when present, signs the login; it is never forwarded. The read-only
layers do not change: a forward carries bytes, and every statement still goes
through the parser and the read-only transaction, and `--timeout` and
`KILL QUERY` work the same through the tunnel.

There is deliberately **no default profile**: `--config` (or `SVIDOQ_CONFIG`)
is required, so a command cannot quietly hit production because a stray DSN was
lying around.

## Use

```bash
svidoq --config acme profiles                        # what workspaces exist
svidoq --config acme envs                            # what environments
svidoq --config acme schemas                         # what databases, and where they point
svidoq --config acme check                           # what actually answers

svidoq --config acme schema billing                  # the whole structure, one line per table
svidoq --config acme find client_id                  # which databases have such a table or column
svidoq --config acme diff staging/billing billing    # what differs; --counts adds row counts
svidoq --config acme checks                          # run the saved data checks

svidoq --config acme tables billing --filter "invoice%"
svidoq --config acme describe billing invoices
svidoq --config acme query billing "SELECT COUNT(*) FROM invoices"
svidoq --config acme explain billing "SELECT * FROM invoices WHERE client_id = 7"

svidoq --config acme --env staging query billing "SELECT 1"
svidoq --config acme --quiet --format tsv query billing "SELECT id FROM invoices LIMIT 10"
```

Every query prints its resolved target to stderr and its data to stdout (with an
`ssh:` block the line ends in `via ssh tunnel@bastion.internal:22`):

```
→ acme/prod/billing  readonly@tcp(db.internal:3306)/billing?parseTime=true
id  client  total
--  ------  ------
1   acme    100.50
2   globex  NULL
2 row(s) in 4ms
```

`--json` puts nothing but JSON on stdout — warnings, row counts and truncation
notices always go to stderr, so a pipe into `jq` is never corrupted by a
message.

### Saved checks

A question worth asking twice can be kept in `checks.yaml`, next to the
profile's `config.yaml`. The query selects what should not be there, so any row
is a violation:

```yaml
checks:
  - name: paid-without-date
    description: "a paid invoice has a payment date"
    schema: billing
    sql: SELECT id FROM invoices WHERE status = 'paid' AND paid_at IS NULL
```

`svidoq --config acme checks` prints only the violated ones, and exits 0 only
when every check ran and came back empty. They take the same path as `query`:
parser, read-only transaction, row cap, timeout.

Run `svidoq skill` for the full agent reference.

## Flags

| Flag | Description |
|---|---|
| `--config <name>` | **Required.** Profile (workspace); or `SVIDOQ_CONFIG` |
| `--env <name>` | Environment inside the profile (default: its `default_env`) |
| `--format table\|json\|csv\|tsv` | Output format (default `table`) |
| `--json` | Alias for `--format json` |
| `--limit N` | Row cap for this query, clamped at the environment's `max_limit` |
| `--timeout 10s` | Per-query deadline, enforced on the server (see above), clamped at the environment's `max_timeout` |
| `--quiet` | Suppress the target line and row count on stderr |
| `--bytea-hex N` | PostgreSQL: show the first N bytes of a `bytea` value as hex (default: its length only) |

## Supported databases

MySQL, MariaDB and PostgreSQL (tested on 18). An environment, or a schema
inside it, names its engine with `driver: postgres`; the default stays MySQL,
and one profile may hold both — useful while a database moves from one to the
other.

On PostgreSQL the same two layers hold. Layer 1 is libpg_query — the server's
own grammar, compiled to WebAssembly so the binary stays pure Go — with every
node of the tree visited and a deny-list of functions with side effects
(`pg_read_file`, `dblink`, `pg_sleep`, advisory locks, `nextval`,
`query_to_xml`, …). Layer 2 is `BEGIN TRANSACTION READ ONLY`, with
`statement_timeout` and `lock_timeout` set per transaction and a cancel request
when the client deadline comes first. `svidoq skill` has the full lists.

The driver sits behind an interface (`internal/datasource`), so another engine
is a new package rather than a rewrite — but only what is actually tested is
claimed here.

## Development

```bash
make test          # go test ./... — hermetic, no network, no database
make integration   # spins up MySQL 8.4 and MariaDB 10.6 in Docker, runs the live suite on each, directly and over SSH
make integration-postgres  # the same for PostgreSQL 18
make vet
make fmt
make build
```

The unit suite never touches a database. The integration suite is skipped
unless `SVIDOQ_TEST_DSN` is set, and it is the one that proves the second
layer: it runs writes through the transaction *deliberately bypassing the
validator* and asserts the server refuses them. It also checks that a timed-out
statement is gone from `PROCESSLIST`, both via the server cap and via
`KILL QUERY` alone. `SVIDOQ_TEST_VIA_SSH=1` runs the same suite through an
in-process SSH server that permits only the database's address; the unit suite
uses that server too, to check the tunnel refuses unknown and changed host keys
and asks for nothing but forwards.

## Contributing

Issues and pull requests are welcome — see [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE) © Mykola Klitovchenko
