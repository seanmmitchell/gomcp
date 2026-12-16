package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// A bash call in a session is still a fresh shell, so timeouts, process
// group kills, sudo and background jobs work as they do without sessions,
// and the session outlives gomcp. What makes it feel like one terminal is
// sessionScript, which the shell runs in place of the bare command, after
// its login profile:
//
//  1. it exports GOMCP_SESSION and GOMCP_WORKSPACE, changes to the call's
//     directory (again: a profile may have changed it) and sources the
//     call's private snapshot of the variables earlier calls exported or unset;
//  2. a background job, which saves nothing, then execs a new shell (the
//     bash tool's, without its login flag) for the command, so that the
//     command's process is the job's, as without sessions: a signal from
//     job_kill (HUP, USR1, a TERM the program handles) reaches the program
//     and not a wrapper shell that would die of it. The job keeps the
//     exported variables and the directory, not the functions or the shell
//     variables the profile set;
//  3. a foreground call writes the working directory to <out>/cwd0 and the
//     exported variables to <out>/start;
//  4. it runs the command with eval, as `sh -c` would, with no positional
//     parameters;
//  5. when the command ends, also by exit, set -e or the SIGTERM of a
//     timeout, it writes the working directory to <out>/cwd and the
//     exported variables to <out>/final, then creates <out>/done.
//
// gomcp then stores what the call changed: the variables that differ
// between start and final (see envChanges), and the directory if cwd is
// not cwd0.
//
// The command is an argument, never part of the script, and everything
// the script writes is data that gomcp parses (NUL-separated NAME=value
// lists ending in an __GOMCP_END entry, so a list cut short is not taken
// for one without variables); the one script gomcp writes from a session's
// values quotes each value (see envDelta.script).
//
// The script shares the shell with the command, so it guards against
// what the command may have changed: its names start with __gomcp_ (and
// the lists leave such names out); listing the variables runs in a
// subshell that resets IFS and the shell options (set -u, -x, -f, ...),
// and with stderr discarded, so `set -x` does not trace the values into
// the output; the save writes its files from a subshell too, so its umask
// and options do not reach an EXIT trap of the command's; it drops the
// command's ERR, DEBUG and RETURN traps (bash) once the command ends, so
// they do not fire on the save (bash restores them after a function, so
// this is not done in one); builtins run through `command`, so a
// function named printf or pwd does not change what is saved; awk (where
// bash's compgen is missing) is found before the command can break PATH;
// a second save (the EXIT trap after the explicit one) does nothing. The
// script ends by returning the command's status from a function, not with
// exit, which would run ~/.bash_logout in a login shell.
// It is one line, so bash numbers the lines of the command as it would
// for `bash -c command` (bash 4 and later; bash 3.2, macOS's /bin/bash,
// numbers the lines of an eval from 1). On Windows cygpath converts the
// logical shell directory and expands short names without resolving junctions.
//
// What is not saved: a call whose shell is killed (SIGKILL, every
// timeout on Windows), replaced (exec) or ends through an EXIT trap of the
// command's own; exported variables without a value, and exported bash
// arrays (which no program gets); and everything that is not an exported
// variable or the directory.
//
// Arguments: $1 session ID, $2 workspace, $3 private restore script, $4
// start directory, $5 foreground output directory, $6 command, $7 job
// handoff marker, $8 host OS, then the configured non-login shell argv
// for a background launch or the restore marker for a foreground call.
var sessionScript = oneLine(`
GOMCP_SESSION=$1; GOMCP_WORKSPACE=$2; export GOMCP_SESSION GOMCP_WORKSPACE;
__gomcp_e=$3; __gomcp_w=$4; __gomcp_d=$5; __gomcp_c=$6; __gomcp_ready=$7; __gomcp_os=$8; shift 8; __gomcp_saved=; __gomcp_b=; __gomcp_awk=; __gomcp_t=${BASH_VERSION:+1};
__gomcp_cwd() { if [ "$__gomcp_os" = windows ]; then /usr/bin/cygpath -aml -- "$(command pwd -L)" 2>/dev/null || command pwd -W; else command pwd -L; fi; };
__gomcp_here=$PWD;
if [ "$__gomcp_os" = windows ]; then __gomcp_here=$(__gomcp_cwd); __gomcp_long=$(/usr/bin/cygpath -aml -- "$__gomcp_w" 2>/dev/null) && __gomcp_w=$__gomcp_long; fi;
[ "$__gomcp_here" = "$__gomcp_w" ] || command cd -- "$__gomcp_w" || exit 125;
case $- in *x*) __gomcp_x=1; set +x ;; *) __gomcp_x= ;; esac;
case $- in *v*) __gomcp_v=1; set +v ;; *) __gomcp_v= ;; esac;
command . "$__gomcp_e" || { command printf '%s\n' "gomcp: could not restore the session's variables from $__gomcp_e (was the session closed?)" >&2; exit 125; };
[ -z "$__gomcp_v" ] || set -v; [ -z "$__gomcp_x" ] || set -x;
if [ -n "$__gomcp_ready" ]; then : >"$__gomcp_ready" || exit 125;
	if [ "$__gomcp_os" = windows ]; then while [ ! -s "$__gomcp_ready" ]; do command -p sleep 0.05 || exit 125; done; fi;
	exec "$@" "$__gomcp_c" "$0"; fi;
__gomcp_restored=$1; shift;
if [ -n "$__gomcp_t" ] && command -v compgen >/dev/null 2>&1; then __gomcp_b=1;
else __gomcp_awk=$(command -v awk 2>/dev/null || command -p -v awk 2>/dev/null); fi;
__gomcp_dump() ( set +euxvaC -f; unset IFS; __gomcp_ok=; __gomcp_s=; __gomcp_a=' ';
	if [ -n "$__gomcp_b" ]; then
		for __gomcp_n in $(compgen -A arrayvar; echo __gomcp_s; compgen -e; echo __gomcp_ok); do
			case $__gomcp_n in __gomcp_s) __gomcp_s=1 ;; __gomcp_ok) __gomcp_ok=1 ;; __gomcp_* | __GOMCP_*) ;;
			*) if [ -z "$__gomcp_s" ]; then __gomcp_a="$__gomcp_a$__gomcp_n ";
			else case $__gomcp_a in *" $__gomcp_n "*) ;; *) command printf '%s=%s\000' "$__gomcp_n" "${!__gomcp_n}" ;; esac; fi ;; esac;
		done;
	elif [ -n "$__gomcp_awk" ]; then
		for __gomcp_n in $("$__gomcp_awk" 'BEGIN { for (k in ENVIRON) print k; print "__gomcp_ok" }'); do
			case $__gomcp_n in __gomcp_ok) __gomcp_ok=1 ;; __gomcp_* | __GOMCP_* | [!A-Za-z_]* | *[!A-Za-z0-9_]*) ;; *) eval "__gomcp_v=\${$__gomcp_n}"; command printf '%s=%s\000' "$__gomcp_n" "$__gomcp_v" ;; esac;
		done;
	fi;
	[ -n "$__gomcp_ok" ] && command printf '__GOMCP_END=\000' );
__gomcp_save() { [ -z "$__gomcp_saved" ] || return 0; __gomcp_saved=1;
	( set +euC; command umask 077; __gomcp_cwd >"$__gomcp_d/cwd"; __gomcp_dump >"$__gomcp_d/final"; : >"$__gomcp_d/done" ) || :; };
__gomcp_ret() { return "$__gomcp_rc"; };
{ __gomcp_cwd >"$__gomcp_d/cwd0"; __gomcp_dump >"$__gomcp_d/start"; } 2>/dev/null;
: >"$__gomcp_restored" || exit 125;
trap '{ __gomcp_save; } 2>/dev/null' EXIT;
trap '{ __gomcp_save; } 2>/dev/null; trap - TERM; command kill -TERM "$$"' TERM;
set --; eval "$__gomcp_c"; { __gomcp_rc=$?; [ -z "$__gomcp_t" ] || trap - ERR DEBUG RETURN; __gomcp_save; __gomcp_ret; } 2>/dev/null
`)

// oneLine joins the lines of a script written one statement per line (each
// ending in a separator or a keyword that needs none) into one line.
func oneLine(s string) string {
	var parts []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, " ")
}

// posixShell reports whether the bash tool's shell runs sessionScript: a
// POSIX sh (bash, dash, ash) given the command with -c, as in "bash -lc".
// zsh is left out (it does not split words, and its `command` does not run
// builtins), and so are the untested ksh and mksh. Elsewhere (PowerShell)
// a session still starts each call in its directory but keeps no state
// between calls.
func posixShell(shell []string) bool {
	if len(shell) < 2 {
		return false
	}
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(shell[0])), ".exe")
	if !slices.Contains([]string{"bash", "sh", "dash", "ash"}, name) {
		return false
	}
	command := false
	for i := 1; i < len(shell); i++ {
		arg := shell[i]
		switch {
		case arg == "--" || arg == "-":
			return command && i == len(shell)-1
		case arg == "--rcfile" || arg == "--init-file":
			i++
		case strings.HasPrefix(arg, "--"):
			continue
		case strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+"):
			command = command || arg[0] == '-' && strings.ContainsRune(arg, 'c')
			if strings.ContainsAny(arg, "oO") {
				i++
			}
		default:
			return false // a script or command was already supplied
		}
		if i >= len(shell) {
			return false // the caller's command would become an option argument
		}
	}
	return command
}

// Session closure immediately erases calls/ and its environment snapshots.
// Keep the empty readiness signal outside it until the active call returns.
func (r *registry) restoredMarker(m sessionMeta, call string) string {
	return r.sessions.path(m.ID, ".restored-"+filepath.Base(call))
}

// sessionArgv restores the snapshot in call before running the command.
// A background shell signals ready once it has consumed that snapshot.
func (r *registry) sessionArgv(m sessionMeta, command, dir, call, ready string) []string {
	shell := r.cfg.Shell
	argv0 := strings.TrimSuffix(filepath.Base(shell[0]), ".exe")
	argv := append(slices.Clone(shell), sessionScript, argv0, m.ID, filepath.ToSlash(m.Workspace),
		filepath.ToSlash(filepath.Join(call, "restore.sh")), filepath.ToSlash(dir), filepath.ToSlash(call),
		command, filepath.ToSlash(ready), runtime.GOOS)
	if ready != "" {
		argv = append(argv, plainShell(shell)...)
	} else {
		argv = append(argv, filepath.ToSlash(r.restoredMarker(m, call)))
	}
	return argv
}

// plainShell preserves the configured command options for the job. The
// wrapper has already run the login profile.
func plainShell(shell []string) []string {
	path := shell[0]
	if p, err := exec.LookPath(path); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			path = abs
		}
	}
	argv := []string{filepath.ToSlash(path)}
	for i := 1; i < len(shell); i++ {
		arg := shell[i]
		switch arg {
		case "--login", "-l":
			continue
		case "-o", "+o", "-O", "+O", "--rcfile", "--init-file":
			if i+1 < len(shell) {
				argv = append(argv, arg, shell[i+1])
				i++
				continue
			}
		default:
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
				arg = strings.ReplaceAll(arg, "l", "")
				if arg == "-" {
					continue
				}
			}
		}
		argv = append(argv, arg)
	}
	return argv
}

// shellCall writes a per-call restore script from the single committed env
// file. Values stay off command lines, including the tmux client's argv.
func (s *sessionStore) shellCall(id, prefix string) (string, error) {
	out, err := s.callDir(id, prefix)
	if err != nil {
		return "", err
	}
	env, err := s.env(id)
	if err == nil {
		err = os.WriteFile(filepath.Join(out, "restore.sh"), env.script(), 0600)
	}
	if err != nil || s.closed(id) {
		_ = os.RemoveAll(out)
		if err == nil {
			err = errors.New("the session was closed during this call")
		}
		return "", err
	}
	return out, nil
}

// sessionStartDir is where a call in session m starts: cwd resolved against
// the session's directory, else that directory. If that directory is gone
// the call starts in the session's workspace, or the home directory, and
// note says so.
func (r *registry) sessionStartDir(m sessionMeta, cwd string) (dir, note string) {
	base := m.Cwd
	if !isDir(base) {
		switch {
		case base == "":
			base = home()
		case workspaceOK(m):
			note = "[the session's directory " + m.Cwd + " is gone; this call started in its workspace]\n"
			base = m.Workspace
		default:
			note = "[the session's directory " + m.Cwd + " is gone; this call started in the home directory]\n"
			base = home()
		}
	}
	if cwd != "" {
		return expandPathIn(base, cwd), note
	}
	return base, note
}

// sessionEnv is the environment a call in a session starts with: nil
// (gomcp's) for a shell that runs sessionScript, which exports the
// session's variables itself; else gomcp's with GOMCP_SESSION and
// GOMCP_WORKSPACE, and PWD set to dir as a shell expects (exec sets it
// only for a nil Env).
func (r *registry) sessionEnv(m sessionMeta, dir string) []string {
	if posixShell(r.cfg.Shell) {
		return nil
	}
	env := os.Environ()
	if runtime.GOOS != "windows" && filepath.IsAbs(dir) {
		env = append(env, "PWD="+dir)
	}
	return append(env, sessionVars(m)...)
}

func sessionVars(m sessionMeta) []string {
	return []string{"GOMCP_SESSION=" + m.ID, "GOMCP_WORKSPACE=" + m.Workspace}
}

// runInSession runs a foreground bash call in the session in ctx and
// stores what it changed. It returns run's result, a note to put before
// the output and one to put after it.
func (r *registry) runInSession(ctx context.Context, m sessionMeta, in bashIn, timeout time.Duration, runner func(context.Context, runOpts, string, ...string) (result, error)) (res result, before, after string, err error) {
	dir, before := r.sessionStartDir(m, in.Cwd)
	if !posixShell(r.cfg.Shell) {
		// It keeps no state: the shell as without sessions, in the
		// session's directory.
		argv := append(slices.Clone(r.cfg.Shell), in.Command)
		res, err = runner(ctx, runOpts{Dir: dir, Timeout: timeout, Max: r.cfg.MaxOutput, Env: r.sessionEnv(m, dir)}, argv[0], argv[1:]...)
		return res, before, "", err
	}
	out, err := r.sessions.shellCall(m.ID, callDeadline(timeout))
	if err != nil {
		if r.sessions.closed(m.ID) {
			return result{}, "", "", errors.New("the session was closed during this call")
		}
		return result{}, "", "", err
	}
	argv := r.sessionArgv(m, in.Command, dir, out, "")
	defer os.RemoveAll(out)
	ready := r.restoredMarker(m, out)
	defer os.Remove(ready)
	// Every argument double-quoted on Windows (see quoteArgs).
	opts := runOpts{Dir: dir, Timeout: timeout, Max: r.cfg.MaxOutput, Env: r.sessionEnv(m, dir),
		QuoteArgs: true, ready: ready}
	res, err = runner(ctx, opts, argv[0], argv[1:]...)
	if res.job != nil {
		// The shell has consumed the snapshot. A handed-off command never
		// commits a late cd/export.
		return res, before, "", err
	}
	if err != nil {
		return res, before, "", err
	}
	// A call that started elsewhere because the session's directory is
	// gone moves the session to where it ends.
	gone := in.Cwd == "" && before != ""
	return res, before, r.saveCall(m, out, in.Cwd != "", gone), nil
}

// saveCall stores what a call in session m changed: its exported
// variables, applied to what other calls stored meanwhile, and its working
// directory, unless the call ran in a cwd of its own. gone says the call
// started elsewhere than the session's directory, which is gone: the
// session then moves to wherever the call ends. It returns the notes for
// the agent: where the session is now if the call moved it, and what was
// not saved.
func (r *registry) saveCall(m sessionMeta, out string, ownCwd, gone bool) string {
	read := func(name string) ([]byte, bool) {
		b, err := os.ReadFile(filepath.Join(out, name))
		return b, err == nil
	}
	// Closing removes the call's directory, so a closed session's call
	// leaves no done either.
	if r.sessions.closed(m.ID) {
		return "[the session was closed during this call: nothing was saved]\n"
	}
	if _, done := read("done"); !done {
		return "[session state not saved: this call's shell was killed, replaced (exec) or ended by an EXIT trap " +
			"of its own, so its cd and exports do not carry over]\n"
	}
	var notes []string
	// The variables.
	startb, _ := read("start")
	finalb, _ := read("final")
	start, ok1 := parseEnvDump(startb)
	final, ok2 := parseEnvDump(finalb)
	if ok1 && ok2 {
		changes := envChanges(start, final)
		if ownCwd {
			delete(changes, "OLDPWD") // a cd in a cwd of the call's own does not count
		}
		if err := r.sessions.applyEnv(m.ID, changes); err != nil {
			notes = append(notes, "[this call's exported variables could not be saved: "+err.Error()+"]")
		}
	} else {
		notes = append(notes, "[this call's exported variables could not be read, so they do not carry over]")
	}
	// The directory: moved if the shell ended somewhere else than where the
	// command started (the shell writes both the same way).
	cwd0, _ := read("cwd0")
	cwdb, _ := read("cwd")
	shellCwd := strings.TrimSuffix(string(cwdb), "\n")
	cwd := filepath.Clean(shellCwd)
	startCwd := filepath.Clean(strings.TrimSuffix(string(cwd0), "\n"))
	moved := shellCwd != "" && (gone || startCwd != cwd)
	// Another call of the session may have moved it while this one ran.
	now := m.Cwd
	if cur, err := r.sessions.load(m.ID); err == nil {
		now = cur.Cwd
	}
	other := ""
	if now != m.Cwd {
		other = "another call moved the session to " + now + " meanwhile"
	}
	switch {
	case !moved:
		if other != "" {
			notes = append(notes, "["+other+"]")
		}
	case ownCwd:
		notes = append(notes, "[cwd was given, so this call's cd does not move the session: it stays in "+now+"]")
	case !filepath.IsAbs(cwd) || !isDir(cwd):
		notes = append(notes, fmt.Sprintf("[the session stays in %s: this call ended in %s, which is not a directory gomcp can start a call in]", now, shellCwd))
	default:
		if err := r.sessions.setCwd(m.ID, cwd); err != nil {
			notes = append(notes, "[the session's new directory could not be saved: "+err.Error()+"]")
			break
		}
		if other != "" {
			other = "; " + other + ", and this call's cd replaces that"
		}
		notes = append(notes, "[session cwd: "+cwd+other+"]")
	}
	return strings.Join(notes, "\n")
}
