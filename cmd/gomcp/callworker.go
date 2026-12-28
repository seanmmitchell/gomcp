package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

// Config goes only over anonymous pipes to our own executable. An installed
// service loads its own policy and audit credentials. Its clients send only
// the policy fingerprint and the validated invocation.
type workerConfig struct {
	Config            tools.Config
	AuditDB, AuditDSN string
	AuditOutput       int
	LogLevel          slog.Level
}

func (c workerConfig) fingerprint() (string, error) {
	// The transport identifies its caller. Log verbosity does not change
	// the tool policy, so it need not match the independently managed unit.
	c.Config.Transport, c.Config.Remote = "", ""
	c.LogLevel = slog.LevelInfo
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

type workerHello struct {
	Policy    string
	Transport string
}
type workerFrame struct {
	ID         uint64
	Call       *tools.Invocation
	ClientGone bool
}
type workerReply struct {
	ID            uint64
	Output, Error string
}

type workerConn struct {
	io.Reader
	io.Writer
	close func() error
}

func (c workerConn) Close() error { return c.close() }

// One stream per transport, one execution registry shared by all its calls.
// A complete call frame is accepted once. Nothing reads or replays arguments
// from the audit log. Cancel frames are ordered after their call on the wire.
type callClient struct {
	server context.Context
	stop   context.CancelFunc
	writer chan struct{} // serializes handshakes, call IDs and frames
	cfg    workerConfig
	socket string
	mu     sync.Mutex
	stream *workerStream
}
type workerStream struct {
	conn    io.ReadWriteCloser
	enc     *json.Encoder
	next    uint64
	pending map[uint64]chan workerReply // protected by callClient.mu
}

func newCallClient(server context.Context, cfg tools.Config, audit state, socket string, level slog.Level) *callClient {
	// Never promote a transport that started with unverified settings
	// to a separate worker, even if the unit files change again later.
	if _, err := callSocket(server, socket); err != nil {
		if cfg.Logger != nil {
			cfg.Logger.Warn("using same-unit call workers", "reason", err)
		}
		socket = ""
	}
	server, stop := context.WithCancel(server)
	return &callClient{server: server, stop: stop, writer: make(chan struct{}, 1), cfg: workerConfig{Config: cfg, AuditDB: audit.auditDB, AuditDSN: audit.auditDSN, AuditOutput: audit.auditOutput, LogLevel: level}, socket: socket}
}

func (c *callClient) connect(ctx context.Context) (*workerStream, error) {
	var conn io.ReadWriteCloser
	// A running transport can outlive a unit change. Check again before
	// opening a stream, never after sending any part of an invocation.
	socket, err := callSocket(ctx, c.socket)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && c.cfg.Config.Logger != nil {
		c.cfg.Config.Logger.Warn("using same-unit call workers", "reason", err)
	}
	if socket != "" {
		conn, err = (&net.Dialer{}).DialContext(ctx, "unix", socket)
	} else {
		conn, err = startCallWorker()
	}
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*workerStream, error) { conn.Close(); return nil, err }
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
	if socket == "" {
		if err := enc.Encode(c.cfg); err != nil {
			return fail(err)
		}
	}
	policy, err := c.cfg.fingerprint()
	if err != nil {
		return fail(err)
	}
	if err := enc.Encode(workerHello{policy, c.cfg.Config.Transport}); err != nil {
		return fail(err)
	}
	var ready workerReply
	if err := dec.Decode(&ready); err != nil {
		return fail(err)
	}
	if ready.Error != "" {
		return fail(errors.New(ready.Error))
	}
	if !stop() {
		return fail(ctx.Err())
	}
	s := &workerStream{conn: conn, enc: enc, pending: make(map[uint64]chan workerReply)}
	c.mu.Lock()
	if err := c.server.Err(); err != nil {
		c.mu.Unlock()
		return fail(err)
	}
	c.stream = s
	c.mu.Unlock()
	go c.read(s, dec)
	return s, nil
}

func (c *callClient) read(s *workerStream, dec *json.Decoder) {
	for {
		var reply workerReply
		err := dec.Decode(&reply)
		c.mu.Lock()
		if err != nil {
			if c.stream == s {
				c.stream = nil
			}
			for _, done := range s.pending {
				done <- workerReply{Error: "worker disconnected; check audit_log before retrying"}
			}
			clear(s.pending)
			c.mu.Unlock()
			s.conn.Close()
			return
		}
		if done := s.pending[reply.ID]; done != nil {
			delete(s.pending, reply.ID)
			done <- reply
		}
		c.mu.Unlock()
	}
}

func (c *callClient) close() {
	c.stop()
	c.mu.Lock()
	s := c.stream
	c.stream = nil
	c.mu.Unlock()
	if s != nil {
		s.conn.Close()
	}
}

const frameTimeout = 30 * time.Second

// Only a complete frame can start a call. If a write stalls or fails, retire
// that stream: it may contain a partial frame, and retrying could run it twice.
func (c *callClient) send(ctx context.Context, f workerFrame, original *workerStream, done chan workerReply) (*workerStream, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, frameTimeout)
	defer cancel()
	stop := context.AfterFunc(c.server, cancel)
	defer stop()
	select {
	case c.writer <- struct{}{}:
		defer func() { <-c.writer }()
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	if err := c.server.Err(); err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	c.mu.Lock()
	s := c.stream
	c.mu.Unlock()
	if original != nil {
		c.mu.Lock()
		pending := original.pending[f.ID] != nil
		c.mu.Unlock()
		if !pending {
			return original, f.ID, nil // the reply is already buffered
		}
	}
	if original != nil && s != original {
		return nil, 0, errors.New("call worker disconnected; check audit_log before retrying")
	}
	if s == nil {
		var err error
		s, err = c.connect(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("opening call worker: %w", err)
		}
	}
	if f.Call != nil {
		s.next++
		f.ID = s.next
		c.mu.Lock()
		s.pending[f.ID] = done
		c.mu.Unlock()
	}
	interrupt := context.AfterFunc(ctx, func() { s.conn.Close() })
	err := s.enc.Encode(f)
	if !interrupt() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		s.conn.Close()
		c.mu.Lock()
		if c.stream == s {
			c.stream = nil
		}
		delete(s.pending, f.ID)
		c.mu.Unlock()
		return nil, 0, fmt.Errorf("writing to call worker: %w (check audit_log before retrying)", err)
	}
	return s, f.ID, nil
}

func (c *callClient) run(ctx context.Context, call tools.Invocation) (string, error) {
	done := make(chan workerReply, 1)
	s, id, err := c.send(ctx, workerFrame{Call: &call}, nil, done)
	if err != nil {
		return "", err
	}
	defer func() {
		c.mu.Lock()
		delete(s.pending, id)
		c.mu.Unlock()
	}()
	var reply workerReply
	select {
	case reply = <-done:
	case <-c.server.Done():
		return "", errors.New("server restarting; check audit_log for this call")
	case <-ctx.Done():
		if c.server.Err() != nil {
			return "", c.server.Err()
		}
		// On stdio the SDK propagates the read/write error (typically EOF)
		// on disconnect. A notifications/cancelled cause wraps context.Canceled.
		cause := context.Cause(ctx)
		if c.cfg.Config.Transport == "stdio" && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
			return "", fmt.Errorf("stdio transport disconnected: %w (check audit_log for this call)", cause)
		}
		// A cancellation has its own delivery budget because ctx already ended.
		wait, cancel := context.WithTimeout(c.server, frameTimeout)
		defer cancel()
		if _, _, err := c.send(wait, workerFrame{ID: id, ClientGone: tools.ClientGone(ctx)}, s, nil); err != nil {
			return "", fmt.Errorf("canceling call: %w (check audit_log for its outcome)", err)
		}
		select {
		case reply = <-done:
		case <-wait.Done():
			return "", fmt.Errorf("waiting for canceled call: %w (check audit_log for its outcome)", wait.Err())
		}
	}
	if reply.Error != "" {
		return reply.Output, errors.New(reply.Error)
	}
	return reply.Output, nil
}

func startCallWorker() (io.ReadWriteCloser, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "call-worker")
	detachCall(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, w, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	// Let the frontend relay logs while it is connected. The detached
	// process must never keep the MCP client's stderr/SSH channel open.
	logs, logWriter, err := os.Pipe()
	if err != nil {
		in.Close()
		out.Close()
		w.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, logWriter
	if err = cmd.Start(); err != nil {
		logs.Close()
		logWriter.Close()
		in.Close()
		out.Close()
		w.Close()
		return nil, err
	}
	w.Close()
	logWriter.Close()
	go func() { defer logs.Close(); _, _ = io.Copy(os.Stderr, logs) }()
	go func() { _ = cmd.Wait() }()
	return workerConn{out, in, func() error { return errors.Join(in.Close(), out.Close()) }}, nil
}

func runCallWorker(ctx context.Context, input io.Reader, output io.Writer) error {
	dec, enc := json.NewDecoder(input), json.NewEncoder(output)
	var cfg workerConfig
	if err := dec.Decode(&cfg); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	settings := state{dataDir: cfg.Config.DataDir, auditDB: cfg.AuditDB, auditDSN: cfg.AuditDSN}
	cfg.Config.Logger = log
	var store *workerAudit
	if !settings.auditOff() {
		store = newWorkerAudit(settings, cfg.AuditOutput, log)
		defer store.close()
		cfg.Config.Audit = store
	} else if cfg.Config.AuditRequired {
		return enc.Encode(workerReply{Error: "required auditing needs an audit database"})
	}
	executor := tools.NewExecutor(cfg.Config)
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	go tools.WatchJobs(watch, cfg.Config)
	err := serveCalls(ctx, cfg, executor, dec, enc)
	executor.DrainJobs(ctx)
	if store != nil && store.db != nil {
		store.db.WaitForResults(ctx)
	}
	return err
}

func serveCalls(ctx context.Context, cfg workerConfig, executor *tools.Executor, dec *json.Decoder, enc *json.Encoder) error {
	var hello workerHello
	if err := dec.Decode(&hello); err != nil {
		return err
	}
	policy, err := cfg.fingerprint()
	if err != nil {
		return enc.Encode(workerReply{Error: err.Error()})
	}
	if hello.Policy != policy || hello.Transport != cfg.Config.Transport {
		return enc.Encode(workerReply{Error: "call worker configuration differs from the MCP server"})
	}
	if err := enc.Encode(workerReply{}); err != nil {
		return err
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	var mu, write sync.Mutex
	active := make(map[uint64]context.CancelCauseFunc)
	var last uint64
	for {
		var f workerFrame
		if err := dec.Decode(&f); err != nil {
			// Without audit receipts, disconnect still cancels foreground
			// calls. Published jobs have detached their process contexts.
			if cfg.Config.Audit == nil {
				mu.Lock()
				for _, cancel := range active {
					cancel(context.Canceled)
				}
				mu.Unlock()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		mu.Lock()
		if f.Call == nil {
			if cancel := active[f.ID]; cancel != nil {
				if f.ClientGone {
					cancel(tools.ErrClientGone)
				} else {
					cancel(context.Canceled)
				}
			}
			mu.Unlock()
			continue
		}
		if f.ID <= last {
			mu.Unlock()
			return errors.New("invalid call sequence")
		}
		last = f.ID
		callctx, cancel := context.WithCancelCause(ctx)
		active[f.ID] = cancel
		mu.Unlock()
		wg.Go(func() {
			defer cancel(nil)
			out, err := executor.Run(callctx, *f.Call)
			reply := workerReply{ID: f.ID, Output: out}
			if err != nil {
				reply.Error = err.Error()
			}
			mu.Lock()
			delete(active, f.ID)
			mu.Unlock()
			write.Lock()
			_ = enc.Encode(reply)
			write.Unlock()
		})
	}
}
