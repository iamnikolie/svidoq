// Package config loads a svidoq profile.
//
// A profile is a directory under ~/.svidoq (override with SVIDOQ_HOME) holding
// one config.yaml, exactly like the sibling CLIs' ~/.gl/<profile>/ and
// ~/.slk/<profile>/. One profile is one workspace: a job, a client, a personal
// machine. Nothing about a workspace lives in this repository.
//
// Inside a profile, an environment describes a *server* and a schema describes
// a *database on it*, so six schemas across three environments are nine config
// entries rather than eighteen. Field resolution runs innermost-first:
// per-environment schema override, then the top-level schema, then the
// environment, then the built-in default.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Built-in defaults. Limit is deliberately small: the common failure mode of a
// database in an agent loop is not a dropped table, it is fifty thousand rows
// landing in a context window.
const (
	DefaultLimit    = 200
	DefaultMaxLimit = 5000
	DefaultTimeout  = 30 * time.Second
	// DefaultMaxTimeout is the longest --timeout an environment allows when it
	// sets no max_timeout: a statement holding locks or load on a production
	// server is bounded even when the caller asks for more.
	DefaultMaxTimeout = 5 * time.Minute
	ConnectTimeout    = 10 * time.Second
	DefaultPort       = 3306
	DefaultDriver     = "mysql"
	// DefaultPostgresPort is the port of a postgres environment that names none.
	DefaultPostgresPort = 5432
	// DefaultSearchPath is the schema list a postgres database is read through
	// when its schema entry names none.
	DefaultSearchPath = "public"
	DefaultSSHPort    = 22

	// DefaultKnownHosts is where an ssh block's host key is looked up when it
	// names no known_hosts file of its own.
	DefaultKnownHosts = "~/.ssh/known_hosts"
)

var (
	// ErrNoProfile is returned when no profile was selected.
	ErrNoProfile = errors.New("no profile selected")
	// ErrUnknownEnvironment is returned when a requested environment is absent.
	ErrUnknownEnvironment = errors.New("unknown environment")
	// ErrUnknownSchema is returned when a requested schema is absent.
	ErrUnknownSchema = errors.New("unknown schema")
	// ErrIncomplete marks a target that cannot produce a DSN.
	ErrIncomplete = errors.New("incomplete configuration")
)

// Schema is one database on the environment's server.
type Schema struct {
	Description string `yaml:"description"`

	// Database defaults to the schema's key in the map.
	Database string `yaml:"database"`

	// Driver overrides the environment's engine for this schema: during a
	// migration one workspace holds the old MySQL database and the new
	// PostgreSQL one side by side.
	Driver string `yaml:"driver"`

	// SearchPath is the PostgreSQL schema list names are resolved in, comma
	// separated; default "public". Ignored by MySQL.
	SearchPath string `yaml:"search_path"`

	// Connection overrides, for a schema that does not live with the others.
	Host            string `yaml:"host"`
	Port            int    `yaml:"port"`
	User            string `yaml:"user"`
	Password        string `yaml:"password"`
	PasswordEnv     string `yaml:"password_env"`
	PasswordCommand string `yaml:"password_command"`
	Params          string `yaml:"params"`

	// URL is a full DSN escape hatch. When set it is used verbatim and every
	// other connection field on this schema is ignored.
	URL string `yaml:"url"`
}

// Environment is a server: one host, one credential, one set of limits.
type Environment struct {
	Driver          string `yaml:"driver"`
	Host            string `yaml:"host"`
	Port            int    `yaml:"port"`
	User            string `yaml:"user"`
	Password        string `yaml:"password"`
	PasswordEnv     string `yaml:"password_env"`
	PasswordCommand string `yaml:"password_command"`
	Params          string `yaml:"params"`

	Limit    int           `yaml:"limit"`
	MaxLimit int           `yaml:"max_limit"`
	Timeout  time.Duration `yaml:"timeout"`
	// MaxTimeout caps --timeout the way MaxLimit caps --limit.
	MaxTimeout time.Duration `yaml:"max_timeout"`

	// Discover makes every database the server shows this user a schema, with
	// no entry per database: the grant, not the file, decides what is
	// readable, so a database created tomorrow needs no config edit. Listed
	// schemas still contribute descriptions and overrides.
	Discover bool `yaml:"discover"`

	// SSH, when set, reaches the server through an SSH connection svidoq opens
	// itself: host and port above are then the database's address as seen
	// from the SSH host (often 127.0.0.1:3306), not from this machine.
	SSH *SSH `yaml:"ssh"`

	// Schemas overrides top-level schema entries for this environment only.
	Schemas map[string]Schema `yaml:"schemas"`
}

// SSH is the host an environment's connections are forwarded through. The
// forward is opened in-process for one command and closed when it ends; the
// host key must already be in known_hosts, and nothing is ever written there.
type SSH struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	User string `yaml:"user"`

	// Key is a private key file; ~ is expanded. Optional when ssh-agent holds
	// the key, which is then used to sign the login and never forwarded.
	Key string `yaml:"key"`

	// KnownHosts is the file the host key is checked against, default
	// ~/.ssh/known_hosts. An unknown or changed key refuses the connection.
	KnownHosts string `yaml:"known_hosts"`
}

// String names the SSH hop for display: user@host:port.
func (s *SSH) String() string {
	return fmt.Sprintf("%s@%s", s.User, net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
}

// Config is one profile.
type Config struct {
	DefaultEnv   string                 `yaml:"default_env"`
	Environments map[string]Environment `yaml:"environments"`
	Schemas      map[string]Schema      `yaml:"schemas"`

	profile string
	path    string
}

// Target is a fully resolved connection: everything needed to run one query.
type Target struct {
	Profile     string
	Env         string
	Schema      string
	Description string
	Driver      string
	DSN         string
	Limit       int
	MaxLimit    int
	Timeout     time.Duration
	MaxTimeout  time.Duration

	// SearchPath is the PostgreSQL schema list, empty for MySQL.
	SearchPath string

	// SSH is the hop the connection is forwarded through, nil for a direct
	// connection. Defaults are filled in.
	SSH *SSH

	// Display is the DSN with the password replaced, safe to print.
	Display string
}

// Home returns the base directory holding every profile.
func Home() (string, error) {
	if h := os.Getenv("SVIDOQ_HOME"); h != "" {
		return h, nil
	}

	u, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}

	return filepath.Join(u, ".svidoq"), nil
}

// profileName is what a profile may be called: one directory under Home, so
// a name from --config or SVIDOQ_CONFIG can never reach a config.yaml (and its
// password_command) somewhere else on disk.
var profileName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Dir returns a profile's directory.
func Dir(profile string) (string, error) {
	if profile == "" {
		return "", ErrNoProfile
	}

	if !profileName.MatchString(profile) || profile == "." || profile == ".." {
		return "", fmt.Errorf("profile name %q: use letters, digits, '.', '_' and '-' only", profile)
	}

	base, err := Home()
	if err != nil {
		return "", err
	}

	return filepath.Join(base, profile), nil
}

// Path returns a profile's config file path.
func Path(profile string) (string, error) {
	dir, err := Dir(profile)
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "config.yaml"), nil
}

// Profiles lists the profiles that exist on disk, sorted.
func Profiles() ([]string, error) {
	base, err := Home()
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("read %s: %w", base, err)
	}

	var out []string

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		if _, statErr := os.Stat(filepath.Join(base, e.Name(), "config.yaml")); statErr == nil {
			out = append(out, e.Name())
		}
	}

	sort.Strings(out)

	return out, nil
}

// Load reads a profile from disk.
func Load(profile string) (*Config, error) {
	path, err := Path(profile)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	if err := checkMode(path); err != nil {
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.profile = profile
	cfg.path = path

	if cfg.Environments == nil {
		cfg.Environments = map[string]Environment{}
	}

	if cfg.Schemas == nil {
		cfg.Schemas = map[string]Schema{}
	}

	return &cfg, nil
}

// checkMode refuses a config that someone else could have edited or swapped:
// its password_command runs as this user. That covers the file and the two
// directories above it — the profile and Home — since whoever may write a
// directory may replace the file in it. Each must belong to this user (or
// root) and be writable by no one else. Windows has no such mode bits.
func checkMode(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}

	profileDir := filepath.Dir(path)

	for _, p := range []string{path, profileDir, filepath.Dir(profileDir)} {
		info, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("stat %s: %w", p, err)
		}

		if perm := info.Mode().Perm(); perm&0o022 != 0 {
			return fmt.Errorf("%s is writable by others (mode %04o); refusing the config %s, whose password_command "+
				"would run as you — run chmod go-w %s", p, perm, path, p)
		}

		if uid, ok := owner(info); ok && uid != os.Getuid() && uid != 0 {
			return fmt.Errorf("%s belongs to another user (uid %d); refusing the config %s, whose password_command "+
				"would run as you", p, uid, path)
		}
	}

	return nil
}

// Profile returns the loaded profile name.
func (c *Config) Profile() string { return c.profile }

// SourcePath returns the file this config was read from.
func (c *Config) SourcePath() string { return c.path }

// ResolveEnv returns the effective environment name: the request, else the
// configured default. An empty result means the caller must pass --env.
func (c *Config) ResolveEnv(requested string) string {
	if requested != "" {
		return requested
	}

	return c.DefaultEnv
}

// EnvNames returns configured environment names, sorted.
func (c *Config) EnvNames() []string {
	names := make([]string, 0, len(c.Environments))
	for name := range c.Environments {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// SchemaNames returns the schemas visible in an environment, sorted. It is the
// union of the top-level schemas and any the environment adds.
func (c *Config) SchemaNames(env string) ([]string, error) {
	e, name, err := c.environment(env)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	for n := range c.Schemas {
		seen[n] = true
	}

	for n := range e.Schemas {
		seen[n] = true
	}

	_ = name

	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}

	sort.Strings(out)

	return out, nil
}

func (c *Config) environment(requested string) (Environment, string, error) {
	name := c.ResolveEnv(requested)
	if name == "" {
		return Environment{}, "", fmt.Errorf("%w: no --env given and no default_env in %s (configured: %s)",
			ErrUnknownEnvironment, c.path, strings.Join(c.EnvNames(), ", "))
	}

	e, ok := c.Environments[name]
	if !ok {
		return Environment{}, "", fmt.Errorf("%w: %q (configured: %s)",
			ErrUnknownEnvironment, name, strings.Join(c.EnvNames(), ", "))
	}

	return e, name, nil
}

// Discovers reports whether an environment lists its schemas from the server.
func (c *Config) Discovers(env string) bool {
	e, _, err := c.environment(env)

	return err == nil && e.Discover
}

// systemSchemas are the server's own databases. Discovery never lists them:
// they are not what a workspace is about.
var systemSchemas = map[string]bool{
	"information_schema": true,
	"mysql":              true,
	"performance_schema": true,
	"sys":                true,
}

// plainDatabaseName is what discovery will dial. A discovered name comes from
// the command line and lands in the DSN path, so anything that could end that
// path — "?", "/", ")" — and smuggle in driver parameters is refused outright.
var plainDatabaseName = regexp.MustCompile(`^[A-Za-z0-9_$-]{1,64}$`)

// WithDiscovered returns the environment's schema names merged with the
// databases the server listed, sorted. A database already reachable through a
// configured schema — by name or through its database field — is not listed
// twice, and system schemas are dropped.
func (c *Config) WithDiscovered(env string, databases []string) ([]string, error) {
	names, err := c.SchemaNames(env)
	if err != nil {
		return nil, err
	}

	e, _, err := c.environment(env)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}

	for _, n := range names {
		seen[n] = true
		seen[mergeSchema(c.Schemas[n], e.Schemas[n]).Database] = true
	}

	for _, db := range databases {
		if seen[db] || systemSchemas[db] || !plainDatabaseName.MatchString(db) {
			continue
		}

		seen[db] = true

		names = append(names, db)
	}

	sort.Strings(names)

	return names, nil
}

// Resolve produces the connection target for one schema in one environment.
func (c *Config) Resolve(env, schema string) (*Target, error) {
	e, envName, err := c.environment(env)
	if err != nil {
		return nil, err
	}

	base, hasBase := c.Schemas[schema]
	override, hasOverride := e.Schemas[schema]

	if !hasBase && !hasOverride {
		names, _ := c.SchemaNames(envName)

		if !e.Discover {
			return nil, fmt.Errorf("%w: %q in environment %q (configured: %s)",
				ErrUnknownSchema, schema, envName, strings.Join(names, ", "))
		}

		if !plainDatabaseName.MatchString(schema) {
			return nil, fmt.Errorf("%w: %q in environment %q is not a plain database name, so discovery will not dial it",
				ErrUnknownSchema, schema, envName)
		}
	}

	return c.target(e, envName, schema, mergeSchema(base, override))
}

// ServerTarget resolves an environment's server with no database selected.
// Discovery connects here to ask which databases exist.
func (c *Config) ServerTarget(env string) (*Target, error) {
	e, envName, err := c.environment(env)
	if err != nil {
		return nil, err
	}

	return c.target(e, envName, "", Schema{})
}

// target composes a connection from a merged schema over its environment. An
// empty schema name means the server itself, with no default database.
func (c *Config) target(e Environment, envName, schema string, s Schema) (*Target, error) {
	subject := fmt.Sprintf("environment %q", envName)
	if schema != "" {
		subject = fmt.Sprintf("schema %q in environment %q", schema, envName)
	}

	t := &Target{
		Profile:     c.profile,
		Env:         envName,
		Schema:      schema,
		Description: s.Description,
		Driver:      NormalizeDriver(firstNonEmpty(s.Driver, e.Driver, DefaultDriver)),
		Limit:       firstPositive(e.Limit, DefaultLimit),
		MaxLimit:    firstPositive(e.MaxLimit, DefaultMaxLimit),
		Timeout:     e.Timeout,
		MaxTimeout:  e.MaxTimeout,
	}

	if t.Timeout <= 0 {
		t.Timeout = DefaultTimeout
	}

	if t.MaxTimeout <= 0 {
		t.MaxTimeout = DefaultMaxTimeout
	}

	if t.MaxTimeout < t.Timeout {
		t.MaxTimeout = t.Timeout
	}

	if t.MaxLimit < t.Limit {
		t.MaxLimit = t.Limit
	}

	if e.SSH != nil {
		hop, err := resolveSSH(*e.SSH, subject)
		if err != nil {
			return nil, err
		}

		t.SSH = hop
	}

	if t.Driver == DriverPostgres {
		t.SearchPath = firstNonEmpty(s.SearchPath, DefaultSearchPath)
	}

	if s.URL != "" {
		t.DSN = s.URL
		t.Display = withHop(redactDSN(t.DSN), t.SSH)

		if t.Driver == DriverPostgres {
			t.Display = withHop(postgresDisplay(t.DSN), t.SSH)
		}

		return t, nil
	}

	host := firstNonEmpty(s.Host, e.Host)
	if host == "" {
		return nil, fmt.Errorf("%w: no host for %s", ErrIncomplete, subject)
	}

	user := firstNonEmpty(s.User, e.User)
	if user == "" {
		return nil, fmt.Errorf("%w: no user for %s", ErrIncomplete, subject)
	}

	password, err := resolvePassword(s, e, envName)
	if err != nil {
		return nil, err
	}

	database := firstNonEmpty(s.Database, schema)
	params := firstNonEmpty(s.Params, e.Params)

	if t.Driver == DriverPostgres {
		port := firstPositive(s.Port, e.Port, DefaultPostgresPort)
		t.DSN = postgresDSN(user, password, host, port, database, params)
		t.Display = withHop(postgresDisplay(t.DSN), t.SSH)

		return t, nil
	}

	port := firstPositive(s.Port, e.Port, DefaultPort)

	t.DSN = mysqlDSN(user, password, host, port, database, params)
	t.Display = withHop(mysqlDSN(user, "", host, port, database, params), t.SSH)

	return t, nil
}

// resolveSSH checks an ssh block and fills its defaults.
func resolveSSH(s SSH, subject string) (*SSH, error) {
	if s.Host == "" {
		return nil, fmt.Errorf("%w: ssh block has no host for %s", ErrIncomplete, subject)
	}

	if s.User == "" {
		return nil, fmt.Errorf("%w: ssh block has no user for %s", ErrIncomplete, subject)
	}

	if s.Port < 0 || s.Port > 65535 {
		return nil, fmt.Errorf("%w: ssh port %d out of range for %s", ErrIncomplete, s.Port, subject)
	}

	s.Port = firstPositive(s.Port, DefaultSSHPort)
	s.KnownHosts = firstNonEmpty(s.KnownHosts, DefaultKnownHosts)

	return &s, nil
}

// withHop appends the SSH hop to a display DSN, so the target line says how
// the server is reached and not only what it is called there.
func withHop(display string, hop *SSH) string {
	if hop == nil {
		return display
	}

	return display + " via ssh " + hop.String()
}

// resolvePassword prefers, in order: the schema's password, then the
// environment's, then SVIDOQ_PASSWORD_<ENV>. Within each level: a literal, an
// environment variable named by password_env, or the output of
// password_command.
//
// A literal is used exactly as written — no variable expansion. Expanding it
// would silently truncate every password containing a dollar sign, which is a
// very ordinary thing for a generated password to contain. Sourcing from the
// environment is therefore its own explicit field rather than a syntax hidden
// inside the value.
func resolvePassword(s Schema, e Environment, envName string) (string, error) {
	for _, src := range []struct{ literal, fromEnv, command string }{
		{s.Password, s.PasswordEnv, s.PasswordCommand},
		{e.Password, e.PasswordEnv, e.PasswordCommand},
	} {
		if src.literal != "" {
			return src.literal, nil
		}

		if src.fromEnv != "" {
			v := os.Getenv(src.fromEnv)
			if v == "" {
				return "", fmt.Errorf("%w: password_env names %s, which is empty or unset", ErrIncomplete, src.fromEnv)
			}

			return v, nil
		}

		if src.command != "" {
			out, err := runPasswordCommand(src.command)
			if err != nil {
				return "", err
			}

			return out, nil
		}
	}

	if v := os.Getenv("SVIDOQ_PASSWORD_" + envVarPart(envName)); v != "" {
		return v, nil
	}

	return "", nil
}

// runPasswordCommand shells out to a secret manager. The command's stdout is
// the password, with trailing whitespace trimmed; stderr is surfaced on
// failure because "op: not signed in" is the answer nine times out of ten.
func runPasswordCommand(command string) (string, error) {
	cmd := exec.Command("sh", "-c", command)

	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("password_command failed: %s: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}

		return "", fmt.Errorf("password_command failed: %w", err)
	}

	return strings.TrimRight(string(out), "\r\n \t"), nil
}

// mergeSchema layers an environment-specific override over the base schema.
func mergeSchema(base, override Schema) Schema {
	out := base
	out.Description = firstNonEmpty(override.Description, base.Description)
	out.Database = firstNonEmpty(override.Database, base.Database)
	out.Host = firstNonEmpty(override.Host, base.Host)
	out.User = firstNonEmpty(override.User, base.User)
	out.Password = firstNonEmpty(override.Password, base.Password)
	out.PasswordEnv = firstNonEmpty(override.PasswordEnv, base.PasswordEnv)
	out.PasswordCommand = firstNonEmpty(override.PasswordCommand, base.PasswordCommand)
	out.Params = firstNonEmpty(override.Params, base.Params)
	out.Driver = firstNonEmpty(override.Driver, base.Driver)
	out.SearchPath = firstNonEmpty(override.SearchPath, base.SearchPath)
	out.URL = firstNonEmpty(override.URL, base.URL)
	out.Port = firstPositive(override.Port, base.Port)

	return out
}

// mysqlDSN builds a go-sql-driver DSN. parseTime is forced on so DATETIME
// columns arrive as time.Time rather than []byte.
func mysqlDSN(user, password, host string, port int, database, params string) string {
	var b strings.Builder

	b.WriteString(user)

	if password != "" {
		b.WriteString(":")
		b.WriteString(password)
	}

	fmt.Fprintf(&b, "@tcp(%s:%d)/%s?parseTime=true", host, port, database)

	if params != "" {
		b.WriteString("&")
		b.WriteString(strings.TrimPrefix(params, "&"))
	}

	return b.String()
}

// DriverPostgres is the engine name a postgres target carries, whichever
// spelling the profile used.
const DriverPostgres = "postgres"

// NormalizeDriver folds the accepted spellings of an engine into one name.
func NormalizeDriver(name string) string {
	switch strings.ToLower(name) {
	case "postgres", "postgresql", "pg":
		return DriverPostgres
	default:
		return name
	}
}

// postgresDSN builds a postgres:// URL. The user and password are escaped by
// net/url, so a generated password with "@" or "/" in it stays a password.
// An empty database is the server itself; the driver then connects to the
// "postgres" maintenance database, the one every server has.
func postgresDSN(user, password, host string, port int, database, params string) string {
	u := url.URL{
		Scheme:   "postgres",
		Host:     net.JoinHostPort(host, strconv.Itoa(port)),
		Path:     "/" + database,
		RawQuery: strings.TrimPrefix(params, "&"),
	}

	if password != "" {
		u.User = url.UserPassword(user, password)
	} else {
		u.User = url.User(user)
	}

	return u.String()
}

// postgresDisplay is the target line for a postgres URL: the engine, then
// user@host:port/database, with no password and no parameters.
func postgresDisplay(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" {
		return "postgres (unparsable url)"
	}

	user := ""
	if u.User != nil {
		user = u.User.Username() + "@"
	}

	return "postgres " + user + u.Host + u.Path
}

// redactDSN masks the password in a user:pass@... DSN for display.
func redactDSN(dsn string) string {
	at := strings.LastIndex(dsn, "@")
	if at < 0 {
		return dsn
	}

	colon := strings.Index(dsn[:at], ":")
	if colon < 0 {
		return dsn
	}

	return dsn[:colon] + ":***" + dsn[at:]
}

func envVarPart(name string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}

	return 0
}
