package tools

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/seanmmitchell/gomcp/internal/privfs"
)

// Sessions (stateful mode).
//
// A session groups an agent's calls under an id from session_start. It has
// a workspace directory and keeps what a terminal keeps between commands:
// the working directory and the exported variables of its bash calls.
//
// Like the jobs, sessions live in files, so every gomcp process of the same
// user and data directory (stdio sessions over SSH, the HTTP service) sees
// the same sessions, and they outlive a restart:
//
//	<data-dir>/sessions/<id>/session.json  what session_start set: topic,
//	                                        client, workspace, idle limit
//	                                        (never changed)
//	<data-dir>/sessions/<id>/used          empty: its mtime is the last use
//	<data-dir>/sessions/<id>/cwd           where the next bash call starts
//	<data-dir>/sessions/<id>/env           the variables the session set or
//	                                        unset (values: they may be secrets)
//	<data-dir>/sessions/<id>/activity.lock shared while any tool uses the session
//	<data-dir>/sessions/<id>/closed        made once, when the session closes
//	<data-dir>/sessions/<id>/calls/<n>/    what one bash call left behind;
//	                                        n starts with its deadline
//
// No file is read, changed and written back by more than one kind of
// call, so a call that only uses the session (read_file) cannot undo what
// a bash call or session_close wrote. closed is created exclusively and
// never removed: a session closed by one process stays closed for all,
// and a bash call that saves after it deletes the variables it wrote. Two
// bash calls of one session that end at the same moment in different
// processes can still lose one's variables (the last writer wins); within
// a process they are merged under a lock.

// sessionIDPattern is the form of a session id: "s" and 12 hex digits. It
// names a directory, so nothing else (a path, "..") may pass for one, and
// the letter keeps it a string in JSON.
var sessionIDPattern = regexp.MustCompile(`^s[0-9a-f]{12}$`)

// validSessionID reports whether id has the form of a session id.
func validSessionID(id string) bool { return sessionIDPattern.MatchString(id) }

// envNamePattern is a variable a session can keep: one the shell can set.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sessionMeta is a session as load reads it. session.json holds the
// fields with a JSON name; the others come from the files beside it.
type sessionMeta struct {
	ID      string    `json:"id"`
	Topic   string    `json:"topic,omitempty"`
	Client  string    `json:"client,omitempty"`
	Created time.Time `json:"created"`
	// Workspace is the session's own directory; "" for a session started
	// on a server without bash, which has none.
	Workspace string `json:"workspace,omitempty"`
	// Bash is set when the server that started the session ran bash: a
	// server without bash may not close such a session.
	Bash bool `json:"bash,omitempty"`
	// Idle is how long the session may go unused before it is closed, as
	// the server that started it was set (--session-idle): a duration, or
	// "none". Every gomcp process that sweeps the sessions keeps to it.
	Idle string `json:"idle,omitempty"`

	// Cwd is where the session's next bash call starts.
	Cwd      string    `json:"-"`
	LastUsed time.Time `json:"-"`
	// Closed is when the session was closed (nil while open), and
	// Expired whether that was for being idle.
	Closed  *time.Time `json:"-"`
	Expired bool       `json:"-"`
}

// envDelta is what a session changed in the environment its shells start
// with: a variable it set (to the value) or unset (nil).
type envDelta map[string]*string

type sessionStore struct {
	dir       string        // <data-dir>/sessions, absolute
	workspace string        // the workspaces' parent directory, absolute
	idle      time.Duration // the idle limit of the sessions it starts (<= 0: none)

	mu sync.Mutex // serialises this process's changes to sessions' variables
}

func newSessionStore(dir, workspace string, idle time.Duration) *sessionStore {
	// Absolute: the session shell gets paths in here while it runs in the
	// session's directory.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if workspace != "" {
		if abs, err := filepath.Abs(workspace); err == nil {
			workspace = abs
		}
	}
	return &sessionStore{dir: dir, workspace: workspace, idle: idle}
}

func (s *sessionStore) path(id string, name ...string) string {
	return filepath.Join(append([]string{s.dir, id}, name...)...)
}

// reserve allocates a new session id: its directory, which create fills
// in. discard frees it again.
func (s *sessionStore) reserve() (string, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return "", fmt.Errorf("creating the sessions directory: %w", err)
	}
	for attempt := 0; ; attempt++ {
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		id := "s" + hex.EncodeToString(b)
		// Mkdir fails if the id is taken, also by another process.
		err := os.Mkdir(s.path(id), 0o700)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, os.ErrExist) || attempt == 10 {
			return "", fmt.Errorf("creating the session: %w", err)
		}
	}
}

// discard removes a reserved id, or a session that could not be created.
func (s *sessionStore) discard(id string) {
	if validSessionID(id) {
		_ = os.RemoveAll(s.path(id))
	}
}

// create starts the session reserved as id. With workspace set it gets a
// workspace of its own, where its bash calls start.
func (s *sessionStore) create(id, topic, client string, workspace bool) (sessionMeta, error) {
	now := time.Now().UTC()
	m := sessionMeta{ID: id, Topic: topic, Client: client, Created: now, Bash: workspace, Idle: "none"}
	if s.idle > 0 {
		m.Idle = s.idle.String()
	}
	if workspace {
		if s.workspace == "" {
			return m, errors.New("no workspace directory (--workspace-dir): there is no home directory to put one in")
		}
		m.Workspace = filepath.Join(s.workspace, id)
		if err := makeWorkspace(s.workspace, m.Workspace); err != nil {
			return m, err
		}
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	err = errors.Join(
		writeFileAtomic(s.path(id, "used"), nil),
		writeFileAtomic(s.path(id, "env"), nil),
	)
	if err == nil && m.Workspace != "" {
		err = writeFileAtomic(s.path(id, "cwd"), []byte(m.Workspace))
	}
	if err == nil {
		// Publish the discoverable session only after its state is ready.
		err = writeFileAtomic(s.path(id, "session.json"), b)
	}
	if err != nil {
		if m.Workspace != "" {
			_ = os.Remove(m.Workspace)
		}
		return m, err
	}
	m.Cwd, m.LastUsed = m.Workspace, now
	return m, nil
}

// makeWorkspace creates a session's workspace, a new directory of the
// user's own in root. It must not exist yet: a directory or a symlink put
// there by someone else is not taken for it, and root must be private
// (no other user could swap the workspace for theirs).
func makeWorkspace(root, ws string) error {
	if err := privfs.MkdirAll(root); err != nil {
		return fmt.Errorf("the workspace directory: %w (--workspace-dir sets another)", err)
	}
	if err := os.Mkdir(ws, 0o700); err != nil {
		return fmt.Errorf("creating the session's workspace: %w", err)
	}
	if err := privfs.CheckDir(ws); err != nil {
		_ = os.Remove(ws)
		return fmt.Errorf("the session's workspace: %w", err)
	}
	return nil
}

// load reads a session. A malformed id is refused before it reaches a path.
func (s *sessionStore) load(id string) (sessionMeta, error) {
	var m sessionMeta
	if !validSessionID(id) {
		return m, fmt.Errorf("%q is not a session id: use the id session_start returned, like s1a2b3c4d5e6f (session_list shows the open sessions)", clipLine(id, 40))
	}
	b, err := readFileRetry(s.path(id, "session.json"))
	if errors.Is(err, os.ErrNotExist) {
		return m, fmt.Errorf("no session %s on this server: sessions belong to the server that started them. "+
			"session_list shows the open sessions; session_start starts one", id)
	}
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil || m.ID != id {
		return m, fmt.Errorf("session %s: unreadable metadata", id)
	}
	m.Cwd = m.Workspace
	if b, err := readFileRetry(s.path(id, "cwd")); err == nil && len(b) > 0 {
		m.Cwd = string(b)
	}
	m.LastUsed = m.Created
	if fi, err := os.Stat(s.path(id, "used")); err == nil {
		m.LastUsed = fi.ModTime().UTC()
	}
	if fi, err := os.Stat(s.path(id, "closed")); err == nil {
		t := fi.ModTime().UTC()
		m.Closed = &t
		b, _ := os.ReadFile(s.path(id, "closed"))
		m.Expired = strings.HasPrefix(string(b), "expired")
	}
	return m, nil
}

// closedErr is the error for a call in a closed session.
func closedErr(m sessionMeta, details bool) error {
	how := "was closed"
	if m.Expired {
		how = "expired (unused for too long) and was closed"
	}
	msg := fmt.Sprintf("session %s %s %s ago", m.ID, how, duration(time.Since(*m.Closed)))
	if details && m.Workspace != "" && isDir(m.Workspace) {
		msg += "; its workspace is still at " + m.Workspace
	}
	return errors.New(msg + ". Start a new session with session_start")
}

// use loads an open session for a call and records that it was used now.
func (s *sessionStore) use(id string, details bool) (sessionMeta, error) {
	m, err := s.load(id)
	if err != nil {
		return m, err
	}
	if m.Closed != nil {
		return m, closedErr(m, details)
	}
	now := time.Now()
	used := s.path(id, "used")
	if err := os.Chtimes(used, now, now); err != nil {
		// Older sessions published their metadata before creating used.
		if errors.Is(err, os.ErrNotExist) {
			err = writeFileAtomic(used, nil)
		}
		if err != nil {
			return m, fmt.Errorf("recording session use: %w", err)
		}
	}
	m.LastUsed = now.UTC()
	return m, nil
}

// touch records that a call of the session ended now: a long call is use
// to its end.
func (s *sessionStore) touch(id string) {
	if validSessionID(id) {
		now := time.Now()
		_ = os.Chtimes(s.path(id, "used"), now, now)
	}
}

// idleLimit is how long m may go unused (0: no limit): its own limit, or
// def for a session without one.
func (m sessionMeta) idleLimit(def time.Duration) time.Duration {
	if m.Idle == "none" {
		return 0
	}
	if d, err := time.ParseDuration(m.Idle); err == nil && d > 0 {
		return d
	}
	return max(def, 0)
}

const startupPrefix = "startup-"

// Foreground records carry a deadline for compatibility with launchers
// that did not hold the session's shared activity lock.
func callDeadline(timeout time.Duration) string {
	if timeout > 0 {
		return strconv.FormatInt(time.Now().Add(timeout).Unix(), 10) + "-"
	}
	return ""
}

func (s *sessionStore) callDir(id, prefix string) (string, error) {
	calls := s.path(id, "calls")
	if err := os.MkdirAll(calls, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(calls, prefix)
}

// callOver reports whether the call that made call directory c is over by
// now: past its deadline and a margin (for the kill and the save), or for a
// directory without one, older than stale.
func callOver(c fs.DirEntry, now time.Time, stale time.Duration) bool {
	if sec, _, ok := strings.Cut(c.Name(), "-"); ok {
		if n, err := strconv.ParseInt(sec, 10, 64); err == nil {
			return now.After(time.Unix(n, 0).Add(5 * time.Minute))
		}
	}
	fi, err := c.Info()
	return err == nil && now.Sub(fi.ModTime()) > stale
}

func (s *sessionStore) closed(id string) bool {
	_, err := os.Stat(s.path(id, "closed"))
	return err == nil
}

// setCwd records where the session's next bash call starts.
func (s *sessionStore) setCwd(id, cwd string) error {
	return writeFileAtomic(s.path(id, "cwd"), []byte(cwd))
}

// env reads the session's variables.
func (s *sessionStore) env(id string) (envDelta, error) {
	b, err := readFileRetry(s.path(id, "env"))
	if err != nil {
		return nil, err
	}
	return parseDelta(b), nil
}

// applyEnv adds what a call changed to the session's variables, under the
// store's lock. It writes nothing for a closed session, and deletes what it
// wrote if the session was closed meanwhile.
func (s *sessionStore) applyEnv(id string, changes envDelta) error {
	if len(changes) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed(id) {
		return nil
	}
	cur, err := s.env(id)
	if err != nil {
		return err
	}
	next := cur.apply(changes)
	if next.equal(cur) {
		return nil
	}
	if err := writeFileAtomic(s.path(id, "env"), next.encode()); err != nil {
		return err
	}
	if s.closed(id) {
		return s.cleanSecrets(id)
	}
	return nil
}

// cleanSecrets is idempotent. It also covers old two-file sessions and temp
// files left by a writer that exited before renaming its snapshot.
func (s *sessionStore) cleanSecrets(id string) error {
	entries, err := os.ReadDir(s.path(id))
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == "calls":
			errs = append(errs, os.RemoveAll(s.path(id, name)))
		case name == "env", name == "env.sh",
			strings.HasPrefix(name, ".env.") && strings.HasSuffix(name, ".tmp"):
			if err := os.Remove(s.path(id, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Each call uses its own shared lock handle. The OS releases it on process exit.
func (s *sessionStore) activity(id string) *flock.Flock {
	return flock.New(s.path(id, "activity.lock"))
}

// close closes an open session: it marks it closed for every process,
// deletes its variables and call records, and removes its workspace if it
// is empty. It reports false for a session that was already closed.
func (s *sessionStore) close(id string, expired bool) (bool, error) {
	f, err := os.OpenFile(s.path(id, "closed"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reason := "closed\n"
	if expired {
		reason = "expired\n"
	}
	_, err = f.WriteString(reason)
	err = errors.Join(err, f.Close())
	// The variables may hold secrets: they go with the session.
	s.mu.Lock()
	err = errors.Join(err, s.cleanSecrets(id))
	s.mu.Unlock()
	return true, err
}

// openCount reads only publication and closure markers.
func (s *sessionStore) openCount() (int, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() || !validSessionID(e.Name()) {
			continue
		}
		if _, err := os.Stat(s.path(e.Name(), "session.json")); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, err
		}
		if _, err := os.Stat(s.path(e.Name(), "closed")); errors.Is(err, os.ErrNotExist) {
			n++
		} else if err != nil {
			return 0, err
		}
	}
	return n, nil
}

// list returns every session, the most recently used first.
func (s *sessionStore) list() []sessionMeta {
	entries, _ := os.ReadDir(s.dir)
	var out []sessionMeta
	for _, e := range entries {
		if !e.IsDir() || !validSessionID(e.Name()) {
			continue
		}
		if m, err := s.load(e.Name()); err == nil {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].LastUsed.After(out[b].LastUsed) })
	return out
}

// sweep retries cleanup of closed sessions and expires idle ones. Exclusive
// access protects both the idle decision and the temporary files of active
// calls. A crashed process automatically releases its shared activity lock.
func (s *sessionStore) sweep(now time.Time, idle, stale time.Duration, busy func(sessionMeta) bool) []string {
	entries, _ := os.ReadDir(s.dir)
	var expired []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		if old, ok := strings.CutPrefix(id, ".retired-"); ok && validSessionID(old) {
			_ = os.RemoveAll(filepath.Join(s.dir, id))
			continue
		}
		if !validSessionID(id) {
			continue
		}
		if _, err := os.Stat(s.path(id, "session.json")); err != nil {
			// Only reclaim an abandoned reservation, never unreadable state.
			if fi, serr := e.Info(); errors.Is(err, os.ErrNotExist) && serr == nil && now.Sub(fi.ModTime()) > stale {
				s.discard(id)
			}
			continue
		}
		activity := s.activity(id)
		if locked, err := activity.TryLock(); err != nil || !locked {
			// Explicit close can overlap a long call. A previous cleanup
			// failure should still be retried on the next sweep.
			if s.closed(id) {
				_ = s.cleanSecrets(id)
			}
			continue
		}
		closed, retire := s.sweepIdle(id, now, idle, stale, busy)
		_ = activity.Unlock()
		if closed {
			expired = append(expired, id)
		}
		if retire {
			// On Windows the lock handle must be closed before renaming.
			// The closed marker prevents new admissions in this interval.
			// Detach the whole record before deleting any part of it.
			retired := filepath.Join(s.dir, ".retired-"+id)
			if err := os.Rename(s.path(id), retired); err == nil {
				_ = os.RemoveAll(retired)
			}
		}
	}
	return expired
}

// sweepIdle runs with exclusive access. Legacy processes do not take the
// activity lock, so honor their unexpired shell call directories too.
func (s *sessionStore) sweepIdle(id string, now time.Time, idle, stale time.Duration, busy func(sessionMeta) bool) (closed, retire bool) {
	m, err := s.load(id)
	if err != nil {
		return false, false
	}
	limit := m.idleLimit(idle)
	if m.Closed == nil {
		calls, err := os.ReadDir(s.path(id, "calls"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, false
		}
		running := false
		for _, c := range calls {
			if callOver(c, now, stale) {
				_ = os.RemoveAll(s.path(id, "calls", c.Name()))
			} else if !strings.HasPrefix(c.Name(), startupPrefix) {
				// A background launch holds the activity lock until handoff.
				// Its leftover snapshot cannot extend the session's idle limit.
				running = true
			}
		}
		if running || limit <= 0 || now.Sub(m.LastUsed) <= limit {
			return false, false
		}
		closed, err = s.close(id, true)
		if err != nil || !closed {
			return closed, false
		}
	} else if s.cleanSecrets(id) != nil {
		return false, false
	}
	if m.Workspace != "" {
		if _, err := os.Stat(s.path(id, "workspace-released")); errors.Is(err, os.ErrNotExist) {
			if !s.ownWorkspace(m) {
				// A legacy record may outlive a workspace its owner already removed.
				if _, err := os.Lstat(m.Workspace); !errors.Is(err, os.ErrNotExist) {
					return closed, false
				}
			} else if busy != nil && busy(m) {
				return closed, false
			} else if _, err := s.releaseWorkspace(m); err != nil {
				return closed, false
			}
		} else if err != nil {
			return closed, false
		}
	}
	return closed, m.Closed != nil && limit > 0 && now.Sub(*m.Closed) > limit
}

// ownWorkspace reports whether m's workspace is the one this store would
// give it, <workspace root>/<id>: the only directory closing a session may
// remove (session.json could have been changed to name another).
func (s *sessionStore) ownWorkspace(m sessionMeta) bool {
	return m.Workspace != "" && s.workspace != "" && m.Workspace == filepath.Join(s.workspace, m.ID)
}

// releaseWorkspace makes one final decision about the directory while the
// caller holds the activity lock. Claim the decision before unlinking so even
// a crash immediately after removal cannot authorize deleting a replacement.
func (s *sessionStore) releaseWorkspace(m sessionMeta) (bool, error) {
	marker := s.path(m.ID, "workspace-released")
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var removed bool
	if err = f.Close(); err == nil {
		removed, err = removeIfEmpty(m.Workspace)
	}
	if err != nil {
		return false, errors.Join(err, os.Remove(marker))
	}
	return removed, nil
}

// removeIfEmpty removes dir if it is an empty directory, and reports it.
func removeIfEmpty(dir string) (bool, error) {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, nil
	}
	err = os.Remove(dir)
	// Go maps a nonempty directory to fs.ErrExist on Unix and Windows.
	if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// writeFileAtomic writes b to path through a temporary file and a rename,
// so a reader sees the old content or the new, never a part. Mode 0600.
func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = renameRetry(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// renameRetry is os.Rename. On Windows a rename over a file that another
// goroutine or process has open (to read it, or an antivirus scanner)
// fails for a moment; it is tried again for up to two seconds.
func renameRetry(from, to string) error {
	err := os.Rename(from, to)
	for wait := 5 * time.Millisecond; err != nil && runtime.GOOS == "windows" && wait < 2*time.Second; wait *= 2 {
		time.Sleep(wait)
		err = os.Rename(from, to)
	}
	return err
}

// readFileRetry is os.ReadFile, tried again on Windows while the file is
// being replaced (see renameRetry).
func readFileRetry(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	for wait := 5 * time.Millisecond; err != nil && runtime.GOOS == "windows" && errors.Is(err, fs.ErrPermission) && wait < time.Second; wait *= 2 {
		time.Sleep(wait)
		b, err = os.ReadFile(path)
	}
	return b, err
}

// encode writes d binary-safe: NUL-separated "+NAME=value" and "-NAME"
// entries, by name.
func (d envDelta) encode() []byte {
	var b bytes.Buffer
	for _, k := range d.sorted() {
		if v := d[k]; v != nil {
			b.WriteString("+" + k + "=" + *v)
		} else {
			b.WriteString("-" + k)
		}
		b.WriteByte(0)
	}
	return b.Bytes()
}

// parseDelta reads what encode wrote. Entries with a name the shell
// cannot set are dropped.
func parseDelta(b []byte) envDelta {
	d := envDelta{}
	for _, e := range bytes.Split(b, []byte{0}) {
		if len(e) < 2 {
			continue
		}
		switch e[0] {
		case '+':
			k, v, ok := strings.Cut(string(e[1:]), "=")
			if ok && envNamePattern.MatchString(k) {
				d[k] = &v
			}
		case '-':
			if k := string(e[1:]); envNamePattern.MatchString(k) {
				d[k] = nil
			}
		}
	}
	return d
}

// script is d as POSIX sh for the session's shell to source: export with
// the value in single quotes (inside which sh takes every byte as it is;
// a single quote is written '\”), or unset. Names are checked: only a
// variable name reaches the script outside quotes. `command` keeps a
// readonly variable from ending a POSIX shell (dash) with a special
// builtin's error: that variable is skipped instead. The script ends with
// `:`, so sourcing it fails only if the file cannot be read.
func (d envDelta) script() []byte {
	var b bytes.Buffer
	b.WriteString("# The variables this gomcp session set or unset; gomcp rewrites this file.\n")
	for _, k := range d.sorted() {
		if !envNamePattern.MatchString(k) || !keep(k) {
			continue
		}
		if v := d[k]; v != nil {
			b.WriteString("command export " + k + "=" + shellQuote(*v) + "\n")
		} else {
			b.WriteString("command unset " + k + "\n")
		}
	}
	b.WriteString(":\n")
	return b.Bytes()
}

func (d envDelta) sorted() []string {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// names lists the variables d sets and unsets.
func (d envDelta) names() (set, unset []string) {
	for _, k := range d.sorted() {
		if d[k] != nil {
			set = append(set, k)
		} else {
			unset = append(unset, k)
		}
	}
	return set, unset
}

func (d envDelta) equal(o envDelta) bool {
	if len(d) != len(o) {
		return false
	}
	for k, v := range d {
		w, ok := o[k]
		if !ok || !sameValue(v, w) {
			return false
		}
	}
	return true
}

func sameValue(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// apply returns d with changes made: each variable set or unset as the
// changes say. Variables the changes leave alone keep what d has.
func (d envDelta) apply(changes envDelta) envDelta {
	out := make(envDelta, len(d)+len(changes))
	for k, v := range d {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

// unsaved are the exported variables a session does not keep: the ones
// the shell or gomcp sets in every call (PWD from the directory a call
// starts in, SHLVL, _; IFS, which bash never takes from the environment;
// the session's own GOMCP_ variables) and bash's own, most of them readonly
// or reset by bash, whose export in env.sh would fail or end the shell.
var unsaved = []string{
	"SHLVL", "_", "IFS", "GOMCP_SESSION", "GOMCP_WORKSPACE", "PWD",
	"UID", "EUID", "PPID", "SHELLOPTS", "BASHOPTS", "BASHPID", "BASH_ARGC", "BASH_ARGV", "BASH_ARGV0",
	"BASH_COMMAND", "BASH_EXECUTION_STRING", "BASH_LINENO", "BASH_REMATCH", "BASH_SOURCE", "BASH_SUBSHELL",
	"BASH_TRAPSIG", "BASH_VERSINFO", "BASH_VERSION", "BASH_MONOSECONDS", "LINENO", "RANDOM", "SRANDOM",
	"SECONDS", "EPOCHSECONDS", "EPOCHREALTIME", "HISTCMD", "FUNCNAME", "GROUPS", "DIRSTACK", "PIPESTATUS",
	"COMP_WORDBREAKS",
}

// keep reports whether a session keeps the variable name.
func keep(name string) bool {
	return !slices.Contains(unsaved, name) && !strings.HasPrefix(name, "__gomcp_") && !strings.HasPrefix(name, "__GOMCP_")
}

// envChanges is what a call changed in its exported variables: those
// whose value differs between start (when its command started, after the
// session's variables were applied) and final (when it ended), and those
// it unset.
func envChanges(start, final map[string]string) envDelta {
	d := envDelta{}
	for k, v := range final {
		if !keep(k) || !envNamePattern.MatchString(k) {
			continue
		}
		if sv, ok := start[k]; !ok || sv != v {
			d[k] = &v
		}
	}
	for k := range start {
		if !keep(k) || !envNamePattern.MatchString(k) {
			continue
		}
		if _, ok := final[k]; !ok {
			d[k] = nil
		}
	}
	return d
}

// envEnd is the entry that ends a complete dump of the environment.
const envEnd = "__GOMCP_END="

// parseEnvDump reads the NUL-separated NAME=value list the session shell
// writes. ok is false unless the list ends with envEnd: the shell could
// not list every variable.
func parseEnvDump(b []byte) (env map[string]string, ok bool) {
	entries := bytes.Split(b, []byte{0})
	// The last entry is empty: what follows the last NUL.
	if len(entries) < 2 || len(entries[len(entries)-1]) != 0 || string(entries[len(entries)-2]) != envEnd {
		return nil, false
	}
	env = map[string]string{}
	for _, e := range entries[:len(entries)-2] {
		if k, v, ok := strings.Cut(string(e), "="); ok && k != "" {
			env[k] = v
		}
	}
	return env, true
}
