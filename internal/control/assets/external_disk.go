package assets

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tianwei/diskless/internal/control/errs"
	"github.com/tianwei/diskless/internal/domain"
	"github.com/tianwei/diskless/internal/storage/iscsi"
	"github.com/tianwei/diskless/internal/store"
)

var (
	// ErrExternalGroupRequired 表示给非外部分组配置外置系统盘。
	ErrExternalGroupRequired = errs.Invalid("该客户机不在外部 iSCSI 分组，不能配置外置系统盘")
	// ErrExternalPortalInvalid 汇总 portal 的格式问题；具体原因写在错误正文里。
	ErrExternalPortalInvalid = errs.Invalid("Portal 无效")
	// ErrExternalTargetIQNInvalid 汇总 Target IQN 的格式问题。
	ErrExternalTargetIQNInvalid = errs.Invalid("Target IQN 无效")
	// ErrExternalLUNInvalid 表示 LUN 不是 0..255 的整数。
	ErrExternalLUNInvalid = errs.Invalid("LUN 必须是 0 到 255 的整数")
	// ErrExternalDiskDuplicate 表示同一 portal/target_iqn/lun 已被另一台客户机占用。
	ErrExternalDiskDuplicate = errs.Conflict("该 Portal、Target IQN 与 LUN 已被另一台客户机绑定；同一块系统盘不能同时给两台客户机使用")
)

// ExternalDiskService 管理外部分组客户机到 TrueNAS 等外部 iSCSI 系统盘的绑定。
// 它只读写 NexBoot 的登记，不向外部存储发送任何管理操作。
type ExternalDiskService struct {
	Store store.Store
	Now   func() time.Time
}

// ExternalDiskRequest 是保存绑定的请求体；字段沿用现有 API 的 snake_case。
// ConfirmOffline 必须为 true：改变绑定会让客户机下次开机指向另一块系统盘，运行中改绑定可能损坏数据。
type ExternalDiskRequest struct {
	Portal    string `json:"portal"`
	TargetIQN string `json:"target_iqn"`
	LUN       int    `json:"lun"`
	// ExpectedInitiatorIQN 是管理员页面上看到并据此配置 TrueNAS ACL 的身份。
	// 保存时在锁内与当前 MAC 重新推导的 IQN 比较，不一致就拒绝，避免 ACL 配错机器。
	ExpectedInitiatorIQN string `json:"expected_initiator_iqn"`
	ConfirmOffline       bool   `json:"confirm_offline"`
}

// ExternalDiskView 是一台客户机的外置系统盘视图。未绑定时 Configured=false 且坐标为默认值，
// InitiatorIQN 始终给出，管理员据此在 TrueNAS 侧配置访问控制。
type ExternalDiskView struct {
	TerminalID   string
	Portal       string
	TargetIQN    string
	LUN          int
	InitiatorIQN string
	Configured   bool
}

// ExternalDiskListResult 列出全部已绑定视图，供客户机列表批量显示绑定状态。
type ExternalDiskListResult struct {
	Items []ExternalDiskView `json:"items"`
	Total int                `json:"total"`
}

// ExternalTarget 是校验并规范化之后可以直接写进 iPXE 的连接坐标。
type ExternalTarget struct {
	Portal    string
	TargetIQN string
	LUN       int
}

// Get 返回客户机的外置系统盘绑定；没有绑定时返回 Configured=false 的空视图。
func (s ExternalDiskService) Get(ctx context.Context, terminalID string) (ExternalDiskView, error) {
	t, err := s.Store.Terminals().Get(ctx, terminalID)
	if err != nil {
		return ExternalDiskView{}, err
	}
	if err := s.requireExternalGroup(ctx, t); err != nil {
		return ExternalDiskView{}, err
	}
	return s.view(ctx, t)
}

// Save 校验并保存绑定。修改前须由管理员确认客户机已关机；本服务不探测也不声称探测过外部会话。
func (s ExternalDiskService) Save(ctx context.Context, terminalID string, req ExternalDiskRequest) (ExternalDiskView, error) {
	t, err := s.Store.Terminals().Get(ctx, terminalID)
	if err != nil {
		return ExternalDiskView{}, err
	}
	if err := s.requireExternalGroup(ctx, t); err != nil {
		return ExternalDiskView{}, err
	}
	if strings.TrimSpace(req.ExpectedInitiatorIQN) == "" {
		return ExternalDiskView{}, errs.Invalid("缺少客户机身份标识，请刷新页面后重新确认绑定")
	}
	if !req.ConfirmOffline {
		return ExternalDiskView{}, errs.Invalid("请先确认客户机已关机，再修改外置系统盘绑定")
	}
	target, err := NormalizeExternalTarget(req.Portal, req.TargetIQN, req.LUN)
	if err != nil {
		return ExternalDiskView{}, err
	}
	disk := domain.ExternalISCSIDisk{
		TerminalID: t.ID,
		Portal:     target.Portal,
		TargetIQN:  target.TargetIQN,
		LUN:        target.LUN,
		UpdatedAt:  s.now(),
	}
	// 绑定写入与改 MAC、删除共用同一把客户机锁：先锁住终端再重新读取，避免用锁外旧快照
	// 返回过期的 Initiator IQN，也避免对方在检查之后才建绑定或已删除终端。
	// 不同终端抢同一坐标仍由唯一索引兜底。
	var lockedTerminal domain.Terminal
	err = s.Store.Tx(ctx, func(tx store.Store) error {
		if err := tx.LockTerminal(ctx, t.ID); err != nil {
			return err
		}
		locked, err := tx.Terminals().Get(ctx, t.ID)
		if err != nil {
			return err
		}
		// 请求携带管理员页面上看到的 Initiator IQN；锁内按当前 MAC 重新推导并比较。
		// 页面加载后、保存请求发出前若有人改了 MAC，管理员配置的 ACL 已经对不上这台机器，
		// 必须刷新页面重新核对，不能悄悄把绑定保存到新身份上。
		if iscsi.InitiatorIQN(locked.MAC) != req.ExpectedInitiatorIQN {
			return errs.Conflict("客户机身份已在其他操作中修改，请刷新页面并重新核对 TrueNAS 的 Initiator IQN 后再保存")
		}
		group, err := tx.Groups().Get(ctx, locked.GroupID)
		if err != nil {
			return err
		}
		if group.BootMode != domain.GroupBootModeExternal {
			return ErrExternalGroupRequired
		}
		if err := ensureExternalDiskFree(ctx, tx, t.ID, target); err != nil {
			return err
		}
		if err := tx.ExternalISCSIDisks().Upsert(ctx, disk); err != nil {
			return err
		}
		lockedTerminal = locked
		return nil
	})
	if err != nil {
		// 并发保存时预检查可能同时通过，唯一索引兜底；把底层错误翻成操作者能理解的 409。
		if store.IsUniqueViolation(err) {
			return ExternalDiskView{}, ErrExternalDiskDuplicate
		}
		return ExternalDiskView{}, err
	}
	return s.view(ctx, lockedTerminal)
}

// Delete 清除绑定，只删 NexBoot 的登记；外部存储上的系统盘不受影响。
// 与 Save 一样要求管理员确认客户机已关机，避免运行中的客户机在下次开机时失去系统盘来源。
func (s ExternalDiskService) Delete(ctx context.Context, terminalID string, confirmOffline bool) (ExternalDiskView, error) {
	t, err := s.Store.Terminals().Get(ctx, terminalID)
	if err != nil {
		return ExternalDiskView{}, err
	}
	if err := s.requireExternalGroup(ctx, t); err != nil {
		return ExternalDiskView{}, err
	}
	if !confirmOffline {
		return ExternalDiskView{}, errs.Invalid("请先确认客户机已关机，再清除外置系统盘绑定")
	}
	if err := s.Store.ExternalISCSIDisks().Delete(ctx, t.ID); err != nil {
		return ExternalDiskView{}, err
	}
	return s.view(ctx, t)
}

// List 返回全部已绑定视图；绑定表只含已配置的客户机。
func (s ExternalDiskService) List(ctx context.Context) (ExternalDiskListResult, error) {
	disks, err := s.Store.ExternalISCSIDisks().List(ctx)
	if err != nil {
		return ExternalDiskListResult{}, err
	}
	terminals, err := s.Store.Terminals().List(ctx)
	if err != nil {
		return ExternalDiskListResult{}, err
	}
	macByTerminal := make(map[string]string, len(terminals))
	for _, t := range terminals {
		macByTerminal[t.ID] = t.MAC
	}
	items := make([]ExternalDiskView, 0, len(disks))
	for _, disk := range disks {
		mac, ok := macByTerminal[disk.TerminalID]
		if !ok {
			continue // 终端删除后绑定会级联消失；读到的孤儿行不展示
		}
		items = append(items, ExternalDiskView{
			TerminalID:   disk.TerminalID,
			Portal:       disk.Portal,
			TargetIQN:    disk.TargetIQN,
			LUN:          disk.LUN,
			InitiatorIQN: iscsi.InitiatorIQN(mac),
			Configured:   true,
		})
	}
	return ExternalDiskListResult{Items: items, Total: len(items)}, nil
}

func (s ExternalDiskService) view(ctx context.Context, t domain.Terminal) (ExternalDiskView, error) {
	view := ExternalDiskView{TerminalID: t.ID, InitiatorIQN: iscsi.InitiatorIQN(t.MAC)}
	disk, err := s.Store.ExternalISCSIDisks().GetByTerminal(ctx, t.ID)
	if errs.IsNotFound(err) {
		return view, nil
	}
	if err != nil {
		return ExternalDiskView{}, err
	}
	view.Portal, view.TargetIQN, view.LUN, view.Configured = disk.Portal, disk.TargetIQN, disk.LUN, true
	return view, nil
}

func (s ExternalDiskService) requireExternalGroup(ctx context.Context, t domain.Terminal) error {
	g, err := s.Store.Groups().Get(ctx, t.GroupID)
	if err != nil {
		return err
	}
	if g.BootMode != domain.GroupBootModeExternal {
		return ErrExternalGroupRequired
	}
	return nil
}

func (s ExternalDiskService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ensureExternalDiskFree 预检查重复绑定；并发窗口由唯一索引兜底。
func ensureExternalDiskFree(ctx context.Context, st store.Store, terminalID string, target ExternalTarget) error {
	disks, err := st.ExternalISCSIDisks().List(ctx)
	if err != nil {
		return err
	}
	for _, disk := range disks {
		if disk.TerminalID == terminalID {
			continue
		}
		if disk.Portal == target.Portal && disk.TargetIQN == target.TargetIQN && disk.LUN == target.LUN {
			return ErrExternalDiskDuplicate
		}
	}
	return nil
}

// NormalizeExternalTarget 校验并规范化外部 iSCSI 系统盘的连接坐标。
// portal 只接受 IPv4 或主机名（可带 1-65535 的端口，默认 3260）；target IQN 必须符合
// iqn.<yyyy-mm>.<反向域名>:<标识> 并只含 RFC 3720 允许的字符；LUN 为 0..255。
// 这些值会原样进入客户机 iPXE 脚本，必须在这里挡住空白、分号、反引号、$ 等脚本字符。
func NormalizeExternalTarget(portal, targetIQN string, lun int) (ExternalTarget, error) {
	normalizedPortal, err := normalizePortal(portal)
	if err != nil {
		return ExternalTarget{}, err
	}
	normalizedIQN, err := normalizeTargetIQN(targetIQN)
	if err != nil {
		return ExternalTarget{}, err
	}
	if lun < 0 || lun > 255 {
		return ExternalTarget{}, ErrExternalLUNInvalid
	}
	return ExternalTarget{Portal: normalizedPortal, TargetIQN: normalizedIQN, LUN: lun}, nil
}

func normalizePortal(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errs.Invalid("请填写 Portal（外部存储的 iSCSI 地址）")
	}
	host, port := value, 3260
	if strings.Contains(value, ":") {
		// 只允许 host:port 一个冒号；IPv6（带或不带方括号）一律拒绝，脚本里无法安全表达。
		if strings.Count(value, ":") != 1 {
			return "", errs.Invalid("Portal 只支持 IPv4 地址或主机名，请勿填写 IPv6")
		}
		h, p, _ := strings.Cut(value, ":")
		host = h
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", errs.Invalid("Portal 端口必须是 1 到 65535 的整数")
		}
		port = n
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", errs.Invalid("请填写 Portal 的地址部分")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.Is4() {
			return "", errs.Invalid("Portal 只支持 IPv4 地址或主机名，请勿填写 IPv6")
		}
	} else {
		// 主机名大小写不敏感，末尾的根点也等价；统一后再比较唯一性，避免同一目标被登记两次。
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		if host == "" || !validHostname(host) {
			return "", errs.Invalid("Portal 只支持 IPv4 地址或主机名（可带端口），不能包含空白、引号、分号、$、反引号等字符")
		}
	}
	if port == 3260 {
		return host, nil
	}
	return fmt.Sprintf("%s:%d", host, port), nil
}

// validHostname 校验 RFC 1123 主机名；纯数字点分串必须能解析成 IPv4，避免把写错的地址当成主机名放行。
func validHostname(host string) bool {
	if len(host) > 253 {
		return false
	}
	numericDots := true
	for _, r := range host {
		if (r < '0' || r > '9') && r != '.' {
			numericDots = false
			break
		}
	}
	if numericDots {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// iqnTargetRe 只放行 RFC 3720 的 iqn 形态与字符集；日期段另做月份检查。
// 冒号后的唯一名称可省略（TrueNAS 默认 target 常是纯命名权威），存在时只允许 RFC 3720 的字符。
var iqnTargetRe = regexp.MustCompile(`^iqn\.(\d{4})-(\d{2})\.([A-Za-z0-9.-]+)(?::([A-Za-z0-9.:-]+))?$`)

func normalizeTargetIQN(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errs.Invalid("请填写 Target IQN")
	}
	if len(value) > 223 {
		return "", errs.Invalid("Target IQN 不能超过 223 个字符")
	}
	m := iqnTargetRe.FindStringSubmatch(value)
	if m == nil {
		return "", errs.Invalid("Target IQN 必须形如 iqn.2026-01.com.example:target，且只含字母、数字、点、连字符和冒号")
	}
	month, _ := strconv.Atoi(m[2])
	if month < 1 || month > 12 {
		return "", errs.Invalid("Target IQN 的日期段必须形如 yyyy-mm，月份为 01 到 12")
	}
	return value, nil
}

// ExternalGroupIDs 返回启动方式为外部的分组 ID。在线状态依赖本机 iSCSI 会话的逻辑必须跳过这些分组的客户机，
// 否则会把本机看不到会话误判成离线。
func ExternalGroupIDs(ctx context.Context, st store.Store) (map[string]bool, error) {
	groups, err := st.Groups().List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(groups))
	for _, g := range groups {
		if g.BootMode == domain.GroupBootModeExternal {
			out[g.ID] = true
		}
	}
	return out, nil
}
