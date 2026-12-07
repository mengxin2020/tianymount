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
	personal  *fusemount.Manager
	family    *fusemount.Manager
	client    *cloud189.Client
	familyMu  sync.Mutex
	familyGen uint64 // 每次重置家庭云上下文递增，丢弃网络调用期间的旧结果
}

func (m *multiFuse) mgr(space string) *fusemount.Manager {
	if space != "family" {
		return m.personal
	}
	for {
		m.familyMu.Lock()
		if m.family != nil {
			fam := m.family
			m.familyMu.Unlock()
			return fam
		}
		gen := m.familyGen
		m.familyMu.Unlock()

		// familyID() 可能触发 FamilyList 网络调用，必须在锁外执行。
		mp, _, _ := m.client.FamilyFuseSettings()
		famCLI := m.client.ForSpace("family", m.familyID())
		fam := fusemount.NewManager(famCLI, mp)

		m.familyMu.Lock()
		if m.familyGen != gen {
			// 网络调用期间发生了换账号/关闭家庭云，丢弃旧结果并按最新状态重试。
			m.familyMu.Unlock()
			continue
		}
		if m.family == nil {
			m.family = fam
		}
		result := m.family
		m.familyMu.Unlock()
		return result
	}
}

// existingMgr 只返回已经存在的 Manager，不触发家庭云派生或网络调用。
func (m *multiFuse) existingMgr(space string) *fusemount.Manager {
	if space != "family" {
		return m.personal
	}
	m.familyMu.Lock()
	defer m.familyMu.Unlock()
	return m.family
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
	m.familyGen++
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
	if space != "family" {
		return m.personal.FuseStatus()
	}
	// 状态查询不应为了拿 familyID 触发 FamilyList 网络调用。
	// 已有 Manager 直接复用；没有则用配置中的挂载点构造只读状态视图。
	if mgr := m.existingMgr("family"); mgr != nil {
		return mgr.FuseStatus()
	}
	mp, _, _ := m.client.FamilyFuseSettings()
	return fusemount.NewManager(m.client, mp).FuseStatus()
}
func (m *multiFuse) FuseMountFor(space, mp string, allow bool) error {
	return m.mgr(space).FuseMount(mp, allow)
}
func (m *multiFuse) FuseUnmountFor(space string) error {
	mgr := m.existingMgr(space)
	if mgr == nil {
		// 从未创建过该空间的 Manager：不要为了卸载去查询家庭列表。
		return nil
	}
	return mgr.FuseUnmount()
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
