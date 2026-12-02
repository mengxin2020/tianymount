//go:build !linux

package fusemount

// InvalidateCaches 在非 Linux 平台无 FUSE 缓存，保持空实现，
// 使 webadmin 的缓存清理调用可以跨平台编译。
func InvalidateCaches() {}
