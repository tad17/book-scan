// Package config loads book-scan configuration from YAML and applies
// environment-independent defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the whole application configuration.
type Config struct {
	Listen     string   `yaml:"listen"`     // HTTP listen address
	DB         string   `yaml:"db"`         // SQLite file
	Cache      string   `yaml:"cache"`      // extracted covers
	Quarantine string   `yaml:"quarantine"` // duplicate quarantine; empty = <root>/.quarantine
	Dev        bool     `yaml:"dev"`        // verbose logs, CORS for the Nue dev server
	Roots      []string `yaml:"roots"`      // library directories to import on first run
	Scan       Scan     `yaml:"scan"`
}

// Scan tunes the scanner.
type Scan struct {
	Workers int  `yaml:"workers"` // parse workers, default NumCPU
	Batch   int  `yaml:"batch"`   // rows per write transaction
	Hash    bool `yaml:"hash"`    // compute sha256 for duplicate reports
}

// Default returns the configuration used when no file exists.
// The database lives in the local (non-roaming) app data directory: a SQLite
// file inside a roaming profile is a bad idea.
func Default() Config {
	dir := dataDir()
	return Config{
		Listen: "127.0.0.1:8787",
		DB:     filepath.Join(dir, "library.db"),
		Cache:  filepath.Join(dir, "covers"),
		Scan: Scan{
			Workers: runtime.NumCPU(),
			Batch:   500,
		},
	}
}

// Load reads the config file. An empty path means "search the default
// locations"; a missing default file is not an error.
func Load(path string) (Config, error) {
	cfg := Default()

	resolved, err := find(path)
	if err != nil {
		return cfg, err
	}
	if resolved == "" {
		cfg.Normalize()
		return cfg, nil
	}

	data, err := os.ReadFile(resolved)
	if err != nil {
		return cfg, fmt.Errorf("config: read %s: %w", resolved, err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("config: parse %s: %w", resolved, err)
	}
	cfg.Normalize()
	return cfg, nil
}

// Normalize fills in values omitted or invalid in the file.
func (c *Config) Normalize() {
	def := Default()

	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = def.Listen
	}
	if strings.TrimSpace(c.DB) == "" {
		c.DB = def.DB
	}
	if strings.TrimSpace(c.Cache) == "" {
		c.Cache = def.Cache
	}
	if c.Scan.Workers <= 0 {
		c.Scan.Workers = def.Scan.Workers
	}
	if c.Scan.Workers > 4*runtime.NumCPU() {
		c.Scan.Workers = 4 * runtime.NumCPU()
	}
	if c.Scan.Batch <= 0 {
		c.Scan.Batch = def.Scan.Batch
	}

	for i, root := range c.Roots {
		c.Roots[i] = filepath.Clean(strings.TrimSpace(root))
	}
	if strings.TrimSpace(c.Quarantine) != "" {
		c.Quarantine = filepath.Clean(strings.TrimSpace(c.Quarantine))
	} else {
		c.Quarantine = ""
	}
}

// Find reports which config file would be used, for `doctor`.
func Find(path string) (string, error) { return find(path) }

func find(path string) (string, error) {
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
		return path, nil
	}

	for _, candidate := range candidates() {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	return "", nil
}

func candidates() []string {
	out := []string{"book-scan.yaml"}
	if dir, err := os.UserConfigDir(); err == nil {
		out = append(out, filepath.Join(dir, "book-scan", "config.yaml"))
	}
	return out
}

func dataDir() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "book-scan")
	}
	return "."
}

// WriteExample writes a commented example config to path.
func WriteExample(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(example), 0o644)
}

const example = `# book-scan configuration
listen: 127.0.0.1:8787

# where the metadata database lives
db: ""      # default: %LOCALAPPDATA%\book-scan\library.db

# extracted covers and thumbnails
cache: ""   # default: %LOCALAPPDATA%\book-scan\covers

# where duplicate files are moved; empty = <first root>/.quarantine
quarantine: ""

# library roots imported on first start (can also be added in the UI)
roots: []
#  - E:\books

scan:
  workers: 0   # 0 = NumCPU
  batch: 500   # rows per write transaction
  hash: false  # sha256 for duplicate reports (slower)
`
