// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package plugins

import "os"

// ownedByOther cannot answer here: a Windows ACL carries no single owning uid
// to compare against, and syscall.Stat_t does not exist. Ownership is left to
// the mode-bit and symlink checks that private() runs on every platform, and to
// the DACL the plugin directory's own ACL applies.
//
// This file exists so the package compiles off Unix. Before it did, every
// Windows build of VayuPress failed at loader.go with "undefined: syscall.Stat_t"
// — a platform gap, not a policy: nothing here weakens a check Linux makes,
// because the check has no Windows equivalent to make.
func ownedByOther(fi os.FileInfo) (uint32, bool) {
	return 0, false
}
