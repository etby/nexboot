package control

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tianwei/diskless/internal/boot"
	"github.com/tianwei/diskless/internal/control/assets"
	"github.com/tianwei/diskless/internal/control/errs"
	"github.com/tianwei/diskless/internal/control/platform"
	"github.com/tianwei/diskless/internal/domain"
	"github.com/tianwei/diskless/internal/storage"
	"github.com/tianwei/diskless/internal/storage/iscsi"
	"github.com/tianwei/diskless/internal/store"
)

// seedExternalBootStore 在本地分组之外增加一个外部分组和两台客户机，
// 用于验证同一份脚本生成逻辑按每台客户机的 MAC 与绑定取值。
func seedExternalBootStore(t *testing.T) (*store.SQLStore, domain.Group) {
	t.Helper()
	ctx := context.Background()
	st := seedBootStore(t)
	group := domain.Group{
		ID: "grp-ext", Name: "truenas", StartIP: "192.168.9.10", ClientMax: 10,
		Gateway: "192.168.9.1", Netmask: "255.255.255.0", DNS1: "8.8.8.8",
		BootMode: domain.GroupBootModeExternal,
	}
	if err := st.Groups().Create(ctx, group); err != nil {
		t.Fatal(err)
	}
	for _, terminal := range []domain.Terminal{
		{ID: "term-ext-1", MAC: "AABBCCDDEE01", IP: "192.168.9.10", GroupID: group.ID, State: domain.TerminalStateUnknown},
		{ID: "term-ext-2", MAC: "AABBCCDDEE02", IP: "192.168.9.11", GroupID: group.ID, State: domain.TerminalStateUnknown},
	} {
		if err := st.Terminals().Create(ctx, terminal); err != nil {
			t.Fatal(err)
		}
	}
	return st, group
}

func bindExternalDisk(t *testing.T, st *store.SQLStore, terminalID, portal, targetIQN string, lun int) {
	t.Helper()
	if err := st.ExternalISCSIDisks().Upsert(context.Background(), domain.ExternalISCSIDisk{
		TerminalID: terminalID, Portal: portal, TargetIQN: targetIQN, LUN: lun,
		UpdatedAt: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExternalBootScriptUsesEachMachinesBinding(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	bindExternalDisk(t, st, "term-ext-1", "10.0.0.5", "iqn.2026-01.com.example:win01", 0)
	bindExternalDisk(t, st, "term-ext-2", "truenas.local:3261", "iqn.2026-01.com.example:win02", 7)
	agent := &fakeStorage{}
	service := BootService{Store: st, Storage: agent, Builder: boot.Builder{CHAPSecret: "shared-secret"}}

	for _, tc := range []struct {
		mac       string
		initiator string
		target    string
	}{
		{"aa:bb:cc:dd:ee:01", iscsi.InitiatorIQN("AABBCCDDEE01"), "sanhook --drive 0x80 iscsi:10.0.0.5:::0:iqn.2026-01.com.example:win01 || goto nd-hook-failed"},
		{"aa:bb:cc:dd:ee:02", iscsi.InitiatorIQN("AABBCCDDEE02"), "sanhook --drive 0x80 iscsi:truenas.local::3261:7:iqn.2026-01.com.example:win02 || goto nd-hook-failed"},
	} {
		script, err := service.BuildBootScript(ctx, tc.mac)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(script, "set keep-san 1") || !strings.Contains(script, "set initiator-iqn "+tc.initiator) {
			t.Fatalf("%s script missing initiator or keep-san: %s", tc.mac, script)
		}
		if !strings.Contains(script, tc.target) {
			t.Fatalf("%s script missing target %q: %s", tc.mac, tc.target, script)
		}
		if !strings.Contains(script, "sanboot --drive 0x80") {
			t.Fatalf("%s script missing sanboot: %s", tc.mac, script)
		}
		// 外部模式不使用 CHAP：外部存储的 ACL 按显示的 Initiator IQN 配置。
		if strings.Contains(script, "set username") || strings.Contains(script, "set password") {
			t.Fatalf("%s external script wrote CHAP credentials: %s", tc.mac, script)
		}
		// 本地脚本会把 netX/gateway 清零再恢复；外部 Windows 没有可注入的恢复脚本，不能清零。
		if strings.Contains(script, "set netX/gateway") {
			t.Fatalf("%s external script cleared the gateway: %s", tc.mac, script)
		}
	}
	// 外部分支不得创建本地 LUN、克隆或向本地存储做任何操作。
	if len(agent.calls) != 0 {
		t.Fatalf("external boot touched local storage: %v", agent.calls)
	}
}

func TestExternalBootWithoutBindingFailsClosed(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	agent := &fakeStorage{}
	service := BootService{Store: st, Storage: agent, Builder: boot.Builder{}}

	script, err := service.BuildBootScript(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "External system disk is not configured") {
		t.Fatalf("script = %s", script)
	}
	for _, forbidden := range []string{"sanhook", "sanboot", "sanboot --drive"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("missing binding still emits %q: %s", forbidden, script)
		}
	}
	if len(agent.calls) != 0 {
		t.Fatalf("missing binding fell back to local storage: %v", agent.calls)
	}
}

func TestExternalBootWithInvalidBindingFailsClosed(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	// 绕过服务校验直接写入一条会污染 iPXE 的旧记录，启动时必须拒绝而不是拼进脚本。
	bindExternalDisk(t, st, "term-ext-1", "10.0.0.5;reboot", "iqn.2026-01.com.example:win01", 0)
	service := BootService{Store: st, Storage: &fakeStorage{}, Builder: boot.Builder{}}

	script, err := service.BuildBootScript(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "binding for this machine is invalid") || strings.Contains(script, "sanhook") {
		t.Fatalf("script = %s", script)
	}
}

func TestExternalDataDiskHelpersAreEmpty(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	service := BootService{Store: st, Storage: &fakeStorage{}, Builder: boot.Builder{}, APIPort: "8080"}

	letters, err := service.DataDiskLetters(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatal(err)
	}
	if len(letters) != 0 {
		t.Fatalf("external letters = %#v", letters)
	}
	script, err := service.MountScript(ctx, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatal(err)
	}
	if script != "" {
		t.Fatalf("external mount script = %q", script)
	}
}

func TestExternalBootRejectsPCBIOS(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	service := BootService{Store: st, Storage: &fakeStorage{}, Builder: boot.Builder{}}

	script, reject, err := service.DisklessFirmwareReject(ctx, "aa:bb:cc:dd:ee:01", "pcbios")
	if err != nil {
		t.Fatal(err)
	}
	if !reject {
		t.Fatal("pcbios external boot should be rejected")
	}
	if !strings.Contains(script, "External iSCSI boot blocked") || strings.Contains(script, "sanhook") {
		t.Fatalf("script = %s", script)
	}
	// 拒绝脚本必须用 ASCII 说明 UEFI 与外部盘，不能提本地镜像。
	if strings.Contains(script, "image") {
		t.Fatalf("external rejection mentioned a local image: %s", script)
	}
	failures, err := st.BootFailures().List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].Stage != domain.BootStageBootMode || failures[0].ImageID != "" {
		t.Fatalf("failures = %#v", failures)
	}
}

func TestExternalUEFIBootIsNotRejected(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	service := BootService{Store: st, Storage: &fakeStorage{}, Builder: boot.Builder{}}
	if script, reject, err := service.DisklessFirmwareReject(ctx, "aa:bb:cc:dd:ee:01", "uefi"); err != nil || reject || script != "" {
		t.Fatalf("script=%q reject=%v err=%v", script, reject, err)
	}
}

// 外部分组没有本地 Windows 成功回报，失败告警不能靠 LastBootOKAt 自动消退；
// 管理员确认修好后显式清除记录，告警才消失。
func TestExternalBootFailureAlarmClearsOnlyAfterExplicitConfirmation(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if err := st.BootFailures().Upsert(ctx, domain.BootFailure{
		EventID: "evt-1", MAC: "AABBCCDDEE01", Stage: domain.BootStageSanhook, Code: "0x3f102003", Platform: "efi", At: at,
	}); err != nil {
		t.Fatal(err)
	}
	rule := platform.BootFailureAlarmRule(st, func() time.Time { return at.Add(time.Minute) })
	conds, err := rule.Eval(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(conds) != 1 || !strings.Contains(conds[0].Message, "外置系统盘") || strings.Contains(conds[0].Message, "镜像「") {
		t.Fatalf("external failure alarm = %#v", conds)
	}

	service := BootService{Store: st}
	if err := service.ClearBootFailure(ctx, "term-ext-1", "evt-1"); err != nil {
		t.Fatal(err)
	}
	if conds, err = rule.Eval(ctx); err != nil {
		t.Fatal(err)
	}
	if len(conds) != 0 {
		t.Fatalf("confirmed recovery still alarmed: %#v", conds)
	}
}

// 管理员打开确认弹窗后又发生新失败时，旧版本确认不能删掉新记录。
func TestClearBootFailureKeepsANewerFailure(t *testing.T) {
	ctx := context.Background()
	st, _ := seedExternalBootStore(t)
	first := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if err := st.BootFailures().Upsert(ctx, domain.BootFailure{
		EventID: "evt-1", MAC: "AABBCCDDEE01", Stage: domain.BootStageSanhook, Platform: "efi", At: first,
	}); err != nil {
		t.Fatal(err)
	}
	service := BootService{Store: st}
	record, ok, err := service.BootFailureRecord(ctx, "term-ext-1")
	if err != nil || !ok || record.EventID != "evt-1" || !record.At.Equal(first) {
		t.Fatalf("record = %#v ok=%v err=%v", record, ok, err)
	}

	// 固定时钟：第二次故障与第一次时间戳完全相同，只有事件 ID 不同。
	if err := st.BootFailures().Upsert(ctx, domain.BootFailure{
		EventID: "evt-2", MAC: "AABBCCDDEE01", Stage: domain.BootStageSanboot, Platform: "efi", At: first,
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.ClearBootFailure(ctx, "term-ext-1", "evt-1"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("stale confirmation err = %v", err)
	}
	failures, err := st.BootFailures().List(ctx)
	if err != nil || len(failures) != 1 || failures[0].EventID != "evt-2" {
		t.Fatalf("newer failure was lost: %#v, %v", failures, err)
	}
	if err := service.ClearBootFailure(ctx, "term-ext-1", "evt-2"); err != nil {
		t.Fatal(err)
	}
	if failures, err = st.BootFailures().List(ctx); err != nil || len(failures) != 0 {
		t.Fatalf("failure not cleared: %#v, %v", failures, err)
	}
}

func TestLocalBootStillUsesCHAPAndGatewayRestore(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	agent := &fakeStorage{}
	service := BootService{Store: st, Storage: agent, Builder: boot.Builder{CHAPSecret: "shared-secret"}}

	script, err := service.BuildBootScript(ctx, "aa:bb:cc:dd:ee:ff")
	if err != nil {
		t.Fatal(err)
	}
	creds := iscsi.CHAPCredentials("shared-secret", "aa:bb:cc:dd:ee:ff")
	if !strings.Contains(script, "set username "+creds.Username) || !strings.Contains(script, "set password "+creds.Password) {
		t.Fatalf("local script lost CHAP: %s", script)
	}
	if !strings.Contains(script, "set netX/gateway 0.0.0.0") || !strings.Contains(script, "set netX/gateway ${nd-gateway}") {
		t.Fatalf("local Windows script lost gateway save/restore: %s", script)
	}
	if len(agent.calls) != 1 {
		t.Fatalf("local boot calls = %v", agent.calls)
	}
}

// 清理持有生命周期锁时，等待中的启动必须在锁内重新读取配置；清理完成后不能按旧配置建盘。
func TestWaitingBootReadsConfigurationAfterCleanupLock(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	agent := &fakeStorage{}
	service := BootService{Store: st, Storage: agent, Builder: boot.Builder{}}

	unlock := assets.LockClientLifecycle("aa:bb:cc:dd:ee:ff")
	done := make(chan error, 1)
	go func() {
		_, err := service.BuildBootScript(ctx, "aa:bb:cc:dd:ee:ff")
		done <- err
	}()
	time.Sleep(50 * time.Millisecond) // 启动已停在生命周期锁上，尚未读取客户机配置

	terminal, err := st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	terminal.IsSuper = true
	if err := st.Terminals().Update(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	unlock()

	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !agent.req.Super {
		t.Fatalf("boot used a pre-lock configuration: req.Super=%v", agent.req.Super)
	}
}

// 建盘前发现配置版本已变化：放弃这次建盘，交给客户机重试读取新配置。
func TestCreateClientLUNFencedRejectsStaleConfiguration(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	terminal, err := st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	agent := &fakeStorage{}
	service := BootService{Store: st}

	stale := terminal
	terminal.ConfigVersion++
	if err := st.Terminals().Update(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	if _, err := service.createClientLUNFenced(ctx, stale, agent, storage.ClientReq{MAC: terminal.MAC}); !errors.Is(err, ErrStaleBootConfiguration) {
		t.Fatalf("err = %v, want ErrStaleBootConfiguration", err)
	}
	if len(agent.calls) != 0 {
		t.Fatalf("stale configuration still built a LUN: %v", agent.calls)
	}
}

func TestCreateClientLUNFencedBuildsWithCurrentConfiguration(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	terminal, err := st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	agent := &fakeStorage{}
	service := BootService{Store: st}
	if _, err := service.createClientLUNFenced(ctx, terminal, agent, storage.ClientReq{MAC: terminal.MAC}); err != nil {
		t.Fatal(err)
	}
	if len(agent.calls) != 1 {
		t.Fatalf("calls = %v", agent.calls)
	}
}

type superToggleStorage struct {
	storage.StorageAgent
	superStops int
}

func (s *superToggleStorage) ActiveClientMACs(context.Context) ([]string, error) { return nil, nil }
func (s *superToggleStorage) SuperStop(context.Context, storage.SuperStopReq) (storage.SuperStopResult, error) {
	s.superStops++
	return storage.SuperStopResult{}, nil
}

// 另一实例完成超管切换后，旧启动快照的版本已落后，必须拒绝建盘。
func TestSuperToggleFencesAStaleBootSnapshot(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	terminal, err := st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	terminal.IsSuper = true
	if err := st.Terminals().Update(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	terminal, err = st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	stale := terminal

	storageSpy := &superToggleStorage{StorageAgent: &fakeStorage{}}
	if _, err := (assets.TerminalService{Store: st, Storage: storageSpy}).DisableSuper(ctx, terminal.ID); err != nil {
		t.Fatal(err)
	}
	if storageSpy.superStops != 1 {
		t.Fatalf("SuperStop calls = %d", storageSpy.superStops)
	}
	agent := &fakeStorage{}
	if _, err := (BootService{Store: st}).createClientLUNFenced(ctx, stale, agent, storage.ClientReq{MAC: terminal.MAC}); !errors.Is(err, ErrStaleBootConfiguration) {
		t.Fatalf("err = %v, want ErrStaleBootConfiguration", err)
	}
	if len(agent.calls) != 0 {
		t.Fatalf("stale boot built a LUN: %v", agent.calls)
	}
}

type blockingSuperStopStorage struct {
	storage.StorageAgent
	started chan struct{}
	release chan struct{}
}

func (s *blockingSuperStopStorage) ActiveClientMACs(context.Context) ([]string, error) {
	return nil, nil
}
func (s *blockingSuperStopStorage) SuperStop(context.Context, storage.SuperStopReq) (storage.SuperStopResult, error) {
	close(s.started)
	<-s.release
	return storage.SuperStopResult{}, nil
}

// 超管清理进行中时，旧启动必须被行锁挡住；清理提交后看到新版本并放弃建盘。
func TestStaleBootCannotInsertDuringSuperCleanup(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	terminal, err := st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	terminal.IsSuper = true
	if err := st.Terminals().Update(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	terminal, err = st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	stale := terminal

	cleanup := &blockingSuperStopStorage{StorageAgent: &fakeStorage{}, started: make(chan struct{}), release: make(chan struct{})}
	disableDone := make(chan error, 1)
	go func() {
		_, err := (assets.TerminalService{Store: st, Storage: cleanup}).DisableSuper(ctx, terminal.ID)
		disableDone <- err
	}()
	<-cleanup.started // 清理已开始，行锁事务尚未提交

	agent := &fakeStorage{}
	bootDone := make(chan error, 1)
	go func() {
		_, err := (BootService{Store: st}).createClientLUNFenced(ctx, stale, agent, storage.ClientReq{MAC: terminal.MAC})
		bootDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(cleanup.release)

	if err := <-disableDone; err != nil {
		t.Fatalf("disable failed: %v", err)
	}
	if err := <-bootDone; !errors.Is(err, ErrStaleBootConfiguration) {
		t.Fatalf("boot err = %v, want ErrStaleBootConfiguration", err)
	}
	if len(agent.calls) != 0 {
		t.Fatalf("stale boot inserted during cleanup: %v", agent.calls)
	}
}

type blockingIdentityStorage struct {
	storage.StorageAgent
	started chan struct{}
	release chan struct{}
}

func (s *blockingIdentityStorage) ActiveClientMACs(context.Context) ([]string, error) {
	return nil, nil
}
func (s *blockingIdentityStorage) CreateIdentityLayer(context.Context, storage.IdentityLayerReq) error {
	return nil
}
func (s *blockingIdentityStorage) DeleteIdentityLayer(context.Context, string) error {
	close(s.started)
	<-s.release
	return nil
}
func (s *blockingIdentityStorage) CleanupClientClones(context.Context, string, []string) error {
	return nil
}

// 身份层清理进行中时，旧启动同样被行锁挡住；删除提交后启动不能建盘。
func TestStaleBootCannotInsertDuringIdentityCleanup(t *testing.T) {
	ctx := context.Background()
	st := seedBootStore(t)
	terminal, err := st.Terminals().GetByMAC(ctx, "AABBCCDDEEFF")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.TerminalIdentities().Create(ctx, domain.TerminalIdentity{
		ID: terminal.ID, TerminalID: terminal.ID, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	stale := terminal

	cleanup := &blockingIdentityStorage{StorageAgent: &fakeStorage{}, started: make(chan struct{}), release: make(chan struct{})}
	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- (assets.TerminalService{Store: st, Storage: cleanup}).Delete(ctx, terminal.ID, true)
	}()
	<-cleanup.started

	agent := &fakeStorage{}
	bootDone := make(chan error, 1)
	go func() {
		_, err := (BootService{Store: st}).createClientLUNFenced(ctx, stale, agent, storage.ClientReq{MAC: terminal.MAC})
		bootDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(cleanup.release)

	if err := <-deleteDone; err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if err := <-bootDone; err == nil {
		t.Fatal("stale boot built a LUN while the terminal was being deleted")
	}
	if len(agent.calls) != 0 {
		t.Fatalf("stale boot inserted during identity cleanup: %v", agent.calls)
	}
}
