package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

// The service manager supplies a private Unix listener. There is no TCP
// listener, client-specified policy, command line or executable selection.
func runCallService(ctx context.Context, cfg workerConfig) error {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		return errors.New("call-service needs one systemd Unix socket")
	}
	f := os.NewFile(3, "call socket")
	if f == nil {
		return errors.New("missing call socket")
	}
	ln, err := net.FileListener(f)
	f.Close()
	if err != nil {
		return err
	}
	defer ln.Close()
	if _, ok := ln.(*net.UnixListener); !ok {
		return errors.New("call-service requires a Unix socket")
	}
	return acceptCalls(ctx, ln, cfg)
}

func acceptCalls(ctx context.Context, ln net.Listener, cfg workerConfig) error {
	executor := tools.NewExecutor(cfg.Config)
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	// While no MCP transport is connected the executor still enforces job
	// deadlines and the session idle policy.
	go tools.WatchJobs(ctx, cfg.Config)
	go tools.WatchSessions(ctx, cfg.Config)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accepting call transport: %w", err)
		}
		wg.Go(func() {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			if err := serveCalls(ctx, cfg, executor, json.NewDecoder(conn), json.NewEncoder(conn)); err != nil && ctx.Err() == nil {
				cfg.Config.Logger.Warn("call transport ended", "error", err)
			}
		})
	}
}
