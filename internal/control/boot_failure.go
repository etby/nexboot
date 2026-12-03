package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tianwei/diskless/internal/control/errs"
	"github.com/tianwei/diskless/internal/domain"
	"github.com/tianwei/diskless/internal/storage"
)

// RecordBootFailure 记录客户机 iPXE 脚本放弃时上报的失败。
func (s BootService) RecordBootFailure(ctx context.Context, mac, stage, code, platform string) error {
	if recorder, ok := s.Install.(interface {
		RecordBootFailure(context.Context, string, string, string) (bool, error)
	}); ok {
		if handled, err := recorder.RecordBootFailure(ctx, mac, stage, code); handled || err != nil {
			return err
		}
	}
	if sess, ok, err := s.installSession(ctx, mac); err != nil {
		return err
	} else if ok {
		sess.Error = "客户机网络启动失败，请检查客户机启动网络和磁盘连接：" + stage + " " + code
		return s.Store.InstallSessions().Update(ctx, sess)
	}
	if stage != domain.BootStageSanhook && stage != domain.BootStageSanboot {
		return errs.Invalid(fmt.Sprintf("未知的开机阶段 %q", stage))
	}
	t, err := s.terminalByMAC(ctx, mac)
	if err != nil {
		return err
	}
	imageID, modes, _, err := s.bootModes(ctx, t)
	if err != nil {
		return err
	}
	// 盘挂上了却引导不了，引导方式不符就是最具体的原因。
	if stage == domain.BootStageSanboot && bootModeMismatch(platform, modes) {
		stage = domain.BootStageBootMode
	}
	eventID, err := newBootEventID()
	if err != nil {
		return err
	}
	return s.Store.BootFailures().Upsert(ctx, domain.BootFailure{
		EventID: eventID, MAC: storage.NormalizeMAC(t.MAC), Stage: stage, Code: ipxeErrno(code),
		Platform: platform, ImageID: imageID, At: s.now(),
	})
}

// BootFailureRecord 返回客户机当前待确认的开机失败记录；没有时 ok=false。
// 前端用它展示管理员正在确认的故障版本，确认请求必须带回同一个 At。
func (s BootService) BootFailureRecord(ctx context.Context, terminalID string) (domain.BootFailure, bool, error) {
	t, err := s.Store.Terminals().Get(ctx, terminalID)
	if err != nil {
		return domain.BootFailure{}, false, err
	}
	return s.bootFailureForMAC(ctx, storage.NormalizeMAC(t.MAC))
}

func (s BootService) bootFailureForMAC(ctx context.Context, mac string) (domain.BootFailure, bool, error) {
	failures, err := s.Store.BootFailures().List(ctx)
	if err != nil {
		return domain.BootFailure{}, false, err
	}
	for _, f := range failures {
		if f.MAC == mac {
			return f, true, nil
		}
	}
	return domain.BootFailure{}, false, nil
}

// ClearBootFailure 让管理员在确认外部系统盘已能正常启动后，显式清除这台客户机的失败记录。
// 外部分组没有本地镜像注入的 Windows 成功回报，在线状态也不可观测，无法自动判定恢复；
// 这是外部启动失败告警唯一的正常消退途径（另一条是记录超过一天后过期）。
// eventID 是管理员在界面上看到的事件版本；确认期间若又发生新失败，旧版本不会命中，记录不会被误删。
func (s BootService) ClearBootFailure(ctx context.Context, terminalID, eventID string) error {
	if strings.TrimSpace(eventID) == "" {
		return errs.Invalid("缺少待确认的开机失败记录版本，请刷新后重试")
	}
	t, err := s.Store.Terminals().Get(ctx, terminalID)
	if err != nil {
		return err
	}
	f, ok, err := s.bootFailureForMAC(ctx, storage.NormalizeMAC(t.MAC))
	if err != nil {
		return err
	}
	if !ok {
		return nil // 已被其他操作清除
	}
	if f.EventID == "" || f.EventID != eventID {
		// 管理员打开确认弹窗后又发生了新的失败；保留新记录，要求刷新后重新确认。
		return errs.Conflict("开机失败记录已更新，请刷新后重新确认")
	}
	removed, err := s.Store.BootFailures().DeleteByEvent(ctx, f.MAC, eventID)
	if err != nil {
		return err
	}
	if !removed {
		return errs.Conflict("开机失败记录已更新，请刷新后重新确认")
	}
	return nil
}

// newBootEventID 生成一次开机失败的事件版本。随机值不可复用，避免时间戳相同或时钟回拨时
// 旧确认命中新故障。
func newBootEventID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CheckBootMode 在客户机尝试前检查：固件启动不了即将下发的镜像时先记一次失败。
func (s BootService) CheckBootMode(ctx context.Context, mac, platform string) error {
	if _, ok, err := s.installSession(ctx, mac); err != nil {
		return err
	} else if ok {
		return nil
	}
	t, err := s.terminalByMAC(ctx, mac)
	if err != nil {
		return err
	}
	imageID, modes, osType, err := s.bootModes(ctx, t)
	if err != nil || !firmwareImageMismatch(platform, osType, modes) {
		return err
	}
	eventID, err := newBootEventID()
	if err != nil {
		return err
	}
	return s.Store.BootFailures().Upsert(ctx, domain.BootFailure{
		EventID: eventID, MAC: storage.NormalizeMAC(t.MAC), Stage: domain.BootStageBootMode,
		Platform: platform, ImageID: imageID, At: s.now(),
	})
}

// DisklessFirmwareReject 在普通无盘开机（非 ISO 安装）时：BIOS 固件开不了 UEFI-only
// Windows 镜像则返回 ASCII iPXE 提示脚本，且不走 sanhook/sanboot（避免卡在 Booting from SAN）。
// reject=false 表示继续正常 BuildBootScript。ISO 安装的同类拒绝见 install.isoInstallNonUEFIScript。
func (s BootService) DisklessFirmwareReject(ctx context.Context, mac, platform string) (script string, reject bool, err error) {
	if _, ok, err := s.installSession(ctx, mac); err != nil {
		return "", false, err
	} else if ok {
		return "", false, nil
	}
	if platform != "pcbios" {
		return "", false, nil
	}
	t, err := s.terminalByMAC(ctx, mac)
	if err != nil {
		return "", false, err
	}
	imageID, modes, osType, err := s.bootModes(ctx, t)
	if err != nil {
		return "", false, err
	}
	if !firmwareImageMismatch(platform, osType, modes) {
		return "", false, nil
	}
	eventID, err := newBootEventID()
	if err != nil {
		return "", false, err
	}
	if err := s.Store.BootFailures().Upsert(ctx, domain.BootFailure{
		EventID: eventID, MAC: storage.NormalizeMAC(t.MAC), Stage: domain.BootStageBootMode,
		Platform: platform, ImageID: imageID, At: s.now(),
	}); err != nil {
		return "", false, err
	}
	// 外部系统盘只支持 UEFI；BIOS 客户机连提示都应是外部模式的说法，不能提「本地镜像」。
	if g, err := s.Store.Groups().Get(ctx, t.GroupID); err == nil && g.BootMode == domain.GroupBootModeExternal {
		return externalNonUEFIScript(platform), true, nil
	}
	return disklessNonUEFIScript(platform), true, nil
}

// disklessNonUEFIScript 给误用 BIOS/Legacy 网络启动的无盘客户机看。
// iPXE echo 必须用 ASCII：BIOS VGA 控制台无法可靠显示 UTF-8 中文（会乱码）。
func disklessNonUEFIScript(firmware string) string {
	if firmware == "" {
		firmware = "pcbios"
	}
	return "#!ipxe\n" +
		"echo Diskless boot blocked: this PXE boot is BIOS/Legacy (platform=" + firmware + "), not UEFI.\n" +
		"echo This image is UEFI-only (GPT/ESP). BIOS sanboot would hang at \"Booting from SAN device\".\n" +
		"echo Requires UEFI network boot (load snponly.efi, NOT undionly.kpxe).\n" +
		"echo Fix in VMware: VM Settings -> Options -> Boot Options -> Firmware = EFI.\n" +
		"echo Boot order: Network only (remove local disk). Then power off and power on.\n" +
		"sleep 30\n" +
		"exit\n"
}

// externalNonUEFIScript 给误用 BIOS 网络启动的外部 iSCSI 客户机看。
// 外部 Windows 系统盘只支持 UEFI；这里只提外部盘与 TrueNAS，不误导去换本地镜像。
func externalNonUEFIScript(firmware string) string {
	if firmware == "" {
		firmware = "pcbios"
	}
	return "#!ipxe\n" +
		"echo External iSCSI boot blocked: this PXE boot is BIOS/Legacy (platform=" + firmware + "), not UEFI.\n" +
		"echo External Windows system disks on TrueNAS require UEFI network boot (load snponly.efi).\n" +
		"echo Fix the client firmware to UEFI, then power off and power on.\n" +
		"sleep 30\n" +
		"exit\n"
}

func (s BootService) bootModes(ctx context.Context, t domain.Terminal) (string, []string, domain.OSType, error) {
	g, err := s.Store.Groups().Get(ctx, t.GroupID)
	if err != nil {
		return "", nil, "", err
	}
	// 外部系统盘固定是 Windows + UEFI + iSCSI 3260；没有本地镜像可体检。
	if g.BootMode == domain.GroupBootModeExternal {
		return "", []string{domain.BootModeUEFI}, domain.OSTypeWindows, nil
	}
	img, err := s.Store.Images().Get(ctx, g.SystemImageID)
	if err != nil {
		return "", nil, "", err
	}
	report, err := s.Store.ImageHealthReports().GetByImage(ctx, g.SystemImageID)
	if errs.IsNotFound(err) {
		return g.SystemImageID, nil, img.OSType, nil
	}
	if err != nil {
		return g.SystemImageID, nil, img.OSType, err
	}
	return g.SystemImageID, report.BootModes, img.OSType, nil
}

func bootModeMismatch(platform string, modes []string) bool {
	if len(modes) == 0 {
		return false
	}
	switch platform {
	case "efi":
		return !slices.Contains(modes, domain.BootModeUEFI)
	case "pcbios":
		return !slices.Contains(modes, domain.BootModeBIOS)
	}
	return false
}

// firmwareImageMismatch 判断客户机固件与镜像启动方式是否冲突。
// 体检尚未写出 boot_modes 时：无盘 Windows 按 GPT/ESP UEFI-only 处理（与 ISO 安装一致），
// 避免 BIOS 客户机 sanboot 后静默卡在 Booting from SAN。
func firmwareImageMismatch(platform string, osType domain.OSType, modes []string) bool {
	if bootModeMismatch(platform, modes) {
		return true
	}
	return platform == "pcbios" && osType == domain.OSTypeWindows && len(modes) == 0
}

// ipxeErrno 按 ipxe.org/err 的写法显示 iPXE 错误码。
func ipxeErrno(code string) string {
	n, err := strconv.ParseUint(code, 10, 32)
	if err != nil || n == 0 {
		return code
	}
	return fmt.Sprintf("0x%08x", n)
}

func (s BootService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}
