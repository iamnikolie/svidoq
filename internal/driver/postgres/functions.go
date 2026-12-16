package postgres

import (
	"sort"
	"strings"
)

// deniedFunctions is the one list of functions layer 1 refuses by name, at
// any depth, schema-qualified or not. A name ending in "*" is a prefix. The
// read-only transaction still stands behind it; this list exists for what that
// transaction does not stop: the server's file system, locks, other servers,
// side effects outside table writes, and SQL hidden inside a string argument.
//
// A function with a side effect that is missing here is a bug: report it.
var deniedFunctions = []struct{ name, why string }{
	// The server's file system.
	{"pg_read_file", "reads a file on the server"},
	{"pg_read_binary_file", "reads a file on the server"},
	{"pg_ls_dir", "lists a directory on the server"},
	{"pg_ls_*dir", "lists a directory on the server"},
	{"pg_stat_file", "reads file metadata on the server"},
	{"pg_file_*", "writes or removes a file on the server (adminpack)"},
	{"lo_import", "reads a file on the server into a large object"},
	{"lo_export", "writes a file on the server"},
	{"lo_*", "creates, opens or changes a large object (only lo_get is a plain read)"},
	{"lowrite", "writes a large object"},
	{"loread", "reads through a large-object descriptor, which is session state"},

	// Other servers.
	{"dblink*", "connects to another server"},

	// Locks, waiting, other sessions.
	{"pg_sleep*", "holds the connection and its snapshot"},
	{"pg_advisory_lock*", "takes an advisory lock"},
	{"pg_advisory_xact_lock*", "takes an advisory lock"},
	{"pg_try_advisory*", "takes an advisory lock"},
	{"pg_terminate_backend", "ends another session"},
	{"pg_cancel_backend", "cancels another session's statement"},

	// Server state.
	{"pg_reload_conf", "reloads the server configuration"},
	{"pg_rotate_logfile", "rotates the server log"},
	{"pg_switch_wal", "forces a WAL switch"},
	{"pg_promote", "promotes a standby"},
	{"pg_backup_*", "starts or stops a backup"},
	{"pg_wal_replay_*", "pauses or resumes recovery"},
	{"pg_stat_reset*", "resets statistics"},
	{"pg_log_backend_memory_contexts", "writes to the server log"},
	{"pg_replication_*", "changes replication state"},
	{"pg_create_*", "creates a replication slot or a restore point"},
	{"pg_drop_*", "drops a replication slot"},
	{"pg_copy_*", "copies a replication slot"},
	{"pg_logical_emit_message", "writes to the WAL"},
	{"pg_logical_slot_*", "advances a replication slot"},
	{"pg_import_system_collations", "creates collations"},

	// Session state and side effects a read-only transaction allows.
	{"set_config", "changes a session setting"},
	{"pg_notify", "sends a notification"},
	{"nextval", "advances a sequence"},
	{"setval", "sets a sequence"},

	// SQL given as text, run out of the validator's sight.
	{"query_to_xml*", "runs SQL given as text"},
	{"table_to_xml*", "runs SQL over a table named as text"},
	{"cursor_to_xml*", "reads from a cursor, which is session state"},
	{"schema_to_xml*", "runs SQL over a schema named as text"},
	{"database_to_xml*", "runs SQL over the whole database"},
	{"ts_stat", "runs SQL given as text"},
	{"ts_rewrite", "may run SQL given as text"},
	{"crosstab*", "runs SQL given as text (tablefunc)"},
	{"connectby", "runs SQL over a table named as text (tablefunc)"},
}

// allowedFunctions are exact names a prefix above would otherwise catch.
var allowedFunctions = map[string]bool{
	"lo_get": true, // returns a large object's bytes; a plain read
}

// deniedFunction returns why name is refused, or "" when it is not.
func deniedFunction(name string) string {
	if name == "" || allowedFunctions[name] {
		return ""
	}

	for _, d := range deniedFunctions {
		if matchName(d.name, name) {
			return d.why
		}
	}

	return ""
}

// matchName matches a deny-list entry: exact, or a "*" standing for any run
// of characters (at the end, or in the middle as in pg_ls_*dir).
func matchName(pattern, name string) bool {
	head, tail, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == name
	}

	return len(name) >= len(head)+len(tail) && strings.HasPrefix(name, head) && strings.HasSuffix(name, tail)
}

// DeniedFunctions lists the deny-list entries, sorted, for the reference.
func DeniedFunctions() []string {
	out := make([]string, 0, len(deniedFunctions))
	for _, d := range deniedFunctions {
		out = append(out, d.name)
	}

	sort.Strings(out)

	return out
}
