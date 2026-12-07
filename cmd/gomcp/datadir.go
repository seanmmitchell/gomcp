package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/seanmmitchell/gomcp/internal/privfs"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

// currentUser looks up the user gomcp runs as (a variable for tests).
var currentUser = user.Current

// checkDataDir fails when the data directory is empty: set so on purpose
// (--data-dir= or GOMCP_DATA_DIR=), which would put the jobs and the audit
// database in the current directory, or left so by defaultDataDir when
// there is no home directory.
func (s *state) checkDataDir(fs *flag.FlagSet) error {
	if strings.TrimSpace(s.dataDir) != "" {
		return nil
	}
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == "data-dir" })
	if _, env := os.LookupEnv("GOMCP_DATA_DIR"); set || env {
		return errors.New("--data-dir (GOMCP_DATA_DIR) is empty: set it to a directory of your own")
	}
	return errors.New("no home directory to keep the data directory in: set --data-dir (GOMCP_DATA_DIR)")
}

// defaultAuditDB reports whether the audit log is the SQLite database in
// the data directory (no --audit-dsn or --audit-dsn-file).
func (s *state) defaultAuditDB() bool {
	return s.auditDB == "sqlite" && s.auditDSN == "" && s.auditDSNFile == ""
}

// jobsEnabled reports whether cfg serves bash, whose background jobs keep
// their files in <data-dir>/jobs.
func jobsEnabled(cfg tools.Config) bool {
	for _, t := range tools.List(cfg) {
		if t.Name == "bash" {
			return t.Enabled
		}
	}
	return false
}

// prepareDataDir creates the data directory when the default audit
// database or the job tools use it, and its jobs directory when the job
// tools do, and makes sure they are the user's own (see privfs): another
// local user who made them first could read the audit log and job output,
// plant job records or redirect job files through symlinks. One that is
// not created is still checked if it exists, as wait_for reads job
// records from it.
func prepareDataDir(dir string, auditDB, jobs bool) error {
	for _, d := range []struct {
		path   string
		create bool
	}{{dir, auditDB || jobs}, {filepath.Join(dir, "jobs"), jobs}} {
		var err error
		if d.create {
			err = privfs.MkdirAll(d.path)
		} else if _, lerr := os.Lstat(d.path); lerr == nil {
			err = privfs.CheckDir(d.path)
		}
		if err != nil {
			return fmt.Errorf("data directory: %w (--data-dir sets another)", err)
		}
	}
	return nil
}
