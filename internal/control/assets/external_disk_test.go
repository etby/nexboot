package assets

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tianwei/diskless/internal/control/errs"
	"github.com/tianwei/diskless/internal/control/place"
	"github.com/tianwei/diskless/internal/domain"
	"github.com/tianwei/diskless/internal/storage"
	"github.com/tianwei/diskless/internal/storage/iscsi"
	"github.com/tianwei/diskless/internal/store"
	"github.com/tianwei/diskless/internal/xlsx"
)

// seedExternalGroup 直接写一条外部分组：没有本地镜像、配置或还原点，也不需要存储池。
func seedExternalGroup(t *testing.T, ctx context.Context, st store.Store) domain.Group {
	t.Helper()
	group := domain.Group{
		ID: "grp-ext", Name: "truenas", StartIP: "192.168.9.10", ClientMax: 10,
		Gateway: "192.168.9.1", Netmask: "255.255.255.0", DNS1: "8.8.8.8",
		BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, group); err != nil {
		t.Fatal(err)
	}
	return group
}

func seedExternalTerminal(t *testing.T, ctx context.Context, st store.Store, id, mac, ip, groupID string) domain.Terminal {
	t.Helper()
	terminal := domain.Terminal{ID: id, MAC: mac, IP: ip, GroupID: groupID, State: domain.TerminalStateUnknown}
	if err := st.Terminals().Create(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	return terminal
}

func seedExternalBinding(t *testing.T, st store.Store, terminalID, portal, targetIQN string, lun int) {
	t.Helper()
	if err := st.ExternalISCSIDisks().Upsert(context.Background(), domain.ExternalISCSIDisk{
		TerminalID: terminalID, Portal: portal, TargetIQN: targetIQN, LUN: lun,
		UpdatedAt: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGroupServiceCreatesExternalGroupWithoutLocalImage(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	svc := newGroupService(st)

	group, err := svc.Create(ctx, GroupRequest{
		Name: "truenas", StartIP: "192.168.9.10", ClientMax: 10, Gateway: "192.168.9.1",
		Netmask: "255.255.255.0", DNS1: "8.8.8.8", BootMode: "external",
	})
	if err != nil {
		t.Fatal(err)
	}
	if group.BootMode != domain.GroupBootModeExternal {
		t.Fatalf("boot mode = %q", group.BootMode)
	}
	if group.SystemImageID != "" || group.SystemConfigID != "" || group.SystemReductionID != "" {
		t.Fatalf("external group kept local system triple: %#v", group)
	}
	// NULL 读回空字符串：外部分组不应因为缺少本地对象而读失败。
	got, err := st.Groups().Get(ctx, group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.BootMode != domain.GroupBootModeExternal || got.SystemImageID != "" {
		t.Fatalf("stored group = %#v", got)
	}
}

func TestGroupServiceRejectsLocalTripleOnExternalGroup(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	svc := newGroupService(st)

	req := GroupRequest{
		Name: "truenas", StartIP: "192.168.9.10", ClientMax: 10, Gateway: "192.168.9.1",
		Netmask: "255.255.255.0", BootMode: "external",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	}
	if _, err := svc.Create(ctx, req); !errors.Is(err, ErrGroupExternalLocalSystem) {
		t.Fatalf("err = %v", err)
	}
}

func TestGroupServiceBootModeIsImmutableAfterCreate(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	svc := newGroupService(st)
	group, err := svc.Create(ctx, GroupRequest{
		Name: "truenas", StartIP: "192.168.9.10", ClientMax: 10, Gateway: "192.168.9.1",
		Netmask: "255.255.255.0", BootMode: "external",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 省略 boot_mode 的编辑保持外部模式。
	if _, err := svc.Update(ctx, group.ID, GroupRequest{
		Name: "truenas-2", IsDefault: true, StartIP: "192.168.9.10", ClientMax: 10, Gateway: "192.168.9.1",
		Netmask: "255.255.255.0",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ctx, group.ID, GroupRequest{
		Name: "truenas", IsDefault: true, StartIP: "192.168.9.10", ClientMax: 10, Gateway: "192.168.9.1",
		Netmask: "255.255.255.0", BootMode: "local",
	}); !errors.Is(err, ErrGroupBootModeImmutable) {
		t.Fatalf("switch err = %v", err)
	}
}

func TestExternalGroupRejectsLocalDataDisks(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	svc := GroupDiskService{Store: st}
	_, err := svc.Create(ctx, group.ID, GroupDiskRequest{MountTarget: "D:", ImageID: "img", ConfigID: "cfg"})
	if !errors.Is(err, ErrGroupExternalDataDisk) {
		t.Fatalf("err = %v", err)
	}
}

func TestTerminalsCannotMoveAcrossBootModes(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	local := newGroupService(st)
	localGroup, err := local.Create(ctx, validGroupRequest("local"))
	if err != nil {
		t.Fatal(err)
	}
	externalGroup := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-ext", "AABBCCDDEE01", "192.168.9.10", externalGroup.ID)

	svc := TerminalService{Store: st}
	_, err = svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: localGroup.ID})
	if !errors.Is(err, ErrGroupCrossBootMode) {
		t.Fatalf("move err = %v", err)
	}
}

func TestExternalGroupRejectsSuperTerminals(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	svc := TerminalService{Store: st, Storage: &fakeReclaimStorage{}}
	if _, err := svc.Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", GroupID: group.ID, IsSuper: true}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("create super err = %v", err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-ext", "AABBCCDDEE02", "192.168.9.10", group.ID)
	if _, err := svc.EnableSuper(ctx, terminal.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("enable super err = %v", err)
	}
	if _, err := svc.StopSuper(ctx, terminal.ID, SuperStopRequest{}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("stop super err = %v", err)
	}
}

func TestExternalTerminalStateStaysUnknownAndSweepersSkipIt(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	svc := TerminalService{Store: st, Storage: &fakeReclaimStorage{}, Now: func() time.Time {
		return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	}}
	terminal, err := svc.Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", GroupID: group.ID, State: domain.TerminalStateOffline})
	if err != nil {
		t.Fatal(err)
	}
	if terminal.State != domain.TerminalStateUnknown {
		t.Fatalf("external terminal state = %q, want unknown", terminal.State)
	}
	// 即便旧数据写着 online、心跳也很久以前，也不能被本地 sweeper 判离线。
	online := terminal
	online.State = domain.TerminalStateOnline
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	online.LastHeartbeatAt = &old
	if err := st.Terminals().Update(ctx, online); err != nil {
		t.Fatal(err)
	}
	if changed, err := svc.SweepOffline(ctx, time.Minute); err != nil || changed != 0 {
		t.Fatalf("sweep changed=%d err=%v", changed, err)
	}
	if changed, err := svc.ReconcileOnline(ctx, map[string]int{}); err != nil || changed != 0 {
		t.Fatalf("reconcile changed=%d err=%v", changed, err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != domain.TerminalStateOnline {
		t.Fatalf("external terminal was touched by local reconcile: %q", got.State)
	}
}

func TestDeleteExternalTerminalDoesNotTouchLocalStorage(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-ext", "AABBCCDDEE01", "192.168.9.10", group.ID)
	seedExternalBinding(t, st, terminal.ID, "10.0.0.5", "iqn.2026-01.com.example:win01", 0)
	agent := &fakeReclaimStorage{}
	svc := TerminalService{Store: st, Storage: agent}
	if err := svc.Delete(ctx, terminal.ID, true); err != nil {
		t.Fatal(err)
	}
	if len(agent.cleaned) != 0 {
		t.Fatalf("delete touched local storage: %v", agent.cleaned)
	}
	// 绑定随终端级联删除；TrueNAS 上的盘不受影响（本服务不向外部存储发任何操作）。
	if _, err := st.ExternalISCSIDisks().GetByTerminal(ctx, terminal.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("binding survived terminal deletion: %v", err)
	}
}

func TestNormalizeExternalTarget(t *testing.T) {
	valid := []struct {
		portal string
		iqn    string
		lun    int
		want   string
	}{
		{"10.0.0.5", "iqn.2026-01.com.example:windows01", 0, "10.0.0.5"},
		{"10.0.0.5:3260", "iqn.2026-01.com.example:windows01", 7, "10.0.0.5"},
		{"10.0.0.5:3261", "iqn.2026-01.com.example:windows01", 7, "10.0.0.5:3261"},
		{"truenas.local", "iqn.2026-01.local.truenas:disk-a", 255, "truenas.local"},
		{"TRUENAS.local:3260", "iqn.2026-01.com.example:win01", 1, "truenas.local"},
		{"TrueNAS.Local.:3261", "iqn.2026-01.com.example:win01", 1, "truenas.local:3261"},
	}
	for _, tc := range valid {
		got, err := NormalizeExternalTarget(tc.portal, tc.iqn, tc.lun)
		if err != nil {
			t.Fatalf("%s / %s: %v", tc.portal, tc.iqn, err)
		}
		if got.Portal != tc.want || got.LUN != tc.lun {
			t.Fatalf("%s => %#v", tc.portal, got)
		}
	}

	// TrueNAS 默认 target 常见形态：冒号后缀可省略，后缀里允许点和连字符。
	for _, iqn := range []string{
		"iqn.2005-10.org.freenas.ctl:truenas",
		"iqn.2005-10.org.freenas.ctl",
		"iqn.2005-10.org.freenas.ctl:target-01",
	} {
		if _, err := NormalizeExternalTarget("10.0.0.5", iqn, 0); err != nil {
			t.Fatalf("truenas iqn %q rejected: %v", iqn, err)
		}
	}

	invalidPortals := []string{"", "  ", "::1", "[::1]:3260", "1.2.3.4;reboot", "bad host", "$(curl x)", "host:0", "host:65536", "host:abc", "999.1.1.1"}
	for _, portal := range invalidPortals {
		if _, err := NormalizeExternalTarget(portal, "iqn.2026-01.com.example:win", 0); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("portal %q accepted: %v", portal, err)
		}
	}
	invalidIQNs := []string{"", "notiqn", "iqn.2026-13.com.example:win", "iqn.2026-01.com.example:win;reboot", "iqn.2026-01.com.example:win`id`", "iqn.2026-01.com.example:"}
	for _, iqn := range invalidIQNs {
		if _, err := NormalizeExternalTarget("10.0.0.5", iqn, 0); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("iqn %q accepted: %v", iqn, err)
		}
	}
	for _, lun := range []int{-1, 256} {
		if _, err := NormalizeExternalTarget("10.0.0.5", "iqn.2026-01.com.example:win", lun); !errors.Is(err, ErrExternalLUNInvalid) {
			t.Fatalf("lun %d accepted: %v", lun, err)
		}
	}
}

func TestExternalDiskServiceLifecycle(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	first := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	second := seedExternalTerminal(t, ctx, st, "term-2", "AABBCCDDEE02", "192.168.9.11", group.ID)
	svc := ExternalDiskService{Store: st, Now: func() time.Time {
		return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	}}

	view, err := svc.Get(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Configured || view.Portal != "" || view.LUN != 0 {
		t.Fatalf("unbound view = %#v", view)
	}
	if view.InitiatorIQN != iscsi.InitiatorIQN(first.MAC) {
		t.Fatalf("initiator = %q", view.InitiatorIQN)
	}

	saved, err := svc.Save(ctx, first.ID, ExternalDiskRequest{Portal: "10.0.0.5:3260", TargetIQN: "iqn.2026-01.com.example:win01", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(first.MAC)})
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Configured || saved.Portal != "10.0.0.5" || saved.LUN != 0 {
		t.Fatalf("saved = %#v", saved)
	}

	// 同一 Portal/Target/LUN 不能给第二台客户机。
	if _, err := svc.Save(ctx, second.ID, ExternalDiskRequest{Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win01", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(second.MAC)}); !errors.Is(err, ErrExternalDiskDuplicate) {
		t.Fatalf("duplicate err = %v", err)
	}
	// 同一台客户机改成新坐标可以覆盖旧绑定，旧坐标随后可以给别人。
	if _, err := svc.Save(ctx, first.ID, ExternalDiskRequest{Portal: "10.0.0.6", TargetIQN: "iqn.2026-01.com.example:win02", LUN: 1, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(first.MAC)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Save(ctx, second.ID, ExternalDiskRequest{Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win01", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(second.MAC)}); err != nil {
		t.Fatalf("old coordinate should be free: %v", err)
	}

	list, err := svc.List(ctx)
	if err != nil || list.Total != 2 {
		t.Fatalf("list = %#v, %v", list, err)
	}

	cleared, err := svc.Delete(ctx, second.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Configured {
		t.Fatalf("cleared view = %#v", cleared)
	}
	if _, err := svc.Delete(ctx, second.ID, true); err != nil {
		t.Fatalf("delete must be idempotent: %v", err)
	}
}

func TestExternalDiskServiceRejectsNonExternalGroup(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	group, err := newGroupService(st).Create(ctx, validGroupRequest("local"))
	if err != nil {
		t.Fatal(err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-local", "AABBCCDDEE03", "192.168.1.10", group.ID)
	svc := ExternalDiskService{Store: st}
	if _, err := svc.Get(ctx, terminal.ID); !errors.Is(err, ErrExternalGroupRequired) {
		t.Fatalf("get err = %v", err)
	}
	if _, err := svc.Save(ctx, terminal.ID, ExternalDiskRequest{Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(terminal.MAC)}); !errors.Is(err, ErrExternalGroupRequired) {
		t.Fatalf("save err = %v", err)
	}
}

// 已绑定外部系统盘的客户机改 MAC 会改变 Initiator IQN；旧机器可能仍在运行并持有同一块盘，
// 必须由管理员确认原机器已关机后才允许保存。
func TestExternalMACChangeRequiresOfflineConfirmation(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	seedExternalBinding(t, st, terminal.ID, "10.0.0.5", "iqn.2026-01.com.example:win", 0)
	svc := TerminalService{Store: st, Storage: &fakeReclaimStorage{}}

	req := TerminalRequest{MAC: "AABBCCDDEE09", IP: terminal.IP, GroupID: group.ID, State: domain.TerminalStateUnknown}
	if _, err := svc.Update(ctx, terminal.ID, req); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("MAC change without confirmation err = %v", err)
	}
	req.ConfirmOffline = true
	updated, err := svc.Update(ctx, terminal.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MAC != "AABBCCDDEE09" {
		t.Fatalf("mac = %q", updated.MAC)
	}
}

// 删除带绑定的外部客户机会释放唯一坐标；未确认关机时拒绝，确认后同一坐标才能安全地给另一台机器。
func TestDeletingBoundExternalTerminalRequiresConfirmationThenFreesCoordinates(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	first := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	second := seedExternalTerminal(t, ctx, st, "term-2", "AABBCCDDEE02", "192.168.9.11", group.ID)
	seedExternalBinding(t, st, first.ID, "10.0.0.5", "iqn.2026-01.com.example:win", 0)
	terminals := TerminalService{Store: st, Storage: &fakeReclaimStorage{}}

	if err := terminals.Delete(ctx, first.ID, false); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("delete without confirmation err = %v", err)
	}
	if _, err := st.Terminals().Get(ctx, first.ID); err != nil {
		t.Fatalf("unconfirmed delete removed the terminal: %v", err)
	}
	if err := terminals.Delete(ctx, first.ID, true); err != nil {
		t.Fatal(err)
	}
	disks := ExternalDiskService{Store: st}
	if _, err := disks.Save(ctx, second.ID, ExternalDiskRequest{
		Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(second.MAC),
	}); err != nil {
		t.Fatalf("coordinates were not released after delete: %v", err)
	}
}

// 导入不提供外部盘绑定列，但也不能借导入绕过外部分组的超管机与状态限制。
func TestExternalTerminalImportRejectsSuperAndIgnoresState(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	svc := TerminalService{Store: st}

	superRows := [][]string{
		terminalImportHeader,
		{"00:11:22:33:44:01", "192.168.9.10", "外置机", group.ID, "true", "online"},
	}
	data, err := xlsx.Write(superRows)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.Import(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) == 0 || !strings.Contains(result.Errors[0].Error, "超管机") {
		t.Fatalf("super row accepted: %#v", result)
	}

	rows := [][]string{
		terminalImportHeader,
		{"00:11:22:33:44:02", "", "外置机", group.ID, "false", "online"},
	}
	data, err = xlsx.Write(rows)
	if err != nil {
		t.Fatal(err)
	}
	if result, err = svc.Import(ctx, data); err != nil || result.Created != 1 {
		t.Fatalf("result = %#v, err = %v", result, err)
	}
	terminal, err := st.Terminals().GetByMAC(ctx, "001122334402")
	if err != nil {
		t.Fatal(err)
	}
	if terminal.State != domain.TerminalStateUnknown {
		t.Fatalf("imported external state = %q, want unknown", terminal.State)
	}
}

func TestExternalDiskDuplicateIsRejectedUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	var terminals []domain.Terminal
	for i, mac := range []string{"AABBCCDDEE01", "AABBCCDDEE02"} {
		terminals = append(terminals, seedExternalTerminal(t, ctx, st, "term-"+string(rune('1'+i)), mac, "192.168.9.1"+string(rune('0'+i)), group.ID))
	}
	svc := ExternalDiskService{Store: st}
	var success, duplicate int32
	var wg sync.WaitGroup
	for _, terminal := range terminals {
		wg.Add(1)
		go func(terminal domain.Terminal) {
			defer wg.Done()
			_, err := svc.Save(ctx, terminal.ID, ExternalDiskRequest{Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:shared", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(terminal.MAC)})
			switch {
			case err == nil:
				atomic.AddInt32(&success, 1)
			case errors.Is(err, ErrExternalDiskDuplicate):
				atomic.AddInt32(&duplicate, 1)
			default:
				t.Errorf("unexpected save error: %v", err)
			}
		}(terminal)
	}
	wg.Wait()
	if success != 1 || duplicate != 1 {
		t.Fatalf("success=%d duplicate=%d", success, duplicate)
	}
}

// 保存和清除绑定都必须由管理员确认客户机已关机，后端不能只依赖界面复选框。
func TestExternalDiskRequiresConfirmOffline(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	svc := ExternalDiskService{Store: st}

	if _, err := svc.Save(ctx, terminal.ID, ExternalDiskRequest{Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("save without confirmation err = %v", err)
	}
	if _, err := svc.Save(ctx, terminal.ID, ExternalDiskRequest{Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(terminal.MAC)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Delete(ctx, terminal.ID, false); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("delete without confirmation err = %v", err)
	}
	if _, err := svc.Delete(ctx, terminal.ID, true); err != nil {
		t.Fatal(err)
	}
}

// Portal 主机名大小写不敏感，末尾根点等价；规范化后同一目标不能被登记成两条绑定。
func TestExternalPortalHostIsNormalizedBeforeUniqueness(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	first := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	second := seedExternalTerminal(t, ctx, st, "term-2", "AABBCCDDEE02", "192.168.9.11", group.ID)
	svc := ExternalDiskService{Store: st}

	if _, err := svc.Save(ctx, first.ID, ExternalDiskRequest{Portal: "TrueNAS.Local.", TargetIQN: "iqn.2026-01.com.example:win", LUN: 3, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(first.MAC)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Save(ctx, second.ID, ExternalDiskRequest{Portal: "truenas.local", TargetIQN: "iqn.2026-01.com.example:win", LUN: 3, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(second.MAC)}); !errors.Is(err, ErrExternalDiskDuplicate) {
		t.Fatalf("case variant accepted as a different target: %v", err)
	}
}

// 心跳查询分组失败时不能把外部客户机写成在线：那会把本机观测不到的状态伪装成事实。
func TestExternalHeartbeatGroupLookupFailureDoesNotMarkOnline(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	queryErr := errors.New("groups unavailable")
	svc := TerminalService{Store: failingGroupsStore{Store: st, err: queryErr}}

	if _, err := svc.Heartbeat(ctx, terminal.MAC); !errors.Is(err, queryErr) {
		t.Fatalf("heartbeat err = %v", err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != domain.TerminalStateUnknown {
		t.Fatalf("heartbeat changed state to %q despite a group lookup failure", got.State)
	}
}

// failingGroupsStore 只让分组查询失败，其余仓储仍走真实库。
type failingGroupsStore struct {
	store.Store
	err error
}

func (s failingGroupsStore) Groups() store.GroupRepo { return failingGroupRepo{err: s.err} }

type failingGroupRepo struct{ err error }

func (r failingGroupRepo) Create(context.Context, domain.Group) error { return r.err }
func (r failingGroupRepo) Get(context.Context, string) (domain.Group, error) {
	return domain.Group{}, r.err
}
func (r failingGroupRepo) List(context.Context) ([]domain.Group, error) { return nil, r.err }
func (r failingGroupRepo) Update(context.Context, domain.Group) error   { return r.err }
func (r failingGroupRepo) Delete(context.Context, string) error         { return r.err }

// lockHook 在事务取得客户机锁后暂停，用来构造两个并发请求的受控交错。
type lockHook struct {
	locked  chan struct{}
	release chan struct{}
	once    sync.Once
}

func newLockHook() *lockHook {
	return &lockHook{locked: make(chan struct{}), release: make(chan struct{})}
}

func (h *lockHook) afterLock() {
	h.once.Do(func() { close(h.locked) })
	<-h.release
}

// hookedStore 只替换 Tx：把钩子挂到事务内 Store 的 LockTerminal 之后。
type hookedStore struct {
	store.Store
	hook *lockHook
}

func (s hookedStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(tx store.Store) error {
		return fn(hookedTxStore{Store: tx, hook: s.hook})
	})
}

type hookedTxStore struct {
	store.Store
	hook *lockHook
}

func (s hookedTxStore) LockTerminal(ctx context.Context, terminalID string) error {
	if err := s.Store.LockTerminal(ctx, terminalID); err != nil {
		return err
	}
	s.hook.afterLock()
	return nil
}

func (s hookedTxStore) LockGroup(ctx context.Context, groupID string) error {
	if err := s.Store.LockGroup(ctx, groupID); err != nil {
		return err
	}
	s.hook.afterLock()
	return nil
}

// 绑定写入先拿到客户机锁时，未确认关机的删除必须等它提交，然后看到绑定并拒绝；
// 不能出现“检查时未绑定、删除后才建绑定”的窗口。
func TestBindingWriteSerializesWithUnconfirmedDelete(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	hook := newLockHook()
	hooked := hookedStore{Store: st, hook: hook}

	saveDone := make(chan error, 1)
	go func() {
		_, err := (ExternalDiskService{Store: hooked}).Save(ctx, terminal.ID, ExternalDiskRequest{
			Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(terminal.MAC),
		})
		saveDone <- err
	}()
	<-hook.locked // 绑定写入已锁住客户机，尚未提交

	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- (TerminalService{Store: hooked, Storage: &fakeReclaimStorage{}}).Delete(ctx, terminal.ID, false)
	}()
	time.Sleep(50 * time.Millisecond) // 让删除请求排队等待同一把锁
	close(hook.release)

	if err := <-saveDone; err != nil {
		t.Fatalf("binding save failed: %v", err)
	}
	if err := <-deleteDone; !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("unconfirmed delete err = %v, want invalid", err)
	}
	if _, err := st.Terminals().Get(ctx, terminal.ID); err != nil {
		t.Fatalf("terminal deleted despite the binding: %v", err)
	}
	if _, err := st.ExternalISCSIDisks().GetByTerminal(ctx, terminal.ID); err != nil {
		t.Fatalf("binding lost: %v", err)
	}
}

// 同样的窗口下，未确认关机的改 MAC 也必须看到先提交的绑定并拒绝。
func TestBindingWriteSerializesWithUnconfirmedMACChange(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	hook := newLockHook()
	hooked := hookedStore{Store: st, hook: hook}

	saveDone := make(chan error, 1)
	go func() {
		_, err := (ExternalDiskService{Store: hooked}).Save(ctx, terminal.ID, ExternalDiskRequest{
			Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(terminal.MAC),
		})
		saveDone <- err
	}()
	<-hook.locked

	updateDone := make(chan error, 1)
	go func() {
		_, err := (TerminalService{Store: hooked}).Update(ctx, terminal.ID, TerminalRequest{
			MAC: "AABBCCDDEE09", IP: terminal.IP, GroupID: group.ID, State: domain.TerminalStateUnknown,
		})
		updateDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(hook.release)

	if err := <-saveDone; err != nil {
		t.Fatalf("binding save failed: %v", err)
	}
	if err := <-updateDone; !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("unconfirmed MAC change err = %v, want invalid", err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.MAC != terminal.MAC {
		t.Fatalf("mac changed despite the binding: %q", got.MAC)
	}
}

// staleTerminalStore 让 Update/Save 的锁外预读看到过期快照，模拟另一实例刚改过 MAC。
type staleTerminalStore struct {
	store.Store
	stale domain.Terminal
}

func (s staleTerminalStore) Terminals() store.TerminalRepo {
	return staleTerminalRepo{TerminalRepo: s.Store.Terminals(), stale: s.stale}
}

type staleTerminalRepo struct {
	store.TerminalRepo
	stale domain.Terminal
}

func (r staleTerminalRepo) Get(context.Context, string) (domain.Terminal, error) {
	return r.stale, nil
}

// 锁外看到 MAC A、锁内已是 B 且有绑定时，不能用旧快照把 B 覆盖回 A。
func TestStaleMACUpdateCannotOverwriteALockedBindingChange(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	stale := terminal
	// 另一实例把未绑定客户机改成 B，然后绑定系统盘。
	moved := terminal
	moved.MAC = "AABBCCDDEE02"
	if err := st.Terminals().Update(ctx, moved); err != nil {
		t.Fatal(err)
	}
	seedExternalBinding(t, st, terminal.ID, "10.0.0.5", "iqn.2026-01.com.example:win", 0)

	svc := TerminalService{Store: staleTerminalStore{Store: st, stale: stale}}
	_, err := svc.Update(ctx, terminal.ID, TerminalRequest{
		MAC: stale.MAC, IP: stale.IP, GroupID: group.ID, State: domain.TerminalStateUnknown,
	})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("stale MAC update err = %v, want conflict", err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil || got.MAC != "AABBCCDDEE02" {
		t.Fatalf("MAC overwritten from a stale snapshot: %#v, %v", got, err)
	}
}

// 绑定保存的锁外快照是旧 MAC 时，锁内重读能发现身份已变并拒绝，不能返回旧 IQN。
func TestBindingSaveRejectsAStaleMACSnapshot(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	stale := terminal
	moved := terminal
	moved.MAC = "AABBCCDDEE02"
	if err := st.Terminals().Update(ctx, moved); err != nil {
		t.Fatal(err)
	}

	svc := ExternalDiskService{Store: staleTerminalStore{Store: st, stale: stale}}
	_, err := svc.Save(ctx, terminal.ID, ExternalDiskRequest{
		Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true, ExpectedInitiatorIQN: iscsi.InitiatorIQN(stale.MAC),
	})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("stale binding save err = %v, want conflict", err)
	}
	if _, err := st.ExternalISCSIDisks().GetByTerminal(ctx, terminal.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("binding written from a stale snapshot: %v", err)
	}
}

// 外部客户机状态不可观测；改 IP 等同于可能中断运行中的 iSCSI，必须确认关机。
func TestExternalAddressChangeRequiresOfflineConfirmation(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	svc := TerminalService{Store: st, Storage: &fakeReclaimStorage{}}

	req := TerminalRequest{MAC: terminal.MAC, IP: "192.168.9.12", GroupID: group.ID, State: domain.TerminalStateUnknown}
	if _, err := svc.Update(ctx, terminal.ID, req); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("address change without confirmation err = %v", err)
	}
	req.ConfirmOffline = true
	updated, err := svc.Update(ctx, terminal.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if updated.IP != "192.168.9.12" {
		t.Fatalf("ip = %q", updated.IP)
	}
}

// 把客户机移入/移出外部分组会重新分配地址，必须先确认关机。
func TestMovingExternalTerminalsRequiresOfflineConfirmation(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	source := seedExternalGroup(t, ctx, st)
	target := domain.Group{
		ID: "grp-ext-2", Name: "truenas-2", StartIP: "192.168.10.10", ClientMax: 10,
		Gateway: "192.168.10.1", Netmask: "255.255.255.0", BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", source.ID)
	svc := TerminalService{Store: st, Storage: &fakeReclaimStorage{}}

	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("move without confirmation err = %v", err)
	}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID, ConfirmOffline: true}); err != nil {
		t.Fatal(err)
	}
}

// 外部分组改网络会重编客户机地址；没有确认关机时必须拒绝。
func TestExternalGroupRenumberRequiresOfflineConfirmation(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	svc := newGroupService(st)

	req := GroupRequest{
		Name: group.Name, StartIP: "192.168.20.10", ClientMax: group.ClientMax,
		Gateway: "192.168.20.1", Netmask: group.Netmask, DNS1: group.DNS1,
	}
	if _, err := svc.Update(ctx, group.ID, req); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("renumber without confirmation err = %v", err)
	}
	req.ConfirmOffline = true
	if _, err := svc.Update(ctx, group.ID, req); err != nil {
		t.Fatal(err)
	}
}

// 管理员页面看到 MAC A 并据此配置 ACL；请求发出前另一实例已改成 B。
// 请求携带页面身份 A，保存必须在锁内识别出不一致并拒绝。
func TestBindingSaveRejectsAPageIdentityChangedBeforeRequest(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE02", "192.168.9.10", group.ID)
	svc := ExternalDiskService{Store: st}

	_, err := svc.Save(ctx, terminal.ID, ExternalDiskRequest{
		Portal: "10.0.0.5", TargetIQN: "iqn.2026-01.com.example:win", LUN: 0, ConfirmOffline: true,
		ExpectedInitiatorIQN: iscsi.InitiatorIQN("AABBCCDDEE01"),
	})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("page identity mismatch err = %v, want conflict", err)
	}
	if _, err := st.ExternalISCSIDisks().GetByTerminal(ctx, terminal.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("binding saved despite identity mismatch: %v", err)
	}
}

// staleListStore 让批量操作的事务外预读看到旧 MAC 列表，事务内仍走真实库。
type staleListStore struct {
	store.Store
	items []domain.Terminal
}

func (s staleListStore) Terminals() store.TerminalRepo {
	return staleListRepo{TerminalRepo: s.Store.Terminals(), items: s.items}
}

type staleListRepo struct {
	store.TerminalRepo
	items []domain.Terminal
}

func (r staleListRepo) List(context.Context) ([]domain.Terminal, error) {
	return r.items, nil
}

// 原分组批量移动：事务外快照是旧 MAC A，锁内实际已是 B 且绑定系统盘；定向更新不能把 MAC 写回 A。
func TestStaleSameGroupMoveCannotOverwriteMAC(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE02", "192.168.9.10", group.ID)
	seedExternalBinding(t, st, terminal.ID, "10.0.0.5", "iqn.2026-01.com.example:win", 0)
	stale := terminal
	stale.MAC = "AABBCCDDEE01"

	svc := TerminalService{Store: staleListStore{Store: st, items: []domain.Terminal{stale}}, Storage: &fakeReclaimStorage{}}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: group.ID, ConfirmOffline: true}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil || got.MAC != terminal.MAC {
		t.Fatalf("same-group move overwrote MAC from a stale snapshot: %#v, %v", got, err)
	}
}

// 跨分组批量移动：锁内定向写 group/ip，旧快照里的 MAC 不能覆盖当前 MAC。
func TestStaleCrossGroupMoveCannotOverwriteMAC(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	source := seedExternalGroup(t, ctx, st)
	target := domain.Group{
		ID: "grp-ext-2", Name: "truenas-2", StartIP: "192.168.30.10", ClientMax: 10,
		Gateway: "192.168.30.1", Netmask: "255.255.255.0", BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE02", "192.168.9.10", source.ID)
	seedExternalBinding(t, st, terminal.ID, "10.0.0.5", "iqn.2026-01.com.example:win", 0)
	stale := terminal
	stale.MAC = "AABBCCDDEE01"

	svc := TerminalService{Store: staleListStore{Store: st, items: []domain.Terminal{stale}}, Storage: &fakeReclaimStorage{}}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID, ConfirmOffline: true}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil || got.MAC != terminal.MAC || got.GroupID != target.ID {
		t.Fatalf("cross-group move = %#v, %v", got, err)
	}
}

// 分组重编址：旧快照 MAC 不能覆盖锁内当前 MAC，只更新地址。
func TestStaleGroupRenumberCannotOverwriteMAC(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE02", "192.168.9.10", group.ID)
	stale := terminal
	stale.MAC = "AABBCCDDEE01"

	svc := newGroupService(staleListStore{Store: st, items: []domain.Terminal{stale}})
	if _, err := svc.Update(ctx, group.ID, GroupRequest{
		Name: group.Name, StartIP: "192.168.30.10", ClientMax: group.ClientMax,
		Gateway: "192.168.30.1", Netmask: group.Netmask, DNS1: group.DNS1, ConfirmOffline: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil || got.MAC != terminal.MAC {
		t.Fatalf("renumber overwrote MAC from a stale snapshot: %#v, %v", got, err)
	}
	if got.IP != "192.168.30.10" {
		t.Fatalf("renumbered ip = %q", got.IP)
	}
}

// 在线客户机移动必须在校验阶段被拒绝，不能先清理它的克隆盘。
func TestMoveRejectsOnlineClientBeforeCleaningStorage(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	groups := newGroupService(st)
	source, err := groups.Create(ctx, GroupRequest{
		Name: "source", StartIP: "192.168.1.10", ClientMax: 10, Gateway: "192.168.1.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := groups.Create(ctx, GroupRequest{
		Name: "target", StartIP: "192.168.2.10", ClientMax: 10, Gateway: "192.168.2.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	terminal := domain.Terminal{ID: "term-1", MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: source.ID, State: domain.TerminalStateOnline}
	if err := st.Terminals().Create(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	agent := &fakeMoveStorage{}
	svc := TerminalService{Store: st, Storage: agent}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID}); err == nil {
		t.Fatal("online move was accepted")
	}
	if len(agent.cleaned) != 0 {
		t.Fatalf("rejected online move cleaned storage: %v", agent.cleaned)
	}
}

// 目标分组已满时移动必须被拒绝，不能先清理源客户机的存储。
func TestMoveRejectsFullTargetBeforeCleaningStorage(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	groups := newGroupService(st)
	source, err := groups.Create(ctx, GroupRequest{
		Name: "source", StartIP: "192.168.1.10", ClientMax: 10, Gateway: "192.168.1.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := groups.Create(ctx, GroupRequest{
		Name: "target", StartIP: "192.168.2.10", ClientMax: 1, Gateway: "192.168.2.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	occupied := domain.Terminal{ID: "term-target", MAC: "AABBCCDDEE02", IP: "192.168.2.10", GroupID: target.ID, State: domain.TerminalStateOffline}
	moving := domain.Terminal{ID: "term-1", MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: source.ID, State: domain.TerminalStateOffline}
	for _, terminal := range []domain.Terminal{occupied, moving} {
		if err := st.Terminals().Create(ctx, terminal); err != nil {
			t.Fatal(err)
		}
	}
	agent := &fakeMoveStorage{}
	svc := TerminalService{Store: st, Storage: agent}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{moving.ID}, GroupID: target.ID}); err == nil {
		t.Fatal("full target move was accepted")
	}
	if len(agent.cleaned) != 0 {
		t.Fatalf("rejected full-target move cleaned storage: %v", agent.cleaned)
	}
}

// 范围修改先拿到分组锁时，移入 B 组的请求必须等它提交，然后在新区间内分配地址。
func TestRangeUpdateSerializesWithMoveIntoGroup(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	source := seedExternalGroup(t, ctx, st)
	target := domain.Group{
		ID: "grp-ext-b", Name: "truenas-b", StartIP: "192.168.30.10", ClientMax: 20,
		Gateway: "192.168.30.1", Netmask: "255.255.255.0", BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", source.ID)

	hook := newLockHook()
	groupSvc := newGroupService(hookedStore{Store: st, hook: hook})
	updateDone := make(chan error, 1)
	go func() {
		_, err := groupSvc.Update(ctx, target.ID, GroupRequest{
			Name: target.Name, StartIP: "192.168.40.10", ClientMax: target.ClientMax,
			Gateway: "192.168.40.1", Netmask: target.Netmask, ConfirmOffline: true,
		})
		updateDone <- err
	}()
	<-hook.locked

	moveDone := make(chan error, 1)
	go func() {
		_, err := (TerminalService{Store: st, Storage: &fakeReclaimStorage{}}).Move(ctx,
			MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID, ConfirmOffline: true})
		moveDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(hook.release)

	if err := <-updateDone; err != nil {
		t.Fatalf("range update failed: %v", err)
	}
	if err := <-moveDone; err != nil {
		t.Fatalf("move failed: %v", err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil || got.GroupID != target.ID {
		t.Fatalf("terminal = %#v, %v", got, err)
	}
	if ip := netip.MustParseAddr(got.IP); !netip.MustParsePrefix("192.168.40.0/24").Contains(ip) {
		t.Fatalf("moved terminal ip %s is outside the committed range", got.IP)
	}
}

// 移入先提交时，随后的范围修改要按锁内成员重新编址，把新成员也挪进新区间。
func TestRangeUpdateRenumbersAMemberMovedInFirst(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	source := seedExternalGroup(t, ctx, st)
	target := domain.Group{
		ID: "grp-ext-b", Name: "truenas-b", StartIP: "192.168.30.10", ClientMax: 20,
		Gateway: "192.168.30.1", Netmask: "255.255.255.0", BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", source.ID)

	if _, err := (TerminalService{Store: st, Storage: &fakeReclaimStorage{}}).Move(ctx,
		MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID, ConfirmOffline: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := newGroupService(st).Update(ctx, target.ID, GroupRequest{
		Name: target.Name, StartIP: "192.168.40.10", ClientMax: target.ClientMax,
		Gateway: "192.168.40.1", Netmask: target.Netmask, ConfirmOffline: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil || got.GroupID != target.ID {
		t.Fatalf("terminal = %#v, %v", got, err)
	}
	if ip := netip.MustParseAddr(got.IP); !netip.MustParsePrefix("192.168.40.0/24").Contains(ip) {
		t.Fatalf("renumbered member ip %s is outside the new range", got.IP)
	}
}

// 范围修改先持锁时，并发注册必须等它提交并落在新区间内。
func TestRangeUpdateSerializesWithRegistration(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)

	hook := newLockHook()
	groupSvc := newGroupService(hookedStore{Store: st, hook: hook})
	updateDone := make(chan error, 1)
	go func() {
		_, err := groupSvc.Update(ctx, group.ID, GroupRequest{
			Name: group.Name, StartIP: "192.168.40.10", ClientMax: group.ClientMax,
			Gateway: "192.168.40.1", Netmask: group.Netmask, ConfirmOffline: true,
		})
		updateDone <- err
	}()
	<-hook.locked

	createDone := make(chan domain.Terminal, 1)
	createErr := make(chan error, 1)
	go func() {
		created, err := (TerminalService{Store: st}).Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", GroupID: group.ID})
		createDone <- created
		createErr <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(hook.release)

	if err := <-updateDone; err != nil {
		t.Fatalf("range update failed: %v", err)
	}
	created := <-createDone
	if err := <-createErr; err != nil {
		t.Fatalf("registration failed: %v", err)
	}
	ip := netip.MustParseAddr(created.IP)
	if !netip.MustParsePrefix("192.168.40.0/24").Contains(ip) {
		t.Fatalf("registered terminal ip %s is outside the committed range", created.IP)
	}
}

// 客户机在初始快照之后才出现时，移动不能拿空的路由快照去清理存储。
func TestMoveRejectsTerminalMissingFromRoutingSnapshot(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	groups := newGroupService(st)
	source, err := groups.Create(ctx, GroupRequest{
		Name: "source", StartIP: "192.168.1.10", ClientMax: 10, Gateway: "192.168.1.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := groups.Create(ctx, GroupRequest{
		Name: "target", StartIP: "192.168.2.10", ClientMax: 10, Gateway: "192.168.2.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	terminal := domain.Terminal{ID: "term-1", MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: source.ID, State: domain.TerminalStateOffline}
	if err := st.Terminals().Create(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	agent := &fakeMoveStorage{}
	// 初始列表看不到这台客户机（模拟另一实例在列表读取后才创建它）。
	svc := TerminalService{Store: staleListStore{Store: st, items: nil}, Storage: agent}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{terminal.ID}, GroupID: target.ID}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("missing routing snapshot err = %v, want conflict", err)
	}
	if len(agent.cleaned) != 0 {
		t.Fatalf("missing routing snapshot cleaned storage: %v", agent.cleaned)
	}
}

// 客户机的存储落点在快照之后变化时，移动必须拒绝而不是用旧节点清理。
func TestMoveRejectsChangedPlacementSnapshot(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	groups := newGroupService(st)
	source, err := groups.Create(ctx, GroupRequest{
		Name: "source", StartIP: "192.168.1.10", ClientMax: 10, Gateway: "192.168.1.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := groups.Create(ctx, GroupRequest{
		Name: "target", StartIP: "192.168.2.10", ClientMax: 10, Gateway: "192.168.2.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	stale := domain.Terminal{ID: "term-1", MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: source.ID, State: domain.TerminalStateOffline}
	if err := st.Terminals().Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	moved := stale
	node := "node-x"
	moved.StorageServerID = &node
	if err := st.Terminals().Update(ctx, moved); err != nil {
		t.Fatal(err)
	}
	agent := &fakeMoveStorage{}
	svc := TerminalService{Store: staleListStore{Store: st, items: []domain.Terminal{stale}}, Storage: agent}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{stale.ID}, GroupID: target.ID}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("changed placement err = %v, want conflict", err)
	}
	if len(agent.cleaned) != 0 {
		t.Fatalf("changed placement cleaned storage: %v", agent.cleaned)
	}
}

// staleGroupStore 让单台编辑的锁外预读看到旧的分组范围，事务内仍读真实库。
type staleGroupStore struct {
	store.Store
	stale domain.Group
}

func (s staleGroupStore) Groups() store.GroupRepo {
	return staleGroupRepo{GroupRepo: s.Store.Groups(), stale: s.stale}
}

type staleGroupRepo struct {
	store.GroupRepo
	stale domain.Group
}

func (r staleGroupRepo) Get(ctx context.Context, id string) (domain.Group, error) {
	if id == r.stale.ID {
		return r.stale, nil
	}
	return r.GroupRepo.Get(ctx, id)
}

// 管理员只改名称时，另一实例刚完成重编址；锁内必须保留新地址，不能把旧 IP 写回去。
func TestTerminalEditCannotRestoreARenumberedIP(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedExternalGroup(t, ctx, st)
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", group.ID)
	stale := terminal

	// 另一实例把范围与地址一起改到 .20 段。
	if _, err := newGroupService(st).Update(ctx, group.ID, GroupRequest{
		Name: group.Name, StartIP: "192.168.20.10", ClientMax: group.ClientMax,
		Gateway: "192.168.20.1", Netmask: group.Netmask, ConfirmOffline: true,
	}); err != nil {
		t.Fatal(err)
	}
	renumbered, err := st.Terminals().Get(ctx, terminal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if renumbered.IP == stale.IP {
		t.Fatal("test setup did not renumber the terminal")
	}

	svc := TerminalService{Store: staleTerminalStore{Store: st, stale: stale}}
	updated, err := svc.Update(ctx, terminal.ID, TerminalRequest{
		Name: "renamed", MAC: stale.MAC, IP: stale.IP, GroupID: stale.GroupID, State: domain.TerminalStateUnknown,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "renamed" || updated.IP != renumbered.IP {
		t.Fatalf("edit restored a stale IP: %#v, want ip %s", updated, renumbered.IP)
	}
}

// 换组时目标范围已在服务端变化：锁内必须按新范围分配，而不是沿用旧快照算出的地址。
func TestTerminalGroupChangeUsesTheLockedTargetRange(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	source := seedExternalGroup(t, ctx, st)
	target := domain.Group{
		ID: "grp-ext-b", Name: "truenas-b", StartIP: "192.168.30.10", ClientMax: 10,
		Gateway: "192.168.30.1", Netmask: "255.255.255.0", BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	terminal := seedExternalTerminal(t, ctx, st, "term-1", "AABBCCDDEE01", "192.168.9.10", source.ID)
	staleTarget := target

	// 另一实例先把 B 组范围改到 .40 段。
	target.StartIP, target.Gateway = "192.168.40.10", "192.168.40.1"
	if err := st.Groups().Update(ctx, target); err != nil {
		t.Fatal(err)
	}

	svc := TerminalService{Store: staleGroupStore{Store: st, stale: staleTarget}, Storage: &fakeReclaimStorage{}}
	updated, err := svc.Update(ctx, terminal.ID, TerminalRequest{
		MAC: terminal.MAC, IP: "", GroupID: target.ID, State: domain.TerminalStateUnknown, ConfirmOffline: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ip := netip.MustParseAddr(updated.IP)
	if !netip.MustParsePrefix("192.168.40.0/24").Contains(ip) {
		t.Fatalf("group change used the stale range: %s", updated.IP)
	}
}

// cleanupSpyStorage 记录身份层删除与超管切换，用于断言被拒请求没有清理副作用。
type cleanupSpyStorage struct {
	storage.StorageAgent
	identityDeletes []string
	superStops      int
	sessions        []string
	superStopErr    error
}

func (s *cleanupSpyStorage) DeleteIdentityLayer(_ context.Context, mac string) error {
	s.identityDeletes = append(s.identityDeletes, mac)
	return nil
}
func (s *cleanupSpyStorage) ActiveClientMACs(context.Context) ([]string, error) {
	return s.sessions, nil
}
func (s *cleanupSpyStorage) SuperStop(context.Context, storage.SuperStopReq) (storage.SuperStopResult, error) {
	s.superStops++
	return storage.SuperStopResult{}, s.superStopErr
}

// 改 MAC 同时填了已占用地址：请求在校验阶段拒绝，旧身份层不能被删除。
func TestRejectedEditDoesNotCleanIdentityLayer(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 5)
	target := domain.Terminal{ID: "term-2", MAC: "AABBCCDDEE02", IP: "192.168.1.11", GroupID: group.ID, State: domain.TerminalStateOffline}
	if err := st.Terminals().Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	spy := &cleanupSpyStorage{StorageAgent: &fakeMoveStorage{}}
	svc := TerminalService{Store: st, Storage: spy}
	created, err := svc.Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.TerminalIdentities().Create(ctx, domain.TerminalIdentity{ID: created.ID, TerminalID: created.ID, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	spy.identityDeletes = nil

	if _, err := svc.Update(ctx, created.ID, TerminalRequest{
		MAC: "AABBCCDDEE09", IP: "192.168.1.11", GroupID: group.ID, State: domain.TerminalStateOffline,
	}); !errors.Is(err, ErrTerminalIPExists) {
		t.Fatalf("edit err = %v, want duplicate ip", err)
	}
	if len(spy.identityDeletes) != 0 {
		t.Fatalf("rejected edit deleted identity layers: %v", spy.identityDeletes)
	}
}

// 容量不足导致编辑失败时，也不能先丢弃超管盘。
func TestRejectedSuperEditDoesNotStopSuperDisk(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 1)
	spy := &cleanupSpyStorage{StorageAgent: &fakeMoveStorage{}}
	svc := TerminalService{Store: st, Storage: spy}
	created, err := svc.Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID})
	if err != nil {
		t.Fatal(err)
	}
	// 直接写第二台，绕过创建时的容量校验，制造"再改这台就超员"的状态。
	other := domain.Terminal{ID: "term-2", MAC: "AABBCCDDEE02", IP: "192.168.1.11", GroupID: group.ID, State: domain.TerminalStateOffline}
	if err := st.Terminals().Create(ctx, other); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Update(ctx, created.ID, TerminalRequest{
		MAC: created.MAC, IP: created.IP, GroupID: group.ID, IsSuper: true, State: domain.TerminalStateOffline,
	}); !errors.Is(err, ErrTerminalGroupFull) {
		t.Fatalf("edit err = %v, want group full", err)
	}
	if spy.superStops != 0 {
		t.Fatalf("rejected edit stopped super disks: %d", spy.superStops)
	}
}

// 两台客户机里后一台路由快照失效时，前一台也不能被清理。
func TestMoveValidatesAllRoutingSnapshotsBeforeCleaning(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	seedGroupTriple(t, ctx, st, "img-1", "cfg-1", "red-1")
	groups := newGroupService(st)
	source, err := groups.Create(ctx, GroupRequest{
		Name: "source", StartIP: "192.168.1.10", ClientMax: 10, Gateway: "192.168.1.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := groups.Create(ctx, GroupRequest{
		Name: "target", StartIP: "192.168.2.10", ClientMax: 10, Gateway: "192.168.2.1", Netmask: "255.255.255.0",
		SystemImageID: "img-1", SystemConfigID: "cfg-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	first := domain.Terminal{ID: "term-1", MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: source.ID, State: domain.TerminalStateOffline}
	second := domain.Terminal{ID: "term-2", MAC: "AABBCCDDEE02", IP: "192.168.1.11", GroupID: source.ID, State: domain.TerminalStateOffline}
	for _, terminal := range []domain.Terminal{first, second} {
		if err := st.Terminals().Create(ctx, terminal); err != nil {
			t.Fatal(err)
		}
	}
	agent := &fakeMoveStorage{}
	// 快照里只有第一台，第二台缺失：校验必须在任何清理之前发现。
	svc := TerminalService{Store: staleListStore{Store: st, items: []domain.Terminal{first}}, Storage: agent}
	if _, err := svc.Move(ctx, MoveTerminalsRequest{TerminalIDs: []string{first.ID, second.ID}, GroupID: target.ID}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("move err = %v, want conflict", err)
	}
	if len(agent.cleaned) != 0 {
		t.Fatalf("partially cleaned before validating all snapshots: %v", agent.cleaned)
	}
}

// sessionAppearingStore 在事务锁住客户机后让会话出现，模拟"采样之后客户机启动"。
type sessionAppearingStore struct {
	store.Store
	agent *cleanupSpyStorage
	mac   string
}

func (s sessionAppearingStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(tx store.Store) error {
		return fn(sessionAppearingTx{Store: tx, agent: s.agent, mac: s.mac})
	})
}

type sessionAppearingTx struct {
	store.Store
	agent *cleanupSpyStorage
	mac   string
}

func (t sessionAppearingTx) LockTerminal(ctx context.Context, terminalID string) error {
	if err := t.Store.LockTerminal(ctx, terminalID); err != nil {
		return err
	}
	t.agent.sessions = []string{t.mac}
	return nil
}

// 采样之后客户机连上 iSCSI：清理前必须在生命周期锁内重新查询会话并拒绝，不能丢弃超管盘。
func TestSuperCleanupRechecksLiveSessionUnderLifecycleLock(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 5)
	spy := &cleanupSpyStorage{StorageAgent: &fakeMoveStorage{}}
	created, err := (TerminalService{Store: st, Storage: spy}).Create(ctx, TerminalRequest{
		MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := TerminalService{Store: sessionAppearingStore{Store: st, agent: spy, mac: created.MAC}, Storage: spy}
	_, err = svc.Update(ctx, created.ID, TerminalRequest{
		MAC: created.MAC, IP: created.IP, GroupID: group.ID, IsSuper: true, State: domain.TerminalStateOffline,
	})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("live session after sampling err = %v, want conflict", err)
	}
	if spy.superStops != 0 {
		t.Fatalf("super disk was stopped while a live session existed: %d", spy.superStops)
	}
}

// noIdentityStorage 支持超管切换但不实现身份层接口。
type noIdentityStorage struct {
	storage.StorageAgent
	superStops int
}

func (s *noIdentityStorage) ActiveClientMACs(context.Context) ([]string, error) { return nil, nil }
func (s *noIdentityStorage) SuperStop(context.Context, storage.SuperStopReq) (storage.SuperStopResult, error) {
	s.superStops++
	return storage.SuperStopResult{}, nil
}

// 身份层节点不支持清理时，不能在报错前先丢弃超管盘。
func TestIdentityCapabilityFailureDoesNotStopSuperDisk(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 5)
	spy := &noIdentityStorage{StorageAgent: &fakeMoveStorage{}}
	created, err := (TerminalService{Store: st, Storage: spy}).Create(ctx, TerminalRequest{
		MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.TerminalIdentities().Create(ctx, domain.TerminalIdentity{ID: created.ID, TerminalID: created.ID, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	svc := TerminalService{Store: st, Storage: spy}
	if _, err := svc.Update(ctx, created.ID, TerminalRequest{
		MAC: "AABBCCDDEE09", IP: created.IP, GroupID: group.ID, IsSuper: true, State: domain.TerminalStateOffline,
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("edit err = %v, want conflict", err)
	}
	if spy.superStops != 0 {
		t.Fatalf("super disk stopped before identity preflight: %d", spy.superStops)
	}
}

// 身份层所在节点不可用：预检拒绝，超管盘不能先被丢弃。
func TestIdentityNodeFailureDoesNotStopSuperDisk(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 5)
	now := time.Now().UTC()
	local := &macEditStorage{}
	svc := TerminalService{Store: st, Storage: local, Place: &place.Router{Store: st, NodeID: "node-a", Local: local, Token: "", Now: func() time.Time { return now }}}
	created, err := svc.Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID})
	if err != nil {
		t.Fatal(err)
	}
	// identity 指向不存在的 node-b；Place 名册里也没有它。
	if err := st.TerminalIdentities().Create(ctx, domain.TerminalIdentity{
		ID: created.ID, TerminalID: created.ID, LayerServerID: "node-b", UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ctx, created.ID, TerminalRequest{
		MAC: "AABBCCDDEE09", IP: created.IP, GroupID: group.ID, IsSuper: true, State: domain.TerminalStateOffline,
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("edit err = %v, want conflict", err)
	}
	if local.superStops != 0 {
		t.Fatalf("super disk stopped before identity preflight: %d", local.superStops)
	}
}

// 存储端撤销导出后发现会话仍在：清理被拒，终端保持非超管。
func TestLiveSessionFromStorageKeepsSuperDisk(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 5)
	spy := &cleanupSpyStorage{StorageAgent: &fakeMoveStorage{}, superStopErr: storage.ErrClientSessionActive}
	created, err := (TerminalService{Store: st, Storage: spy}).Create(ctx, TerminalRequest{
		MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := TerminalService{Store: st, Storage: spy}
	if _, err := svc.Update(ctx, created.ID, TerminalRequest{
		MAC: created.MAC, IP: created.IP, GroupID: group.ID, IsSuper: true, State: domain.TerminalStateOffline,
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("edit err = %v, want conflict", err)
	}
	got, _ := st.Terminals().Get(ctx, created.ID)
	if got.IsSuper {
		t.Fatal("super flag was written despite cleanup refusal")
	}
}

// 超管开关改变启动配置，必须递增配置版本并保持行锁内写入。
func TestSuperToggleBumpsConfigVersion(t *testing.T) {
	ctx := context.Background()
	st := newImageTestStore(t)
	group := seedTerminalGroup(t, ctx, st, 5)
	spy := &cleanupSpyStorage{StorageAgent: &fakeMoveStorage{}}
	svc := TerminalService{Store: st, Storage: spy}
	created, err := svc.Create(ctx, TerminalRequest{MAC: "AABBCCDDEE01", IP: "192.168.1.10", GroupID: group.ID})
	if err != nil {
		t.Fatal(err)
	}
	if created.ConfigVersion != 0 {
		t.Fatalf("initial version = %d", created.ConfigVersion)
	}
	enabled, err := svc.EnableSuper(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if enabled.ConfigVersion != 1 || !enabled.IsSuper {
		t.Fatalf("enable = %#v", enabled)
	}
	disabled, err := svc.DisableSuper(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.ConfigVersion != 2 || disabled.IsSuper {
		t.Fatalf("disable = %#v", disabled)
	}
}
