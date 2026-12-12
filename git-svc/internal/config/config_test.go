package config

import (
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// dsn has no password, so it is not a credential.
const dsn = "postgres://git2@localhost:5432/git2"

func TestParse(t *testing.T) {
	// An absolute path on the current OS ("/srv/git" is not absolute on Windows).
	root := t.TempDir()

	valid := func() map[string]string {
		return map[string]string{
			EnvPostgresDSN: dsn,
			EnvStorageRoot: root,
		}
	}

	tests := []struct {
		name    string
		env     func() map[string]string
		want    Config
		wantErr []string // substrings that must all appear in the error
	}{
		{
			name: "defaults, BundleService off",
			env:  valid,
			want: Config{
				GRPCAddr:         DefaultGRPCAddr,
				HTTPAddr:         DefaultHTTPAddr,
				PostgresDSN:      dsn,
				PostgresMaxConns: DefaultPostgresMaxConns,
				StorageRoot:      root,
				LogLevel:         slog.LevelInfo,
				MaxRestoreSize:   DefaultMaxRestoreSize,
				MaxLFSObjectSize: DefaultMaxLFSObjectSize,
				OutboxRetention:  DefaultOutboxRetention,
			},
		},
		{
			name: "all set",
			env: func() map[string]string {
				e := valid()
				e[EnvGRPCAddr] = "127.0.0.1:7000"
				e[EnvBackupAddr] = "127.0.0.1:7001"
				e[EnvHTTPAddr] = "127.0.0.1:7080"
				e[EnvPostgresMaxConns] = "25"
				e[EnvDev] = "true"
				e[EnvLogLevel] = "debug"
				e[EnvStorageRoot] = root + string(filepath.Separator) + "sub" + string(filepath.Separator) + ".."
				e[EnvEventSinks] = "ci-svc:9090=git.v1.RepositoryPushed"
				e[EnvMaxRestoreSize] = "1048576"
				e[EnvMaxLFSObjectSize] = "2048"
				e[EnvOutboxRetention] = "30d"
				return e
			},
			want: Config{
				GRPCAddr:         "127.0.0.1:7000",
				BackupAddr:       "127.0.0.1:7001",
				HTTPAddr:         "127.0.0.1:7080",
				PostgresDSN:      dsn,
				PostgresMaxConns: 25,
				StorageRoot:      root, // cleaned
				Dev:              true,
				LogLevel:         slog.LevelDebug,
				EventSinks:       []EventSink{{Addr: "ci-svc:9090", Types: []string{"git.v1.RepositoryPushed"}}},
				MaxRestoreSize:   1 << 20,
				MaxLFSObjectSize: 2048,
				OutboxRetention:  30 * 24 * time.Hour,
			},
		},
		{
			name: "blank event sinks mean none",
			env: func() map[string]string {
				e := valid()
				e[EnvEventSinks] = "  "
				return e
			},
			want: Config{
				GRPCAddr:         DefaultGRPCAddr,
				HTTPAddr:         DefaultHTTPAddr,
				PostgresDSN:      dsn,
				PostgresMaxConns: DefaultPostgresMaxConns,
				StorageRoot:      root,
				LogLevel:         slog.LevelInfo,
				MaxRestoreSize:   DefaultMaxRestoreSize,
				MaxLFSObjectSize: DefaultMaxLFSObjectSize,
				OutboxRetention:  DefaultOutboxRetention,
			},
		},
		{
			name: "empty backup address turns BundleService off",
			env: func() map[string]string {
				e := valid()
				e[EnvBackupAddr] = ""
				return e
			},
			want: Config{
				GRPCAddr:         DefaultGRPCAddr,
				HTTPAddr:         DefaultHTTPAddr,
				PostgresDSN:      dsn,
				PostgresMaxConns: DefaultPostgresMaxConns,
				StorageRoot:      root,
				LogLevel:         slog.LevelInfo,
				MaxRestoreSize:   DefaultMaxRestoreSize,
				MaxLFSObjectSize: DefaultMaxLFSObjectSize,
				OutboxRetention:  DefaultOutboxRetention,
			},
		},
		{
			name: "backup address on the gRPC port",
			env: func() map[string]string {
				e := valid()
				e[EnvBackupAddr] = DefaultGRPCAddr
				return e
			},
			wantErr: []string{EnvBackupAddr + ": must differ from"},
		},
		{
			name:    "missing required",
			env:     func() map[string]string { return map[string]string{} },
			wantErr: []string{EnvPostgresDSN + ": required", EnvStorageRoot + ": required"},
		},
		{
			name: "relative storage root",
			env: func() map[string]string {
				e := valid()
				e[EnvStorageRoot] = filepath.Join("data", "repos")
				return e
			},
			wantErr: []string{EnvStorageRoot + ": must be an absolute path"},
		},
		{
			name: "bad values reported together",
			env: func() map[string]string {
				e := valid()
				e[EnvGRPCAddr] = "9090"
				e[EnvHTTPAddr] = "localhost"
				e[EnvPostgresMaxConns] = "0"
				e[EnvDev] = "maybe"
				e[EnvLogLevel] = "loud"
				e[EnvEventSinks] = "ci-svc"
				e[EnvMaxRestoreSize] = "10GiB"
				e[EnvMaxLFSObjectSize] = "-5"
				e[EnvBackupAddr] = "backup"
				e[EnvOutboxRetention] = "a week"
				return e
			},
			wantErr: []string{EnvGRPCAddr, EnvBackupAddr, EnvMaxRestoreSize + ": must be a number of bytes", EnvMaxLFSObjectSize + ": must be a number of bytes", EnvOutboxRetention, EnvHTTPAddr, EnvPostgresMaxConns + ": must be a number from 1 to 1000", EnvDev + ": must be a boolean", EnvLogLevel, EnvEventSinks},
		},
		{
			name: "restore limit of zero",
			env: func() map[string]string {
				e := valid()
				e[EnvMaxRestoreSize] = "0"
				return e
			},
			wantErr: []string{EnvMaxRestoreSize + ": must be a number of bytes, at least 1"},
		},
		{
			name: "LFS object limit of zero",
			env: func() map[string]string {
				e := valid()
				e[EnvMaxLFSObjectSize] = "0"
				return e
			},
			wantErr: []string{EnvMaxLFSObjectSize + ": must be a number of bytes, at least 1"},
		},
		{
			name: "max conns too large",
			env: func() map[string]string {
				e := valid()
				e[EnvPostgresMaxConns] = "5000"
				return e
			},
			wantErr: []string{EnvPostgresMaxConns},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := tt.env()
			got, err := parse(func(k string) (string, bool) {
				v, ok := env[k]
				return v, ok
			})

			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatalf("parse() error = nil, want error containing %q", tt.wantErr)
				}
				for _, s := range tt.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("parse() error = %q, want it to contain %q", err, s)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("parse() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parse() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseEventSinks(t *testing.T) {
	const pushed, created = "git.v1.RepositoryPushed", "git.v1.RepositoryCreated"
	tests := []struct {
		name    string
		in      string
		want    []EventSink
		wantErr []string // substrings that must all appear in the error
	}{
		{
			name: "one subscriber",
			in:   "ci-svc:9090=git.v1.RepositoryPushed",
			want: []EventSink{{Addr: "ci-svc:9090", Types: []string{pushed}}},
		},
		{
			name: "several subscribers and types, with spaces and empty entries",
			in:   " ci-svc:9090 = git.v1.RepositoryPushed ,, dash-api:9090=git.v1.RepositoryCreated|git.v1.RepositoryPushed ",
			want: []EventSink{
				{Addr: "ci-svc:9090", Types: []string{pushed}},
				{Addr: "dash-api:9090", Types: []string{created, pushed}},
			},
		},
		{
			name:    "no types",
			in:      "ci-svc:9090",
			wantErr: []string{`"ci-svc:9090": want host:port=type|type`},
		},
		{
			name:    "no port",
			in:      "ci-svc=git.v1.RepositoryPushed",
			wantErr: []string{`"ci-svc=git.v1.RepositoryPushed"`},
		},
		{
			name:    "empty type",
			in:      "ci-svc:9090=git.v1.RepositoryPushed|",
			wantErr: []string{"ci-svc:9090: empty event type"},
		},
		{
			name:    "a type git-svc does not write",
			in:      "ci-svc:9090=git.v1.RepositoryPushd",
			wantErr: []string{`unknown event type "git.v1.RepositoryPushd"`, pushed},
		},
		{
			name:    "the same type twice",
			in:      "ci-svc:9090=git.v1.RepositoryPushed|git.v1.RepositoryPushed",
			wantErr: []string{"ci-svc:9090: git.v1.RepositoryPushed is listed twice"},
		},
		{
			name:    "the same subscriber twice",
			in:      "ci-svc:9090=git.v1.RepositoryPushed,ci-svc:9090=git.v1.RepositoryCreated",
			wantErr: []string{"ci-svc:9090 is listed twice"},
		},
		{
			name:    "every problem at once",
			in:      "a:1=git.v1.Nope,b=git.v1.RepositoryPushed",
			wantErr: []string{`unknown event type "git.v1.Nope"`, `"b=git.v1.RepositoryPushed"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseEventSinks(tt.in)
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatalf("parseEventSinks() = %+v, want an error", got)
				}
				for _, s := range tt.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("parseEventSinks() error = %q, want it to contain %q", err, s)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("parseEventSinks() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseEventSinks() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseRetention(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want time.Duration // 0 means an error
	}{
		{"7d", 7 * 24 * time.Hour},
		{"1d", 24 * time.Hour},
		{"36h", 36 * time.Hour},
		{"90m", 90 * time.Minute},
		{"3650d", 3650 * 24 * time.Hour},
		{"87600h", 3650 * 24 * time.Hour},
		{"3651d", 0},
		{"87601h", 0},
		{"30m", 0},
		{"0d", 0},
		{"-1d", 0},
		{"1.5d", 0},
		{"7", 0},
		{"week", 0},
	} {
		got, err := parseRetention(tt.in)
		if (err != nil) != (tt.want == 0) || got != tt.want {
			t.Errorf("parseRetention(%q) = %v, %v; want %v", tt.in, got, err, tt.want)
		}
	}
}
