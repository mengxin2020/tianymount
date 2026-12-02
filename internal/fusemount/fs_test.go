//go:build linux

package fusemount

import (
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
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

func TestNodeMetaConcurrentAccess(t *testing.T) {
	n := &node{id: "root", isDir: true, mtime: time.Now()}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				n.setMeta("id", int64(j), false, time.Now(), "a/b")
				n.setSize(int64(i + j))
				_ = n.getID()
				_ = n.getSize()
				_ = n.getPath()
				_ = n.isDirectory()
				_ = n.mode()
				var attr fuse.Attr
				n.fillAttr(&attr)
			}
		}(i)
	}
	wg.Wait()
}

func TestOctalUnescape(t *testing.T) {
	got := octalUnescape(`/vol1/1000/\345\256\266\345\272\255\344\272\221\040x`)
	if want := "/vol1/1000/家庭云 x"; got != want {
		t.Fatalf("octalUnescape = %q, want %q", got, want)
	}
}

func TestErrnoFromErr(t *testing.T) {
	cases := []struct {
		err  error
		want syscall.Errno
	}{
		{nil, fs.OK},
		{os.ErrNotExist, syscall.ENOENT},
		{errors.New("not found: abc"), syscall.ENOENT},
		{os.ErrPermission, syscall.EACCES},
		{errors.New("something else"), syscall.EIO},
	}
	for _, c := range cases {
		if got := errnoFromErr(c.err); got != c.want {
			t.Errorf("errnoFromErr(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
