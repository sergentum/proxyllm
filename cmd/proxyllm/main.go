// Command proxyllm runs the LLM proxy, MCP gateway and optional memory.
//
//	proxyllm                       serve
//	proxyllm health                check the local /health (container healthcheck)
//	proxyllm reset-admin [user]    set a UI password back to "admin" (changed at next login)
//	proxyllm import-memsvc --url URL --token TOKEN [--expert general]
//	                               copy facts from memory-svc into a memory expert
//	proxyllm reembed               recompute every fact's vector with the current embedding model
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"proxyllm/internal/app"
	"proxyllm/internal/memory"
	"proxyllm/internal/store"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "health":
			os.Exit(health())
		case "reset-admin":
			os.Exit(resetAdmin(os.Args[2:]))
		case "import-memsvc":
			os.Exit(importMemsvc(log, os.Args[2:]))
		case "reembed":
			os.Exit(reembed(log))
		case "version":
			fmt.Println(app.Version)
			return
		}
	}
	if err := run(log); err != nil {
		log.Error("proxyllm stopped", "err", err)
		os.Exit(1)
	}
}

// health checks the local /health endpoint; for container healthchecks
// (the image has no shell or curl).
func health() int {
	addr := app.ConfigFromEnv().Listen
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// resetAdmin sets a UI user's password back to "admin" (to be changed at the
// next login): proxyllm reset-admin [username], default username admin.
func resetAdmin(args []string) int {
	name := "admin"
	if len(args) > 0 && args[0] != "" {
		name = args[0]
	}
	st, err := store.Open(filepath.Join(app.ConfigFromEnv().DataDir, "proxyllm.db"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "open database:", err)
		return 1
	}
	defer st.Close()
	if err := app.ResetAdmin(context.Background(), st, name); err != nil {
		fmt.Fprintln(os.Stderr, "reset:", err)
		return 1
	}
	fmt.Printf("UI user %q: password reset to the default; it must be changed at the next login\n", name)
	return 0
}

// importMemsvc copies memory-svc's facts into an expert (see memory.ImportMemsvc).
func importMemsvc(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("import-memsvc", flag.ContinueOnError)
	url := fs.String("url", "", "memory-svc base URL, e.g. http://127.0.0.1:8770")
	token := fs.String("token", os.Getenv("MEMORY_SVC_TOKEN"), "memory-svc token (default: $MEMORY_SVC_TOKEN)")
	expert := fs.String("expert", memory.DefaultExpert, "target memory expert")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *url == "" || *token == "" {
		fmt.Fprintln(os.Stderr, "usage: proxyllm import-memsvc --url URL --token TOKEN [--expert general]")
		return 2
	}
	a, err := app.Open(app.ConfigFromEnv(), log, memory.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		return 1
	}
	defer a.Close()
	res, err := a.ImportMemsvc(context.Background(), *url, *token, *expert)
	if err != nil {
		fmt.Fprintln(os.Stderr, "import:", err)
		return 1
	}
	fmt.Printf("expert %q: %d facts imported (%d core, %d history rows), %d already present, %d settings carried over\n",
		*expert, res.Facts, res.Core, res.History, res.Skipped, res.Settings)
	return 0
}

// reembed recomputes every fact's vector (like Re-embed all in the UI).
func reembed(log *slog.Logger) int {
	a, err := app.Open(app.ConfigFromEnv(), log, memory.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		return 1
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if err := a.Memory.Reembed(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "reembed:", err)
		return 1
	}
	st, _ := a.Memory.Status(ctx)
	fmt.Printf("re-embedded %d facts, %d without a current vector\n", st.Facts, st.Stale)
	return 0
}

// run opens the databases and serves until SIGINT/SIGTERM.
func run(log *slog.Logger) error {
	cfg := app.ConfigFromEnv()
	a, err := app.Open(cfg, log, memory.Options{})
	if err != nil {
		return err
	}
	defer a.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	a.Start(ctx)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: streamed completions may run for minutes.
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("proxyllm listening", "addr", cfg.Listen, "version", app.Version, "data", cfg.DataDir)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
	return nil
}
