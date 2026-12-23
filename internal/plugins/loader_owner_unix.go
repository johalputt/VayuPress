// SPDX-License-Identifier: Apache-2.0

//go:build unix

package plugins

import (
	"os"
	"syscall"
)

// ownedByOther reports whether path is owned by neither root nor this process's
// user, and returns the owner's uid for the message. Whoever can write a
// plugin's files runs code as the server, so a file another user owns is
// refused even when its mode bits look private.
func ownedByOther(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	if st.Uid != 0 && int(st.Uid) != os.Getuid() {
		return st.Uid, true
	}
	return 0, false
}
