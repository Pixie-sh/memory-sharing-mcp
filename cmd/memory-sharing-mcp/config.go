package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// config is the JSON configuration file. Unknown fields are rejected. Paths must be
// absolute after a leading "~/" is expanded.
type config struct {
	Listen         string          `json:"listen"`
	Provider       string          `json:"provider"`
	Mnemosyne      mnemosyneConfig `json:"mnemosyne"`
	Mem0           mem0Config      `json:"mem0"`
	StateDir       string          `json:"state_dir"`
	Registry       string          `json:"registry"`
	CredentialsDir string          `json:"credentials_dir"`
	AllowForget    bool            `json:"allow_forget"`
	AllowSleep     bool            `json:"allow_sleep"`
	ProviderLog    bool            `json:"provider_log"`
	Endpoint       string          `json:"endpoint"`
	CredentialFile string          `json:"credential_file"`
	Next           *nextConfig     `json:"next"`
	// Sync makes this node the master that replicates with its peers.
	Sync *syncConfig `json:"sync"`
	// SyncServer lets the master's sync key replicate with this store.
	SyncServer *syncServerConfig `json:"sync_server"`
}

type syncPeer struct {
	Endpoint       string `json:"endpoint"`
	CredentialFile string `json:"credential_file"`
}

type syncConfig struct {
	Peers            []syncPeer `json:"peers"`
	Direction        string     `json:"direction"`         // pull, push, or both (default)
	Policy           string     `json:"policy"`            // flag (default) or last_writer_wins
	Interval         string     `json:"interval"`          // default 1h; "0" runs only on SIGUSR1
	OnStart          bool       `json:"on_start"`          // also run once at startup
	History          bool       `json:"history"`           // on first run, copy existing memories too
	PropagateDeletes bool       `json:"propagate_deletes"` // default false
	BatchSize        int        `json:"batch_size"`        // default 50, at most 200
	Retries          *int       `json:"retries"`           // default 3; 0 disables retries
	Timeout          string     `json:"timeout"`           // per peer request, default 60s

	interval, timeout time.Duration
}

type syncServerConfig struct {
	AcceptDeletes bool   `json:"accept_deletes"`
	Policy        string `json:"policy"`        // most permissive policy the master may ask for: flag (default) or last_writer_wins
	ApplyTimeout  string `json:"apply_timeout"` // default 2m

	applyTimeout time.Duration
}

type nextConfig struct {
	Endpoint       string  `json:"endpoint"`
	CredentialFile string  `json:"credential_file"`
	Timeout        string  `json:"timeout"`
	MinScore       float64 `json:"min_score"`

	timeout time.Duration
}

// mnemosyneConfig configures the "mnemosyne" provider.
type mnemosyneConfig struct {
	DataDir string `json:"data_dir"` // contains mnemosyne.db; required
	Python  string `json:"python"`   // interpreter of the mnemosyne-memory environment; required
	Session string `json:"session"`  // default "default", as Pi uses
	Version string `json:"version"`  // exact mnemosyne-memory version; default the tested one
}

// mem0Config configures the "mem0" provider.
type mem0Config struct {
	DataDir string `json:"data_dir"` // contains history.db; required
	Python  string `json:"python"`   // interpreter of the mem0ai environment; required
	UserID  string `json:"user_id"`  // mem0 user_id memories are scoped to; default "default"
	Version string `json:"version"`  // exact mem0ai version; default the tested one
	// Config is mem0's own configuration object (llm, embedder, vector_store),
	// passed through as is. Its vector_store is required: it says where
	// memories are stored. It may hold API keys.
	Config json.RawMessage `json:"config"`
	// Env is extra environment for mem0's process, which otherwise gets only
	// HOME: for example OLLAMA_HOST, HTTPS_PROXY, or a model cache path.
	Env map[string]string `json:"env"`
}

// configPath resolves the config file: the --config flag, then $MSM_CONFIG, then the
// default location. explicit reports whether the user named it, in which case it
// must exist: a mistyped path must not silently fall back to defaults.
func configPath(flagValue string) (path string, explicit bool, err error) {
	p := flagValue
	if p == "" {
		p = os.Getenv("MSM_CONFIG")
	}
	explicit = p != ""
	if p == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, err
		}
		p = filepath.Join(home, ".config", "memory-sharing-mcp", "config.json")
	}
	path, err = absPath(p)
	return path, explicit, err
}

// loadConfig reads path. A missing file yields the defaults; commands that need a
// field the defaults do not cover report it themselves.
func loadConfig(path string, explicit bool) (config, error) {
	var c config
	f, err := os.Open(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && explicit:
		return c, fmt.Errorf("config file %s does not exist", path)
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return c, err
	default:
		defer f.Close()
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
		if _, err := dec.Token(); err != io.EOF {
			return c, fmt.Errorf("%s: trailing data after the config object", path)
		}
	}
	return c, c.finish()
}

// finish applies defaults, expands and checks paths, and checks the listen address.
func (c *config) finish() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	def := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	def(&c.Listen, "127.0.0.1:8790")
	def(&c.Provider, "mnemosyne")
	def(&c.Endpoint, "http://"+c.Listen+"/mcp") // the same file serves both roles on one machine
	def(&c.StateDir, filepath.Join(home, ".local", "state", "memory-sharing-mcp"))
	def(&c.Registry, filepath.Join(c.StateDir, "keys.json"))
	def(&c.CredentialsDir, filepath.Join(home, ".config", "memory-sharing-mcp", "credentials"))
	for _, p := range []*string{&c.Mnemosyne.DataDir, &c.Mnemosyne.Python, &c.Mem0.DataDir, &c.Mem0.Python, &c.StateDir, &c.Registry, &c.CredentialsDir, &c.CredentialFile} {
		if *p == "" {
			continue
		}
		if *p, err = absPath(*p); err != nil {
			return err
		}
	}
	if n := c.Next; n != nil {
		if n.CredentialFile == "" {
			return errors.New("next.credential_file is required")
		}
		if n.CredentialFile, err = absPath(n.CredentialFile); err != nil {
			return fmt.Errorf("next.credential_file: %w", err)
		}
		def(&n.Timeout, "5s")
		if n.timeout, err = time.ParseDuration(n.Timeout); err != nil || n.timeout <= 0 {
			return errors.New("next.timeout must be a positive duration")
		}
		if n.MinScore < 0 {
			return errors.New("next.min_score must be nonnegative")
		}
	}
	if err := c.finishSync(); err != nil {
		return err
	}
	return checkLoopback(c.Listen)
}

func (c *config) finishSync() error {
	if s := c.SyncServer; s != nil {
		if s.ApplyTimeout == "" {
			s.ApplyTimeout = "2m"
		}
		var err error
		if s.applyTimeout, err = time.ParseDuration(s.ApplyTimeout); err != nil || s.applyTimeout <= 0 {
			return errors.New("sync_server.apply_timeout must be a positive duration")
		}
		if s.Policy == "" {
			s.Policy = "flag"
		}
		if s.Policy != "flag" && s.Policy != "last_writer_wins" {
			return errors.New("sync_server.policy must be flag or last_writer_wins")
		}
	}
	s := c.Sync
	if s == nil {
		return nil
	}
	var err error
	if len(s.Peers) == 0 {
		return errors.New("sync.peers needs at least one peer")
	}
	seen := map[string]bool{}
	for i := range s.Peers {
		p := &s.Peers[i]
		if p.Endpoint == "" || p.CredentialFile == "" {
			return fmt.Errorf("sync.peers[%d]: endpoint and credential_file are required", i)
		}
		if seen[p.Endpoint] {
			return fmt.Errorf("sync.peers[%d]: duplicate endpoint", i)
		}
		seen[p.Endpoint] = true
		if p.CredentialFile, err = absPath(p.CredentialFile); err != nil {
			return fmt.Errorf("sync.peers[%d].credential_file: %w", i, err)
		}
	}
	if s.Direction == "" {
		s.Direction = "both"
	}
	if s.Direction != "pull" && s.Direction != "push" && s.Direction != "both" {
		return errors.New("sync.direction must be pull, push, or both")
	}
	if s.Policy == "" {
		s.Policy = "flag"
	}
	if s.Policy != "flag" && s.Policy != "last_writer_wins" {
		return errors.New("sync.policy must be flag or last_writer_wins")
	}
	if s.BatchSize < 0 || s.BatchSize > 200 {
		return errors.New("sync.batch_size must be 1-200")
	}
	if s.Retries != nil && *s.Retries < 0 {
		return errors.New("sync.retries must be nonnegative")
	}
	// shortcut: a fixed interval from service start, not cron syntax; add cron
	// if runs must land at wall-clock times.
	if s.Interval == "" {
		s.Interval = "1h"
	}
	if s.interval, err = time.ParseDuration(s.Interval); err != nil || (s.interval != 0 && s.interval < 10*time.Second) {
		return errors.New(`sync.interval must be "0" (on SIGUSR1 only) or a duration of at least 10s`)
	}
	if s.Timeout == "" {
		s.Timeout = "60s"
	}
	if s.timeout, err = time.ParseDuration(s.Timeout); err != nil || s.timeout <= 0 {
		return errors.New("sync.timeout must be a positive duration")
	}
	return nil
}

// checkLoopback refuses a listen address whose host is not a loopback address.
func checkLoopback(listen string) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("listen %q: want host:port", listen)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("listen %q: host must be loopback (127.0.0.1, ::1, or localhost)", listen)
	}
	return nil
}

// absPath expands a leading "~/" and requires the result to be absolute.
func absPath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute (or start with ~/)", p)
	}
	return filepath.Clean(p), nil
}
