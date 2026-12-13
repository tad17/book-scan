// Command bookscan scans FB2 libraries and serves the local web UI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/tad17/book-scan/internal/api"
	"github.com/tad17/book-scan/internal/config"
	"github.com/tad17/book-scan/internal/store"
	"github.com/tad17/book-scan/internal/version"
	"github.com/tad17/book-scan/internal/webui"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "bookscan:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}

	switch cmd {
	case "serve", "dev":
		return serve(args)
	case "doctor":
		return doctor(args)
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		return fmt.Errorf("unknown command %q (try: serve, doctor)", cmd)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `bookscan %s — сканер библиотеки FB2

Usage:
  bookscan serve  [flags]   запустить локальный сервер (по умолчанию)
  bookscan doctor [flags]   диагностика окружения и базы
  bookscan help

Flags (serve):
  --listen string   адрес (default 127.0.0.1:8787)
  --db string       файл SQLite
  --cache string    каталог обложек
  --config string   путь к book-scan.yaml
  --dev             подробные логи
  --ui-dir string   отдавать UI из каталога вместо встроенного
  --open            открыть браузер после старта

Config: book-scan.yaml рядом с бинарником или %s\book-scan\config.yaml
`, version.Version, appConfigDir())
}

type serveFlags struct {
	configPath string
	dbPath     string
	cachePath  string
	listen     string
	dev        bool
	uiDir      string
	open       bool
}

func bindServe(fs *flag.FlagSet) *serveFlags {
	f := &serveFlags{}
	fs.StringVar(&f.configPath, "config", "", "path to book-scan.yaml")
	fs.StringVar(&f.dbPath, "db", "", "SQLite database path")
	fs.StringVar(&f.cachePath, "cache", "", "cover cache directory")
	fs.StringVar(&f.listen, "listen", "", "listen address")
	fs.BoolVar(&f.dev, "dev", false, "verbose logs")
	fs.StringVar(&f.uiDir, "ui-dir", "", "serve the UI from a directory (dev builds)")
	fs.BoolVar(&f.open, "open", false, "open the browser after start")
	return f
}

func (f *serveFlags) apply(cfg *config.Config) {
	if f.dbPath != "" {
		cfg.DB = f.dbPath
	}
	if f.cachePath != "" {
		cfg.Cache = f.cachePath
	}
	if f.listen != "" {
		cfg.Listen = f.listen
	}
	if f.dev {
		cfg.Dev = true
	}
	cfg.Normalize()
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	f := bindServe(fs)
	fs.Parse(args)

	cfg, err := config.Load(f.configPath)
	if err != nil {
		return err
	}
	f.apply(&cfg)

	if cfg.Dev {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}

	st, err := store.Open(cfg.DB)
	if err != nil {
		return err
	}
	defer st.Close()

	// Roots from the config are imported once; duplicates are ignored.
	for _, root := range cfg.Roots {
		if _, err := st.AddRoot(context.Background(), root); err != nil {
			slog.Warn("cannot add root from config", "path", root, "error", err)
		}
	}

	ui, built := webui.FS()
	if f.uiDir != "" {
		ui, built = os.DirFS(f.uiDir), true
	}
	if !built {
		slog.Warn("UI is not built; run scripts/build.ps1 (serving a placeholder)")
		ui = nil
	}

	app := api.New(api.Options{
		Store:   st,
		UI:      ui,
		Dev:     cfg.Dev,
		Version: version.Version,
	})

	url := "http://" + cfg.Listen
	fmt.Printf("book-scan %s\n  db:      %s\n  cache:   %s\n  listen:  %s\n  workers: %d\n",
		version.Version, cfg.DB, cfg.Cache, cfg.Listen, cfg.Scan.Workers)

	if f.open {
		go func() {
			time.Sleep(300 * time.Millisecond)
			if err := openBrowser(url); err != nil {
				slog.Warn("cannot open browser", "error", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		errCh <- app.Listen(cfg.Listen, fiber.ListenConfig{DisableStartupMessage: true})
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	case <-ctx.Done():
		slog.Info("shutting down")
		return app.ShutdownWithTimeout(5 * time.Second)
	}
	return nil
}

func doctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	configPath := fs.String("config", "", "path to book-scan.yaml")
	dbPath := fs.String("db", "", "SQLite database path")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *dbPath != "" {
		cfg.DB = *dbPath
		cfg.Normalize()
	}

	found, _ := config.Find(*configPath)
	if found == "" {
		found = "(defaults, no config file)"
	}

	st, err := store.Open(cfg.DB)
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	fts5, err := st.HasFTS5(ctx)
	if err != nil {
		return err
	}
	stats, err := st.Stats(ctx)
	if err != nil {
		return err
	}
	roots, err := st.Roots(ctx)
	if err != nil {
		return err
	}

	var sqliteVersion string
	_ = st.DB().QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&sqliteVersion)

	fmt.Printf(`book-scan %s
go:        %s %s/%s
cpus:      %d
config:    %s
db:        %s
sqlite:    %s (FTS5: %v)
covers:    %d из %d книг
issues:    %d
languages: %d
size:      %d MB
roots:     %d
`, version.Version,
		runtime.Version(), runtime.GOOS, runtime.GOARCH,
		runtime.NumCPU(),
		found, cfg.DB,
		sqliteVersion, fts5,
		stats.WithCovers, stats.Books,
		stats.Issues,
		stats.Languages,
		stats.TotalBytes/(1<<20),
		len(roots),
	)

	for _, r := range roots {
		fmt.Printf("  - %s\n", r.Path)
	}
	if !fts5 {
		fmt.Println("\nВНИМАНИЕ: SQLite без FTS5, полнотекстовый поиск недоступен")
	}
	return nil
}

func appConfigDir() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return dir
	}
	return "."
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("cmd", "/c", "start", "", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
