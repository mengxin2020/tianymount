//go:build !linux

package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
	"github.com/tianyi-mount/tianyi-mount/internal/webadmin"
)

func fuseCmd(args []string) {
	fmt.Fprintln(os.Stderr, "FUSE 挂载仅支持 Linux（飞牛 NAS / Docker Linux 容器）。")
	fmt.Fprintln(os.Stderr, "在 Windows/macOS 上请使用 webdav 命令。")
	os.Exit(1)
}

type unsupportedFuse struct{}

func (unsupportedFuse) FuseStatus() map[string]interface{} {
	return map[string]interface{}{"supported": false, "mounted": false, "error": "当前平台不支持 FUSE"}
}
func (unsupportedFuse) FuseMount(string, bool) error {
	return errors.New("当前平台不支持 FUSE")
}
func (unsupportedFuse) FuseUnmount() error   { return errors.New("当前平台不支持 FUSE") }
func (unsupportedFuse) FuseApplyRoot() error { return errors.New("当前平台不支持 FUSE") }
func (unsupportedFuse) FuseStatusFor(string) map[string]interface{} {
	return map[string]interface{}{"supported": false, "mounted": false, "error": "当前平台不支持 FUSE"}
}
func (unsupportedFuse) FuseMountFor(string, string, bool) error {
	return errors.New("当前平台不支持 FUSE")
}
func (unsupportedFuse) FuseUnmountFor(string) error { return errors.New("当前平台不支持 FUSE") }

func newFuseController(c *cloud189.Client) webadmin.FuseController { return unsupportedFuse{} }
