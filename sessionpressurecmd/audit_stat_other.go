//go:build !unix

package sessionpressurecmd

import "os"

func auditFileDevIno(info os.FileInfo) (dev, ino uint64, ok bool) {
	return 0, 0, false
}
