package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/s3"
	"github.com/shyim/local-s3/internal/storage"
	"github.com/shyim/local-s3/internal/ui"
)

const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	shutdownTimeout   = 10 * time.Second
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

type serverConfig struct {
	addr     string
	dataDir  string
	buckets  []string
	accounts []auth.Account
	cors     s3.CORSConfig
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	addr := flag.String("addr", envOrDefault("S3_LISTEN_ADDR", ":9000"), "listen address (env: S3_LISTEN_ADDR)")
	dataDir := flag.String("data", envOrDefault("S3_DATA_DIR", "./data"), "data directory for object storage (env: S3_DATA_DIR)")
	showVersion := flag.Bool("version", false, "print version information and exit")
	flag.Parse()

	if *showVersion {
		writeVersion(os.Stdout)
		return
	}

	cfg := serverConfig{
		addr:     *addr,
		dataDir:  *dataDir,
		buckets:  parseBucketList(os.Getenv("S3_BUCKETS")),
		accounts: auth.LoadFromEnv(),
		cors:     s3.LoadCORSFromEnv(),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, cfg, logger)
	stop()
	if err != nil {
		logger.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}

func newMux(store storage.Store, accounts []auth.Account, s3Opts ...s3.Option) *http.ServeMux {
	mux := http.NewServeMux()
	// Internal routes (/_*) must be registered before the S3 catch-all.
	mux.HandleFunc("GET /_healthz", handleHealthz)
	ui.Register(mux, store, accounts)
	mux.Handle("/", s3.NewHandler(store, auth.NewAuthenticator(accounts), s3Opts...))
	return mux
}

func run(ctx context.Context, cfg serverConfig, logger *slog.Logger) error {
	store, err := storage.New(cfg.dataDir)
	if err != nil {
		return fmt.Errorf("initialize storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	for _, name := range cfg.buckets {
		if err := store.EnsureBucket(name); err != nil {
			return fmt.Errorf("create startup bucket %q: %w", name, err)
		}
		logger.Info("startup bucket ready", "bucket", name)
	}

	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.addr, err)
	}

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           withMiddleware(newMux(store, cfg.accounts, s3.WithCORS(cfg.cors)), logger),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}

	logger.Info("starting S3-compatible server",
		"version", version,
		"addr", ln.Addr().String(),
		"data_dir", cfg.dataDir,
		"accounts", len(cfg.accounts),
		"cors_origins", cfg.cors.AllowedOrigins,
	)
	for _, a := range cfg.accounts {
		logger.Info("configured account",
			"name", a.Name,
			"access_key", a.AccessKeyID,
			"buckets", a.Buckets,
			"read_only", a.ReadOnly,
		)
	}

	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		logger.Info("shutting down server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		return <-serveErr
	}
}

func writeVersion(w io.Writer) {
	_, _ = fmt.Fprintf(w, "local-s3 %s (commit: %s, built: %s)\n", version, commit, date)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseBucketList(raw string) []string {
	if raw == "" {
		return nil
	}
	var buckets []string
	for name := range strings.SplitSeq(raw, ",") {
		if name = strings.TrimSpace(name); name != "" {
			buckets = append(buckets, name)
		}
	}
	return buckets
}
