//go:build linux

package main

import (
	"flag"
	"fmt"
	"os"
	"sync"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
	"github.com/tianyi-mount/tianyi-mount/internal/fusemount"
	"github.com/tianyi-mount/tianyi-mount/internal/webadmin"
)

func fuseCmd(args []string) {
	fs := flag.NewFlagSet("fuse", flag.ExitOnError)
	mount := fs.String("mount", "", "挂载点目录（必需）")
	allowOther := fs.Bool("allow-other", false, "允许其他用户访问挂载点")
	_ = fs.Parse(args)
	if *mount == "" {
		fmt.Fprintln(os.Stderr, "必须指定 -mount 挂载点")
		os.Exit(1)
	}
	c := newClient()
	fmt.Println("挂载天翼云到", *mount, "（Ctrl+C 卸载）")
	if err := fusemount.Mount(c, *mount, *allowOther); err != nil {
		fmt.Fprintln(os.Stderr, "FUSE 挂载失败:", err)
		os.Exit(1)
	}
}

// multiFuse 管理个人云与家庭云两个独立的 FUSE 挂载点
type multiFuse struct {
	personal *fusemount.Manager
	family   *fusemount.Manager
	client   *cloud189.Client
	familyMu sync.Mutex
}

func (m *multiFuse) mgr(space string) *fusemount.Manager {
	if space == "family" {
		m.familyMu.Lock()
		if m.family != nil {
			fam := m.family
			m.familyMu.Unlock()
			return fam
		}
		m.familyMu.Unlock()
		// familyID() 可能触发 FamilyList 网络调用，必须在锁外执行
		mp, _ := m.client.FamilyFuseSettings()
		if mp == "" {
			mp = "/vol1/1000/家庭云"
		}
		famCLI := m.client.ForSpace("family", m.familyID())
		fam := fusemount.NewManager(famCLI, mp)
		m.familyMu.Lock()
		if m.family == nil {
			m.family = fam
		}
		result := m.family
		m.familyMu.Unlock()
		return result
	}
	return m.personal
}

func (m *multiFuse) familyID() string {
	_, fid := m.client.SpaceConfig()
	if fid == "" {
		if fams, err := m.client.FamilyList(); err == nil && len(fams) > 0 {
			fid = fmt.Sprint(fams[0].FamilyID)
		}
	}
	return fid
}

// ResetFamily 在换账号/换家庭后丢弃旧的家庭云 Manager 与派生客户端
func (m *multiFuse) ResetFamily() {
	m.familyMu.Lock()
	old := m.family
	m.family = nil
	m.familyMu.Unlock()
	// 必须先卸载旧挂载点再丢弃 Manager，否则旧 server 仍绑定旧 familyID 服务，
	// 且新 Manager 会因挂载点被占用而无法挂载。
	if old != nil {
		_ = old.FuseUnmount()
	}
}

// Shutdown 只卸载已存在的挂载，不触发 FamilyList 等网络调用，供进程退出使用
func (m *multiFuse) Shutdown() {
	m.familyMu.Lock()
	fam := m.family
	m.familyMu.Unlock()
	if fam != nil {
		_ = fam.FuseUnmount()
	}
	_ = m.personal.FuseUnmount()
}

func (m *multiFuse) FuseStatus() map[string]interface{}    { return m.personal.FuseStatus() }
func (m *multiFuse) FuseMount(mp string, allow bool) error { return m.personal.FuseMount(mp, allow) }
func (m *multiFuse) FuseUnmount() error                    { return m.personal.FuseUnmount() }
func (m *multiFuse) FuseApplyRoot() error                  { return m.personal.FuseApplyRoot() }

func (m *multiFuse) FuseStatusFor(space string) map[string]interface{} {
	return m.mgr(space).FuseStatus()
}
func (m *multiFuse) FuseMountFor(space, mp string, allow bool) error {
	return m.mgr(space).FuseMount(mp, allow)
}
func (m *multiFuse) FuseUnmountFor(space string) error {
	return m.mgr(space).FuseUnmount()
}

// newFuseController 返回 Linux 上的 FUSE 挂载控制器
func newFuseController(c *cloud189.Client) webadmin.FuseController {
	mp, _, auto := c.FuseSettings()
	p := fusemount.NewManager(c, mp)
	// 未开启自动挂载时，清掉上次进程留下的失效挂载，避免显示“已挂载”却不可用
	if !auto {
		p.CleanStale()
	}
	return &multiFuse{personal: p, client: c}
}
