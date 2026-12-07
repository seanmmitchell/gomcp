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
	return &callClient{server: server, cfg: workerConfig{Config: cfg, AuditDB: audit.auditDB, AuditDSN: audit.auditDSN, AuditOutput: audit.auditOutput, LogLevel: level}, socket: socket}

}

func (c *callClient) connect(ctx context.Context) (*workerStream, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var conn io.ReadWriteCloser
	var err error
	if c.socket != "" {
		conn, err = (&net.Dialer{}).DialContext(ctx, "unix", c.socket)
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
	if c.socket == "" {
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
	c.stream = s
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stream != nil {
		c.stream.conn.Close()
		c.stream = nil
	}
}

func (c *callClient) run(ctx context.Context, call tools.Invocation) (string, error) {
	done := make(chan workerReply, 1)
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return "", err
	}
	if err := c.server.Err(); err != nil {
		c.mu.Unlock()
		return "", err
	}
	s := c.stream
	if s == nil {
		var err error
		s, err = c.connect(ctx)
		if err != nil {
			c.mu.Unlock()
			return "", fmt.Errorf("opening call worker: %w", err)
		}
	}
	s.next++
	id := s.next
	s.pending[id] = done
	err := s.enc.Encode(workerFrame{ID: id, Call: &call})
	if err != nil {
		s.conn.Close()
		delete(s.pending, id)
		c.stream = nil
	}
	c.mu.Unlock()
	if err != nil {
		return "", fmt.Errorf("handing off call: %w (check audit_log before retrying)", err)
	}
	var reply workerReply
	select {
	case reply = <-done:
	case <-c.server.Done():
		return "", errors.New("server restarting; check audit_log for this call")
	case <-ctx.Done():
		if c.server.Err() != nil {
			return "", c.server.Err()
		}
		c.mu.Lock()
		if s.pending[id] != nil {
			if err := s.enc.Encode(workerFrame{ID: id, ClientGone: tools.ClientGone(ctx)}); err != nil {
				s.conn.Close()
			}
		}
		c.mu.Unlock()
		select {
		case reply = <-done:
		case <-c.server.Done():
			return "", c.server.Err()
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
	store, err := openAudit(ctx, state{dataDir: cfg.Config.DataDir, auditDB: cfg.AuditDB, auditDSN: cfg.AuditDSN}, cfg.AuditOutput, log)
	if err != nil {
		return enc.Encode(workerReply{Error: err.Error()})
	}
	if store == nil {
		return enc.Encode(workerReply{Error: "call recovery needs an audit database"})
	}
	defer store.Close()
	cfg.Config.Audit, cfg.Config.Logger = store, log
	executor := tools.NewExecutor(cfg.Config)
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	go tools.WatchJobs(watch, cfg.Config)
	err = serveCalls(ctx, cfg, executor, dec, enc)
	executor.DrainJobs(ctx)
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
	defer wg.Wait() // EOF loses the reply channel, not accepted work.
	var mu, write sync.Mutex
	active := make(map[uint64]context.CancelCauseFunc)
	var last uint64
	for {
		var f workerFrame
		if err := dec.Decode(&f); err != nil {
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
