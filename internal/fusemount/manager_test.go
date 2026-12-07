//go:build linux

package fusemount

import "testing"

func TestMountInfoForTianyiMount(t *testing.T) {
	const data = `24 1 0:39 / /mnt/tianyi rw,nosuid,nodev - fuse.tianyi-mount tianyi-mount rw,user_id=0
25 1 0:40 / /mnt/other rw - fuse.sshfs /dev/fuse rw
26 1 8:1 / /vol1 rw - ext4 /dev/sda1 rw
27 1 0:41 / /mnt/space\040name rw - fuse.tianyi-mount tianyi-mount rw
`

	fstype, source, ok := mountInfoFor(data, "/mnt/tianyi")
	if !ok {
		t.Fatal("tianyi mount not found")
	}
	if !isTianyiMountEntry(fstype, source) {
		t.Fatalf("tianyi mount entry = (%q, %q)", fstype, source)
	}

	fstype, source, ok = mountInfoFor(data, "/mnt/other")
	if !ok || isTianyiMountEntry(fstype, source) {
		t.Fatalf("other FUSE mount should not be treated as tianyi: (%q, %q, %v)", fstype, source, ok)
	}

	fstype, source, ok = mountInfoFor(data, "/vol1")
	if !ok || isTianyiMountEntry(fstype, source) {
		t.Fatalf("bind/ext4 mount should not be treated as tianyi: (%q, %q, %v)", fstype, source, ok)
	}

	// mountinfo 的空格转义必须解码后再匹配。
	fstype, source, ok = mountInfoFor(data, "/mnt/space name")
	if !ok || !isTianyiMountEntry(fstype, source) {
		t.Fatalf("escaped mountpoint not matched: (%q, %q, %v)", fstype, source, ok)
	}
}
