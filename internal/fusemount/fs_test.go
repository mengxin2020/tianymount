//go:build linux

package fusemount

import (
	"testing"

	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestNodeModeAllowsOtherUsers(t *testing.T) {
	dir := (&node{isDir: true}).mode()
	file := (&node{}).mode()
	if dir&fuse.S_IFDIR == 0 || dir&0777 != 0777 {
		t.Fatalf("directory mode = %o", dir)
	}
	if file&fuse.S_IFREG == 0 || file&0666 != 0666 {
		t.Fatalf("file mode = %o", file)
	}
}
