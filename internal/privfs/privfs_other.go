//go:build !unix

package privfs

import "io/fs"

const oNoFollow = 0

// checkPrivate and checkParents check nothing: Windows has no Unix owner
// and mode bits (its ACLs are not checked yet).
func checkPrivate(string, fs.FileInfo, fs.FileMode, string) error { return nil }

func checkParents(string) error { return nil }
