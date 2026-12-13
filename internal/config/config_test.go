package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDefault(t *testing.T) {
	cfg := Default()

	if cfg.Listen != "127.0.0.1:8787" {
		t.Errorf("listen = %q", cfg.Listen)
	}
	if cfg.DB == "" || cfg.Cache == "" {
		t.Error("db and cache must have defaults")
	}
	if cfg.Scan.Workers != runtime.NumCPU() {
		t.Errorf("workers = %d, want %d", cfg.Scan.Workers, runtime.NumCPU())
	}
	if cfg.Scan.Batch != 500 {
		t.Errorf("batch = %d", cfg.Scan.Batch)
	}
}

func TestNormalize(t *testing.T) {
	cfg := Config{Scan: Scan{Workers: -3, Batch: 0, Hash: true}}
	cfg.Normalize()

	if cfg.Listen == "" || cfg.DB == "" || cfg.Cache == "" {
		t.Error("Normalize must fill defaults")
	}
	if cfg.Scan.Workers <= 0 {
		t.Errorf("workers = %d", cfg.Scan.Workers)
	}
	if cfg.Scan.Batch != 500 {
		t.Errorf("batch = %d", cfg.Scan.Batch)
	}
	if !cfg.Scan.Hash {
		t.Error("hash flag lost")
	}
}

func TestLoadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "book-scan.yaml")
	data := `listen: 127.0.0.1:9999
db: C:\tmp\books.db
roots:
  - E:\books\
  - E:\more\..\books
scan:
  workers: 2
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != "127.0.0.1:9999" {
		t.Errorf("listen = %q", cfg.Listen)
	}
	if cfg.DB != `C:\tmp\books.db` {
		t.Errorf("db = %q", cfg.DB)
	}
	if cfg.Scan.Workers != 2 {
		t.Errorf("workers = %d", cfg.Scan.Workers)
	}
	if cfg.Scan.Batch != 500 {
		t.Errorf("batch = %d, want default", cfg.Scan.Batch)
	}
	if len(cfg.Roots) != 2 || cfg.Roots[0] != `E:\books` || cfg.Roots[1] != `E:\books` {
		t.Errorf("roots = %q", cfg.Roots)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected an error for a missing explicit config")
	}
}
