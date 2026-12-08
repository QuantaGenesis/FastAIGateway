// fastgateway: a single-binary, single-admin LLM API gateway.
//
// Proxy mux (/v1/*) and admin mux (/admin*) share one listener but nothing
// else: the proxy reads only the atomic routing snapshot, the admin talks to
// SQLite and rebuilds the snapshot. See DESIGN.md.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"

	"fastgateway/internal/admin"
	"fastgateway/internal/adminui"
	"fastgateway/internal/config"
	"fastgateway/internal/crypto"
	"fastgateway/internal/proxy"
	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
	"fastgateway/internal/usage"
)

// Set by the release workflow when linking tagged binaries.
var version = "dev"

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config.yaml")
	showVersion := flag.Bool("version", false, "print the release version and exit")
	setPassword := flag.Bool("set-admin-password", false, "read a new admin password from stdin and update the existing database")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatal("config: %v", err)
	}
	if *setPassword {
		if cfg.AdminPass != "" {
			fatal("a startup password is set. Clear admin_password in %s and FASTGATEWAY_ADMIN_PASSWORD from the service configuration before using this command", *cfgPath)
		}
		// Allow one trailing newline for line-oriented input. Read one extra
		// byte past the limit so overlong passwords cannot be truncated.
		input, err := io.ReadAll(io.LimitReader(os.Stdin, 74))
		if err != nil {
			fatal("read password: %v", err)
		}
		password := bytes.TrimSuffix(input, []byte{'\n'})
		if len(password) == 0 || len(password) > 72 || bytes.IndexByte(password, '\n') >= 0 {
			fatal("expected a single password of 1 to 72 bytes on stdin")
		}
		hash, err := bcrypt.GenerateFromPassword(password, bcrypt.DefaultCost)
		if err != nil {
			fatal("hash password: %v", err)
		}
		if err := store.ReplaceAdminPasswordHash(cfg.DBPath, string(hash)); err != nil {
			fatal("update admin password: %v", err)
		}
		return
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fatal("open db: %v", err)
	}
	defer st.Close()

	dir := filepath.Dir(cfg.DBPath)
	masterKey, err := crypto.LoadMasterKey(cfg.MasterKey, dir)
	if err != nil {
		fatal("master key: %v", err)
	}
	cipher, err := crypto.NewCipher(masterKey)
	if err != nil {
		fatal("cipher: %v", err)
	}

	mgr := state.NewManager()
	decrypt := func(b []byte) (string, error) {
		p, err := cipher.Decrypt(b)
		return string(p), err
	}
	if err := mgr.Build(st, decrypt); err != nil {
		fatal("build snapshot: %v", err)
	}

	agg := usage.NewAggregator(cfg.RecentLogSize)
	stopWriter := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		flush := time.NewTicker(time.Second)
		prune := time.NewTicker(time.Hour)
		defer flush.Stop()
		defer prune.Stop()
		for {
			select {
			case <-stopWriter:
				return
			case now := <-flush.C:
				if err := agg.Flush(now.Unix()/60+1, st.UpsertUsage); err != nil {
					fmt.Fprintln(os.Stderr, "usage flush:", err)
				}
			case now := <-prune.C:
				cutoff := now.Add(-time.Duration(cfg.UsageRetentionDays) * 24 * time.Hour)
				if err := st.PruneUsage(cutoff.Unix() / 60); err != nil {
					fmt.Fprintln(os.Stderr, "usage prune:", err)
				}
			}
		}
	}()

	gw := &proxy.Gateway{
		FirstTokenTimeout: time.Duration(cfg.FirstTokenTimeoutMS) * time.Millisecond,
		State:             mgr,
		Sticky:            route.NewStickyCache(),
		Usage:             agg,
		BodyLimit:         int64(cfg.BodyLimitMB) << 20,
		MaxInflight:       int64(cfg.MaxInflight),
		EpMaxInflight:     int64(cfg.EpMaxInflight),
	}

	adminAPI := admin.New(st, mgr, agg, cipher, gw)
	if gen, err := adminAPI.BootstrapPassword(cfg.AdminPass); err != nil {
		fatal("admin password: %v", err)
	} else if gen != "" {
		fmt.Printf("fastgateway: generated admin password: %s (save it now; it is not stored in plaintext)\n", gen)
	}

	mux := http.NewServeMux()
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		ticks := time.NewTicker(time.Minute)
		defer ticks.Stop()
		adminAPI.RunProxyAutoDelete(stopWriter, ticks.C)
	}()
	gw.Register(mux)
	adminAPI.Register(mux)
	mux.Handle("/admin", adminui.Handler())
	mux.Handle("/admin/", adminui.Handler())

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// no WriteTimeout: SSE streams can run for many minutes; stalled
		// clients are detected by stream-level write deadlines.
	}

	go func() {
		fmt.Printf("fastgateway: listening on %s (proxy /v1/*, admin /admin)\n", cfg.Listen)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatal("listen: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	fmt.Println("fastgateway: shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		srv.Close()
	}
	close(stopWriter)
	<-cleanupDone
	<-writerDone
	if err := agg.Flush(time.Now().Unix()/60+1, st.UpsertUsage); err != nil {
		fatal("final usage flush: %v", err)
	}
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fastgateway: "+format+"\n", args...)
	os.Exit(1)
}
