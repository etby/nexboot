package assets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tianwei/diskless/internal/control/errs"
	"github.com/tianwei/diskless/internal/control/hwprofile"
	"github.com/tianwei/diskless/internal/control/place"
	"github.com/tianwei/diskless/internal/control/tasks"
	"github.com/tianwei/diskless/internal/domain"
	"github.com/tianwei/diskless/internal/storage"
	"github.com/tianwei/diskless/internal/storage/zfs"
	"github.com/tianwei/diskless/internal/store"
)

var (
	ErrTerminalMACExists     = errs.Conflict("终端 MAC 已存在")
	ErrTerminalIPExists      = errs.Conflict("终端 IP 已存在")
	ErrTerminalInvalidMAC    = errs.Invalid("终端 MAC 无效")
	ErrTerminalInvalidIP     = errs.Invalid("终端 IP 无效")
	ErrTerminalGroupFull     = errs.Conflict("分组终端数已满")
	ErrTerminalInvalidState  = errs.Invalid("终端状态无效")
	ErrTerminalNoAvailableIP = errs.Conflict("分组内没有可用 IP")
	ErrTerminalMoveRequired  = errs.Invalid("必须选择终端与目标分组")
	ErrTerminalSuperConflict = errs.Conflict("该配置已启用超管机")
	ErrTerminalSuperRequired = errs.Conflict("该终端不是超管机")
	ErrTerminalOfflineNeeded = errs.Conflict("终端必须处于离线状态")
)

var terminalAllocMu sync.Mutex

type TerminalService struct {
	Store         store.Store
	DHCP          DHCPSyncer
	Storage       storage.StorageAgent
	Logger        *slog.Logger
	Now           func() time.Time
	BackupTrigger func(context.Context) error
	Async         bool
	// QuietWindow 是数据盘发布前须保持无写入的时长；为零用默认值。
	QuietWindow time.Duration
	// Place 非空时，克隆操作路由到实际持有克隆的节点（终端记录的放置），在线统计扩到所有存活节点；为 nil 走单节点路径。
	Place *place.Router
}

// hostFor 返回服务该终端、持有其克隆的 agent。
func (s TerminalService) hostFor(ctx context.Context, t domain.Terminal) storage.ClientHostAgent {
	if s.Place == nil {
		return s.Storage
	}
	return s.Place.ForTerminal(ctx, t).Agent
}

// hosts 列出可能持有客户机的 agent：无放置时只有本机，有放置时为本机加所有心跳新鲜的远端。
func (s TerminalService) hosts(ctx context.Context) []place.Placed {
	if s.Place == nil {
		return []place.Placed{{Agent: s.Storage, Healthy: true}}
	}
	return s.Place.AllHosts(ctx)
}

// activeMACsAllHosts 合并所有 host 的活动会话。任一 host 失败即整体失败：不应答节点上的会话
// 不等于不存在；彻底失联的节点心跳过期后会自行退出统计。
func (s TerminalService) activeMACsAllHosts(ctx context.Context) ([]string, error) {
	return activeMACsOnHosts(ctx, s.hosts(ctx))
}

// activeMACsOnHosts 用调用方预先解析的主机列表查询活动会话，避免在数据库事务内再查库。
func activeMACsOnHosts(ctx context.Context, hosts []place.Placed) ([]string, error) {
	var all []string
	for _, h := range hosts {
		if h.Agent == nil {
			continue
		}
		macs, err := h.Agent.ActiveClientMACs(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, macs...)
	}
	return all, nil
}

type TerminalListResult struct {
	Items []domain.Terminal `json:"items"`
	Total int               `json:"total"`
}

type TerminalRequest struct {
	MAC     string               `json:"mac"`
	IP      string               `json:"ip"`
	GroupID string               `json:"group_id"`
	Name    string               `json:"name"`
	IsSuper bool                 `json:"is_super"`
	State   domain.TerminalState `json:"state"`
	// ConfirmOffline 用于已绑定外部系统盘的客户机改 MAC：必须由管理员确认原机器已关机，
	// 否则旧机器仍持有同一块盘的 iSCSI 会话，新 MAC 又能启动同一块盘。
	ConfirmOffline bool `json:"confirm_offline"`
}

type MoveTerminalsRequest struct {
	TerminalIDs []string `json:"terminal_ids"`
	GroupID     string   `json:"group_id"`
	// ConfirmOffline 表示管理员已确认这些外部客户机处于关机状态。外部分组不可观测，
	// 移动会改地址；没有确认就不能把它当成已关机。
	ConfirmOffline bool `json:"confirm_offline"`
}

type MoveTerminalsResult struct {
	Moved int               `json:"moved"`
	Items []domain.Terminal `json:"items"`
}

// SuperStopDiskRequest 指定超管机停机时某块数据盘存成的还原点名；未列出或名字为空的盘直接丢弃会话。
type SuperStopDiskRequest struct {
	DiskID        string `json:"disk_id"`
	ReductionName string `json:"reduction_name"`
}

type SuperStopRequest struct {
	ReductionName string                 `json:"reduction_name"`
	DataDisks     []SuperStopDiskRequest `json:"data_disks,omitempty"`
}

type SuperStopResult struct {
	TaskID         string             `json:"task_id"`
	Reduction      *domain.Reduction  `json:"reduction,omitempty"`
	DataReductions []domain.Reduction `json:"data_reductions,omitempty"`
}

// superStopDisk 是停机时解析出的一块数据盘：分组盘、导出的 LUN、要存成的还原点。
type superStopDisk struct {
	disk        domain.GroupDisk
	config      domain.Config
	lun         int
	name        string // 快照名，"@..."
	displayName string
}

type TerminalSuperConflict struct {
	ConfigID   string
	TerminalID string
	MAC        string
}

func (e TerminalSuperConflict) Error() string {
	if e.MAC != "" {
		return fmt.Sprintf("配置 %s 已有超管机 %s（%s）在用；先让它停机存盘或取消超管，再设置这台", e.ConfigID, e.TerminalID, e.MAC)
	}
	return ErrTerminalSuperConflict.Error()
}

func (e TerminalSuperConflict) Is(target error) bool {
	return target == ErrTerminalSuperConflict || target == errs.ErrConflict
}

func (s TerminalService) List(ctx context.Context, groupID string) (TerminalListResult, error) {
	items, err := s.Store.Terminals().List(ctx)
	if err != nil {
		return TerminalListResult{}, err
	}
	groupID = strings.TrimSpace(groupID)
	out := make([]domain.Terminal, 0, len(items))
	for _, item := range items {
		if groupID == "" || item.GroupID == groupID {
			out = append(out, item)
		}
	}
	if out == nil {
		out = []domain.Terminal{}
	}
	return TerminalListResult{Items: out, Total: len(out)}, nil
}

func (s TerminalService) Get(ctx context.Context, id string) (domain.Terminal, error) {
	return s.Store.Terminals().Get(ctx, id)
}

func (s TerminalService) Create(ctx context.Context, req TerminalRequest) (domain.Terminal, error) {
	terminalAllocMu.Lock()
	defer terminalAllocMu.Unlock()

	terminal, err := terminalFromRequest(domain.Terminal{}, req)
	if err != nil {
		return domain.Terminal{}, err
	}
	terminal.ID = "terminal-" + terminal.MAC
	// 注册与分组网络修改共用分组锁：锁内重新读取分组与成员后再分配地址、校验容量。
	var created domain.Terminal
	if err := s.Store.Tx(ctx, func(tx store.Store) error {
		if err := tx.LockGroup(ctx, terminal.GroupID); err != nil {
			return err
		}
		group, err := tx.Groups().Get(ctx, terminal.GroupID)
		if err != nil {
			return err
		}
		if terminal.IP == "" {
			ip, err := s.allocateIPOn(ctx, tx, terminal.GroupID)
			if err != nil {
				return err
			}
			terminal.IP = ip
		}
		if err := s.validateTerminalOn(ctx, tx, terminal, ""); err != nil {
			return err
		}
		if group.BootMode == domain.GroupBootModeExternal {
			// 外部系统盘的运行状态在本机不可观测；超管机、本地身份层等能力都不适用。
			if terminal.IsSuper {
				return errs.Invalid("外部 iSCSI 分组不支持超管机")
			}
			terminal.State = domain.TerminalStateUnknown
		}
		if terminal.IsSuper {
			if err := EnsureSuperAvailable(ctx, tx, terminal); err != nil {
				return err
			}
		}
		if err := tx.Terminals().Create(ctx, terminal); err != nil {
			return err
		}
		created = terminal
		return nil
	}); err != nil {
		return domain.Terminal{}, err
	}
	if err := syncDHCP(ctx, s.Store, s.DHCP, s.Logger); err != nil {
		return domain.Terminal{}, err
	}
	return created, nil
}

func (s TerminalService) Update(ctx context.Context, id string, req TerminalRequest) (domain.Terminal, error) {
	terminalAllocMu.Lock()
	defer terminalAllocMu.Unlock()

	current, err := s.Store.Terminals().Get(ctx, id)
	if err != nil {
		return domain.Terminal{}, err
	}
	if err := ensureNoInstallation(ctx, s.Store, current.MAC); err != nil {
		return domain.Terminal{}, err
	}
	terminal, err := terminalFromRequest(current, req)
	if err != nil {
		return domain.Terminal{}, err
	}
	// 本地镜像与外部 iSCSI 的系统盘来源完全不同，客户机不能跨这两种分组移动。
	currentGroup, err := s.Store.Groups().Get(ctx, current.GroupID)
	if err != nil {
		return domain.Terminal{}, err
	}
	targetGroup, err := s.Store.Groups().Get(ctx, terminal.GroupID)
	if err != nil {
		return domain.Terminal{}, err
	}
	if bootModeOf(currentGroup) != bootModeOf(targetGroup) {
		return domain.Terminal{}, ErrGroupCrossBootMode
	}
	if targetGroup.BootMode == domain.GroupBootModeExternal {
		if terminal.IsSuper {
			return domain.Terminal{}, errs.Invalid("外部 iSCSI 分组不支持超管机")
		}
		// 状态不可观测，编辑后仍保持未知，不因表单里的离线值断言它关机了。
		terminal.State = domain.TerminalStateUnknown
	}
	if current.IsSuper && terminal.GroupID != current.GroupID {
		return domain.Terminal{}, superModeRefusal(current, "移动客户机到其他分组")
	}
	// 清理所需的主机列表在事务外解析；真正的会话复核与清理放到锁内、全部校验之后。
	identityHosts := s.hosts(ctx)
	// 与启动建盘共用生命周期锁：先持有它再进入数据库事务，避免启动在锁外读到旧配置后
	// 等锁，等清理结束后又按旧配置重新建盘。锁内不再查库的死锁风险由获取顺序保证。
	unlockLifecycle := LockClientLifecycle(current.MAC)
	// 锁外快照只用于尽早失败。单台编辑与分组重编址共用分组锁：先锁全部分组，再锁客户机，
	// 锁内重新读取当前记录、范围与容量，重新计算地址并校验后才写入。
	var beforeUpdate, afterUpdate domain.Terminal
	err = s.Store.Tx(ctx, func(tx store.Store) error {
		allGroups, err := tx.Groups().List(ctx)
		if err != nil {
			return err
		}
		sortedGroups := append([]domain.Group(nil), allGroups...)
		sort.Slice(sortedGroups, func(i, j int) bool { return sortedGroups[i].ID < sortedGroups[j].ID })
		for _, item := range sortedGroups {
			if err := tx.LockGroup(ctx, item.ID); err != nil {
				return err
			}
		}
		if err := tx.LockTerminal(ctx, id); err != nil {
			return err
		}
		locked, err := tx.Terminals().Get(ctx, id)
		if err != nil {
			return err
		}
		// 生命周期锁是按锁外 MAC 取的；身份在等待期间被改过时不能再复用这把锁做清理。
		if locked.MAC != current.MAC {
			return errs.Conflict("客户机 MAC 已在其他操作中修改，请刷新后重试")
		}
		candidate, err := terminalFromRequest(locked, req)
		if err != nil {
			return err
		}
		// 请求里的 MAC / IP / 分组若与锁外快照相同，说明管理员没有改这一项；
		// 锁内期间另一实例可能已重编址或移动，此时保留锁内当前值，而不是把旧快照写回去。
		explicitMAC := storage.NormalizeMAC(req.MAC) != current.MAC
		explicitIP := strings.TrimSpace(req.IP) != "" && strings.TrimSpace(req.IP) != current.IP
		explicitGroup := strings.TrimSpace(req.GroupID) != "" && strings.TrimSpace(req.GroupID) != current.GroupID
		// 身份已经在锁外读取之后被另一实例改过，而请求仍是旧页面的 MAC：不能猜管理员想改哪台机器，
		// 直接要求刷新后重新确认。
		if !explicitMAC && locked.MAC != current.MAC {
			return errs.Conflict("客户机 MAC 已在其他操作中修改，请刷新后重试")
		}
		rebuilt := candidate
		if !explicitMAC {
			rebuilt.MAC = locked.MAC
		}
		if !explicitGroup {
			rebuilt.GroupID = locked.GroupID
		}
		if !explicitIP {
			rebuilt.IP = locked.IP // 未指定地址：先保留当前值，下面按目标范围决定是否分配
		}
		lockedGroup, err := tx.Groups().Get(ctx, locked.GroupID)
		if err != nil {
			return err
		}
		targetLocked, err := tx.Groups().Get(ctx, rebuilt.GroupID)
		if err != nil {
			return err
		}
		// 未显式改地址时，换组或并发重编址都可能让当前地址不再属于目标范围；在锁内重新分配。
		if !explicitIP && ensureTerminalIPInGroup(rebuilt.IP, targetLocked) != nil {
			rebuilt.IP, err = s.allocateIPOn(ctx, tx, rebuilt.GroupID)
			if err != nil {
				return err
			}
		}
		// 显式改地址时，锁内重新核对它仍属于目标分组；范围已变则要求刷新重试。
		if explicitIP {
			if err := ensureTerminalIPInGroup(rebuilt.IP, targetLocked); err != nil {
				return errs.Conflict("目标地址已不在该分组当前范围内，请刷新后重试")
			}
		}
		if bootModeOf(lockedGroup) != bootModeOf(targetLocked) {
			return ErrGroupCrossBootMode
		}
		if targetLocked.BootMode == domain.GroupBootModeExternal {
			if rebuilt.IsSuper {
				return errs.Invalid("外部 iSCSI 分组不支持超管机")
			}
			rebuilt.State = domain.TerminalStateUnknown
		}
		if locked.IsSuper && rebuilt.GroupID != locked.GroupID {
			return superModeRefusal(locked, "移动客户机到其他分组")
		}
		if err := s.validateTerminalOn(ctx, tx, rebuilt, id); err != nil {
			return err
		}
		if err := refuseAddressChangeWhileRunning(locked, rebuilt.IP, rebuilt.GroupID); err != nil {
			return err
		}
		if rebuilt.IsSuper {
			if err := EnsureSuperAvailable(ctx, tx, rebuilt); err != nil {
				return err
			}
		}
		macChanged := locked.MAC != rebuilt.MAC
		// 本地客户机改 MAC 仍要先通过身份层前置条件；锁内用当前状态复查在线与 PE。
		if macChanged && lockedGroup.BootMode != domain.GroupBootModeExternal {
			if locked.State == domain.TerminalStateOnline {
				return errs.Conflict(fmt.Sprintf("请先关闭客户机「%s」（%s），再修改 MAC", locked.Name, locked.MAC))
			}
			if session, err := tx.PESessions().ActiveByTerminal(ctx, id); err == nil {
				return errs.Conflict(fmt.Sprintf("请先完成客户机「%s」（%s）的 WinPE 任务「%s」，再修改 MAC", locked.Name, locked.MAC, session.TaskID))
			} else if !errs.IsNotFound(err) {
				return err
			}
		}
		if macChanged {
			bound, err := externalDiskBound(ctx, tx, id)
			if err != nil {
				return err
			}
			if bound && !req.ConfirmOffline {
				return errs.Invalid("该客户机已绑定外部系统盘；请先关闭原客户机并确认已关机，再修改 MAC")
			}
		}
		addressChanged := locked.IP != rebuilt.IP || locked.GroupID != rebuilt.GroupID
		// 外部分组的在线状态不可观测（unknown），不能当成已关机；改地址会断开运行中机器的 iSCSI 会话。
		if addressChanged && (lockedGroup.BootMode == domain.GroupBootModeExternal || targetLocked.BootMode == domain.GroupBootModeExternal) && !req.ConfirmOffline {
			return errs.Invalid("该客户机在外部 iSCSI 分组，运行状态不可观测；请先确认客户机已关机，再修改 IP 或分组")
		}
		// 超管状态若被其他实例改过，请求依据已过期，先拒绝，避免后续按错误状态执行清理。
		if locked.IsSuper != current.IsSuper {
			return errs.Conflict("客户机超管状态已在其他操作中修改，请刷新后重试")
		}
		// 所有可预见的拒绝条件通过后，先完成身份层与超管的纯预检，再执行任何破坏性清理。
		localMACChange := macChanged && lockedGroup.BootMode != domain.GroupBootModeExternal
		cleanupIdentity := false
		if localMACChange {
			hasIdentity, err := s.preflightIdentityCleanupOn(ctx, tx, locked, "修改 MAC", identityHosts)
			if err != nil {
				return err
			}
			cleanupIdentity = hasIdentity
		}
		needSuper := s.Storage != nil && locked.IsSuper != rebuilt.IsSuper
		var superLive []string
		if needSuper {
			// 生命周期锁内重新查询活动会话：采样之后客户机可能已连上 iSCSI。
			live, err := activeMACsOnHosts(ctx, identityHosts)
			if err != nil {
				return err
			}
			superLive = live
			if err := superSwitchRefusal(locked, rebuilt.IsSuper, superLive); err != nil {
				return err
			}
		}
		// 预检全部通过后才动存储：身份层删除在前，超管盘丢弃在后。
		if cleanupIdentity {
			if err := s.applyIdentityCleanup(ctx, locked, "修改 MAC", identityHosts); err != nil {
				return err
			}
		}
		if needSuper {
			if err := s.prepareSuperSwitchOn(ctx, locked, rebuilt.IsSuper, superLive); err != nil {
				return err
			}
		}
		// 任何配置编辑都推进版本；启动建盘前的行锁核对据此拒绝旧配置。
		rebuilt.ConfigVersion = locked.ConfigVersion + 1
		if err := tx.Terminals().Update(ctx, rebuilt); err != nil {
			return err
		}
		beforeUpdate, afterUpdate = locked, rebuilt
		return nil
	})
	unlockLifecycle()
	if err != nil {
		return domain.Terminal{}, err
	}
	// 只改 MAC 时旧 MAC 仍租着这个地址，dnsmasq 不会把它发给新 MAC，同样要释放。
	if beforeUpdate.IP != "" && (beforeUpdate.IP != afterUpdate.IP || beforeUpdate.MAC != afterUpdate.MAC) {
		releaseLease(ctx, s.DHCP, s.Logger, beforeUpdate.IP, beforeUpdate.MAC)
	}
	if err := syncDHCP(ctx, s.Store, s.DHCP, s.Logger); err != nil {
		return domain.Terminal{}, err
	}
	return afterUpdate, nil
}

func (s TerminalService) prepareIdentityCleanup(ctx context.Context, terminal domain.Terminal, operation string) error {
	return s.prepareIdentityCleanupOn(ctx, s.Store, terminal, operation, s.hosts(ctx))
}

// prepareIdentityCleanupOn 在调用方事务内完成身份层检查与删除；hosts 必须在事务外解析。
func (s TerminalService) prepareIdentityCleanupOn(ctx context.Context, st store.Store, terminal domain.Terminal, operation string, hosts []place.Placed) error {
	hasIdentity, err := s.preflightIdentityCleanupOn(ctx, st, terminal, operation, hosts)
	if err != nil {
		return err
	}
	if !hasIdentity {
		return nil
	}
	return s.applyIdentityCleanup(ctx, terminal, operation, hosts)
}

// preflightIdentityCleanupOn 只检查身份层约束，不触碰存储。调用方先跑它，
// 确认所有预检通过后再执行其它破坏性清理。
func (s TerminalService) preflightIdentityCleanupOn(ctx context.Context, st store.Store, terminal domain.Terminal, operation string, hosts []place.Placed) (bool, error) {
	if terminal.State == domain.TerminalStateOnline {
		return false, errs.Conflict(fmt.Sprintf("请先关闭客户机「%s」（%s），再%s", terminal.Name, terminal.MAC, operation))
	}
	if session, err := st.PESessions().ActiveByTerminal(ctx, terminal.ID); err == nil {
		return false, errs.Conflict(fmt.Sprintf("请先完成客户机「%s」（%s）的 WinPE 任务「%s」，再%s", terminal.Name, terminal.MAC, session.TaskID, operation))
	} else if !errs.IsNotFound(err) {
		return false, err
	}
	identity, err := st.TerminalIdentities().Get(ctx, terminal.ID)
	if errs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	refusal := func(node, cause string) error {
		if node == "" {
			node = "本机"
		}
		return errs.Conflict(fmt.Sprintf("请先确认客户机「%s」（%s）在节点「%s」的旧身份层已清理，再%s：%s", terminal.Name, terminal.MAC, node, operation, cause))
	}
	if s.Place != nil {
		available := map[string]bool{}
		for _, h := range hosts {
			available[h.ServerID] = h.Healthy
		}
		servers, err := st.Servers().List(ctx)
		if err != nil {
			return false, err
		}
		for _, node := range servers {
			if node.Role != domain.ServerRoleControl && !available[node.ID] {
				return false, refusal(node.ID, "该存储节点未在线，无法确认旧身份层")
			}
		}
		if identity.LayerServerID != "" && !available[identity.LayerServerID] {
			return false, refusal(identity.LayerServerID, "原身份层节点无法访问，请恢复该节点后重试")
		}
	}
	for _, h := range hosts {
		if _, ok := h.Agent.(storage.IdentityHostAgent); !ok {
			return false, refusal(h.ServerID, "该节点不支持身份层清理")
		}
	}
	return true, nil
}

// applyIdentityCleanup 执行已经通过预检的身份层删除。DeleteIdentityLayer 可重复调用。
func (s TerminalService) applyIdentityCleanup(ctx context.Context, terminal domain.Terminal, operation string, hosts []place.Placed) error {
	refusal := func(node, cause string) error {
		if node == "" {
			node = "本机"
		}
		return errs.Conflict(fmt.Sprintf("清理客户机「%s」（%s）在节点「%s」的旧身份层失败（%s）：%s", terminal.Name, terminal.MAC, node, operation, cause))
	}
	for _, h := range hosts {
		host, ok := h.Agent.(storage.IdentityHostAgent)
		if !ok {
			return refusal(h.ServerID, "该节点不支持身份层清理")
		}
		if err := host.DeleteIdentityLayer(ctx, terminal.MAC); err != nil {
			return refusal(h.ServerID, zfs.OperatorMessage(err))
		}
	}
	return nil
}

// releaseLease 通知 dnsmasq 某地址已易主，尽力而为：dhcp_release 不论是否送达都返回 0，
// 没装 dnsmasq-utils 的节点根本没有该命令。清理失败只会让地址暂时显示不对，不能因此让删除或移动失败。
func releaseLease(ctx context.Context, syncer DHCPSyncer, logger *slog.Logger, ip, mac string) {
	if syncer == nil || strings.TrimSpace(ip) == "" || strings.TrimSpace(mac) == "" {
		return
	}
	if err := syncer.ReleaseLease(ctx, ip, mac); err != nil && logger != nil {
		logger.Warn("could not release the DHCP lease on an address that changed hands; the machine that takes it next may be served a different address until the lease expires",
			"ip", ip, "mac", mac, "error", err)
	}
}

// refuseAddressChangeWhileRunning 拒绝修改运行中机器的地址或分组。改的当下不会出错（机器持有租约），
// 但续租时 dnsmasq 拒绝旧地址，IP 一变运行中系统的 iSCSI 会话就断，故障数小时后才出现且像存储问题。
// 「运行中」指有 iSCSI 会话，机器真正关机后由对账解除。其它字段仍可修改。
func refuseAddressChangeWhileRunning(current domain.Terminal, newIP, newGroupID string) error {
	if current.State != domain.TerminalStateOnline {
		return nil
	}
	if newIP == current.IP && newGroupID == current.GroupID {
		return nil
	}
	return TerminalRunningAddressChange{Name: current.Name, MAC: current.MAC}
}

// TerminalRunningAddressChange 是 refuseAddressChangeWhileRunning 给操作者的拒绝信息。
type TerminalRunningAddressChange struct {
	Name string
	MAC  string
}

func (e TerminalRunningAddressChange) Error() string {
	who := e.Name
	if who == "" {
		who = e.MAC
	}
	return fmt.Sprintf("%s 正在运行，不能改它的 IP 或分组：地址会在租约续期时变，届时这台机器会掉线重启。请先关机再改", who)
}

func (e TerminalRunningAddressChange) Is(target error) bool { return target == errs.ErrConflict }

// TerminalRunningSuperChange 拒绝在运行中的机器上切换超管。超管标志下次开机才生效，运行中切换会让
// 控制台与机器实际不符：新设超管的仍在临时盘上、下次开机即丢；新取消的仍在写超管盘，
// 而按标志判断的「每配置一台超管机」会放第二台启动。
type TerminalRunningSuperChange struct {
	Name   string
	MAC    string
	Enable bool
}

func (e TerminalRunningSuperChange) Error() string {
	who := e.Name
	if who == "" {
		who = e.MAC
	}
	if e.Enable {
		return fmt.Sprintf("%s 运行中，请先关机再设为超管", who)
	}
	return fmt.Sprintf("%s 运行中，请先关机再取消超管", who)
}

func (e TerminalRunningSuperChange) Is(target error) bool { return target == errs.ErrConflict }

func (s TerminalService) allocateIP(ctx context.Context, groupID string) (string, error) {
	return s.allocateIPOn(ctx, s.Store, groupID)
}

func (s TerminalService) allocateIPOn(ctx context.Context, st store.Store, groupID string) (string, error) {
	group, err := st.Groups().Get(ctx, groupID)
	if err != nil {
		return "", err
	}
	terminals, err := st.Terminals().List(ctx)
	if err != nil {
		return "", err
	}
	occupied := map[uint32]bool{}
	for _, terminal := range terminals {
		ip, err := parseTerminalIP(terminal.IP)
		if err != nil {
			return "", err
		}
		occupied[ipv4Uint32(ip)] = true
	}
	installations, err := st.InstallSessions().List(ctx)
	if err != nil {
		return "", err
	}
	for _, v := range installations {
		if v.Active() {
			if ip, e := parseTerminalIP(v.IP); e == nil {
				occupied[ipv4Uint32(ip)] = true
			}
		}
	}
	reserveClusterAddrs(ctx, st, occupied)
	return allocateIPFromGroup(group, occupied)
}

// externalDiskBound 判断客户机是否登记了外部系统盘绑定。查询失败不能当成未绑定：
// 那样会在真正绑定时跳过关机确认。ErrNotFound 才是确定的未绑定。
func externalDiskBound(ctx context.Context, st store.Store, terminalID string) (bool, error) {
	_, err := st.ExternalISCSIDisks().GetByTerminal(ctx, terminalID)
	if errs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s TerminalService) Delete(ctx context.Context, id string, confirmOffline bool) error {
	terminal, err := s.Store.Terminals().Get(ctx, id)
	if err != nil {
		return err
	}
	if err := ensureNoInstallation(ctx, s.Store, terminal.MAC); err != nil {
		return err
	}
	group, err := s.Store.Groups().Get(ctx, terminal.GroupID)
	if err != nil {
		return err
	}
	// 外部分组没有本地身份层，也不应对本地存储发任何操作：只删 NexBoot 的登记。
	external := group.BootMode == domain.GroupBootModeExternal
	if external && !confirmOffline {
		// 删除会级联释放绑定的唯一坐标；旧机器若仍在运行，同一坐标可被分给另一台机器同时写盘。
		// 绑定检查与删除必须在同一把客户机锁下完成，期间不允许新的绑定写入。
		if err := s.Store.Tx(ctx, func(tx store.Store) error {
			if err := tx.LockTerminal(ctx, terminal.ID); err != nil {
				return err
			}
			bound, err := externalDiskBound(ctx, tx, terminal.ID)
			if err != nil {
				return err
			}
			if bound {
				return errs.Invalid("该客户机仍绑定外部系统盘；请先关闭客户机并确认已关机，再删除")
			}
			if _, err := tx.TerminalIdentities().Get(ctx, terminal.ID); err == nil {
				if err := tx.TerminalIdentities().Delete(ctx, terminal.ID); err != nil {
					return err
				}
			} else if !errs.IsNotFound(err) {
				return err
			}
			return tx.Terminals().Delete(ctx, terminal.ID)
		}); err != nil {
			return err
		}
		releaseLease(ctx, s.DHCP, s.Logger, terminal.IP, terminal.MAC)
		return syncDHCP(ctx, s.Store, s.DHCP, s.Logger)
	}
	// 身份层与克隆清理、终端删除放在同一个客户机行锁事务里，并与启动建盘共用生命周期锁。
	// 旧启动要么在删除前完成、要么在看到终端已删除/版本变化后放弃，不能插在清理与提交之间。
	identityHosts := s.hosts(ctx)
	var host storage.ClientHostAgent
	if s.Storage != nil && !external {
		host = s.hostFor(ctx, terminal)
	}
	unlockLifecycle := LockClientLifecycle(terminal.MAC)
	defer unlockLifecycle()
	if err := s.Store.Tx(ctx, func(tx store.Store) error {
		if err := tx.LockTerminal(ctx, id); err != nil {
			return err
		}
		locked, err := tx.Terminals().Get(ctx, id)
		if err != nil {
			return err
		}
		if locked.MAC != terminal.MAC {
			return errs.Conflict("客户机 MAC 已在其他操作中修改，请刷新后重试")
		}
		if !external {
			if err := s.prepareIdentityCleanupOn(ctx, tx, locked, "删除客户机", identityHosts); err != nil {
				return err
			}
			// 立即回收克隆而不等离线回收器：删除终端是明确意图，克隆不删会挡住配置合并和镜像删除。
			if host != nil {
				if err := host.CleanupClientClones(ctx, locked.MAC, nil); err != nil {
					return err
				}
				if locked.IsSuper {
					if _, err := host.SuperStop(ctx, storage.SuperStopReq{MAC: locked.MAC}); err != nil {
						return err
					}
				}
			}
		}
		if _, err := tx.TerminalIdentities().Get(ctx, id); err == nil {
			if err := tx.TerminalIdentities().Delete(ctx, id); err != nil {
				return err
			}
		} else if !errs.IsNotFound(err) {
			return err
		}
		// client_clones 行通过 ON DELETE CASCADE 随终端删除。
		return tx.Terminals().Delete(ctx, id)
	}); err != nil {
		return err
	}
	releaseLease(ctx, s.DHCP, s.Logger, terminal.IP, terminal.MAC)
	return syncDHCP(ctx, s.Store, s.DHCP, s.Logger)
}

func (s TerminalService) Heartbeat(ctx context.Context, mac string) (domain.Terminal, error) {
	normalized, err := normalizeTerminalMAC(mac)
	if err != nil {
		return domain.Terminal{}, err
	}
	terminal, err := s.Store.Terminals().GetByMAC(ctx, normalized)
	if err != nil {
		return domain.Terminal{}, err
	}
	// 外部分组的在线状态靠外部存储，NexBoot 无法观测；不因心跳断言在线。
	// 分组查询失败也不能继续：那会把观测不到误写成在线，宁可返回错误让调用方重试。
	g, err := s.Store.Groups().Get(ctx, terminal.GroupID)
	if err != nil {
		return domain.Terminal{}, err
	}
	if g.BootMode == domain.GroupBootModeExternal {
		return terminal, nil
	}
	now := s.now()
	if terminal.State != domain.TerminalStateOnline {
		terminal.OnlineSince = &now
	}
	terminal.LastHeartbeatAt = &now
	terminal.OfflineAt = nil
	terminal.State = domain.TerminalStateOnline
	if err := s.Store.Terminals().UpdatePresence(ctx, terminal); err != nil {
		return domain.Terminal{}, err
	}
	return terminal, nil
}

func (s TerminalService) SweepOffline(ctx context.Context, timeout time.Duration) (int, error) {
	now := s.now()
	terminals, err := s.Store.Terminals().List(ctx)
	if err != nil {
		return 0, err
	}
	external, err := ExternalGroupIDs(ctx, s.Store)
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, terminal := range terminals {
		if external[terminal.GroupID] {
			continue // 本机看不到外部会话，不能据此断言离线
		}
		if terminal.State != domain.TerminalStateOnline {
			continue
		}
		if terminal.LastHeartbeatAt != nil && now.Sub(*terminal.LastHeartbeatAt) <= timeout {
			continue
		}
		terminal.State = domain.TerminalStateOffline
		terminal.OfflineAt = &now
		if err := s.Store.Terminals().UpdatePresence(ctx, terminal); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

func (s TerminalService) RunOfflineSweeper(ctx context.Context, interval, timeout time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.SweepOffline(ctx, timeout); err != nil && s.Logger != nil {
				s.Logger.Error("terminal offline sweep failed", "error", err)
			}
		}
	}
}

// offlineConfirmations 是标记离线前须连续无会话的扫描次数。会话拆除时 LIO 的 dynamic_sessions
// 会短暂在空与非空间抖动，所以单次空读不可信；上线仍立即生效。
const offlineConfirmations = 2

// ReconcileOnline 以 iSCSI 会话为准更新终端在线状态：客户机持有存储节点上的活动会话即在线，
// 不需要客户机内心跳代理（无盘客户机开机后必然保持系统盘会话）。返回状态变化的终端数。
// offlineMisses 跨轮记录每 MAC 连续空扫次数（归 RunOnlineReconciler 所有），不能为 nil。
// 会话查询出错时返回错误，调用方跳过本轮，不能把所有人标离线。
func (s TerminalService) ReconcileOnline(ctx context.Context, offlineMisses map[string]int) (int, error) {
	macs, err := s.activeMACsAllHosts(ctx)
	if err != nil {
		return 0, err
	}
	online := make(map[string]struct{}, len(macs))
	for _, mac := range macs {
		online[storage.NormalizeMAC(mac)] = struct{}{}
	}
	terminals, err := s.Store.Terminals().List(ctx)
	if err != nil {
		return 0, err
	}
	external, err := ExternalGroupIDs(ctx, s.Store)
	if err != nil {
		return 0, err
	}
	now := s.now()
	changed := 0
	for _, terminal := range terminals {
		key := storage.NormalizeMAC(terminal.MAC)
		if external[terminal.GroupID] {
			delete(offlineMisses, key) // 外部客户机的在线状态在本机不可观测
			continue
		}
		_, hasSession := online[key]
		if hasSession {
			delete(offlineMisses, key) // 有活动会话即取消待离线计数
			if terminal.State != domain.TerminalStateOnline {
				terminal.OnlineSince = &now
				terminal.LastHeartbeatAt = &now
				terminal.OfflineAt = nil
				terminal.State = domain.TerminalStateOnline
				if err := s.Store.Terminals().UpdatePresence(ctx, terminal); err != nil {
					return changed, err
				}
				changed++
			}
			continue
		}
		if terminal.State != domain.TerminalStateOnline {
			delete(offlineMisses, key) // 已离线，无需确认
			continue
		}
		// 在线但无会话：对抖动的空读去抖。
		offlineMisses[key]++
		if offlineMisses[key] < offlineConfirmations {
			continue
		}
		delete(offlineMisses, key)
		terminal.OfflineAt = &now
		terminal.State = domain.TerminalStateOffline
		if err := s.Store.Terminals().UpdatePresence(ctx, terminal); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

// RunOnlineReconciler 定期按 iSCSI 会话对账在线状态。存储节点报不出会话（如 LIO/targetcli 不可用）时跳过本轮，状态不动。
func (s TerminalService) RunOnlineReconciler(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	offlineMisses := map[string]int{} // 每 MAC 连续空扫计数
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.ReconcileOnline(ctx, offlineMisses); err != nil && s.Logger != nil {
				s.Logger.Error("terminal online reconcile skipped", "error", err)
			}
		}
	}
}

func (s TerminalService) Move(ctx context.Context, req MoveTerminalsRequest) (MoveTerminalsResult, error) {
	terminalAllocMu.Lock()
	defer terminalAllocMu.Unlock()

	targetID := strings.TrimSpace(req.GroupID)
	ids := uniqueStrings(req.TerminalIDs)
	if targetID == "" || len(ids) == 0 {
		return MoveTerminalsResult{}, ErrTerminalMoveRequired
	}
	if _, err := s.Store.Groups().Get(ctx, targetID); err != nil {
		return MoveTerminalsResult{}, err
	}
	allTerminals, err := s.Store.Terminals().List(ctx)
	if err != nil {
		return MoveTerminalsResult{}, err
	}
	terminalsByID := map[string]domain.Terminal{}
	moveSet := map[string]bool{}
	for _, id := range ids {
		moveSet[id] = true
	}
	for _, terminal := range allTerminals {
		terminalsByID[terminal.ID] = terminal
	}
	for _, id := range ids {
		if terminal, ok := terminalsByID[id]; ok {
			if err := ensureNoInstallation(ctx, s.Store, terminal.MAC); err != nil {
				return MoveTerminalsResult{}, err
			}
		}
	}
	for _, id := range ids {
		if terminal, ok := terminalsByID[id]; ok && terminal.IsSuper && terminal.GroupID != targetID {
			return MoveTerminalsResult{}, superModeRefusal(terminal, "移动客户机到其他分组")
		}
	}
	clones, err := s.Store.ClientClones().List(ctx)
	if err != nil {
		return MoveTerminalsResult{}, err
	}
	// 在事务外解析每台客户机所在的存储节点；放置路由可能查库，不能占着事务连接等它。
	agents := make(map[string]storage.ClientHostAgent, len(ids))
	for _, id := range ids {
		if terminal, ok := terminalsByID[id]; ok {
			agents[id] = s.hostFor(ctx, terminal)
		}
	}

	// 事务内先锁目标分组，再按固定顺序锁住所有客户机，重新读取范围、成员和状态。
	// 只写 group_id 与 ip，绝不用事务外的整行快照覆盖并发修改（尤其是 MAC）。
	sortedIDs := append([]string(nil), ids...)
	sort.Strings(sortedIDs)
	moved := make([]domain.Terminal, 0, len(ids))
	type movedLease struct{ oldIP, mac string }
	var releases []movedLease
	type movePlan struct {
		terminal domain.Terminal
		newIP    string
	}
	if err := s.Store.Tx(ctx, func(tx store.Store) error {
		if err := tx.LockGroup(ctx, targetID); err != nil {
			return err
		}
		lockedTarget, err := tx.Groups().Get(ctx, targetID)
		if err != nil {
			return err
		}
		for _, id := range sortedIDs {
			if err := tx.LockTerminal(ctx, id); err != nil {
				return err
			}
		}
		current, err := tx.Terminals().List(ctx)
		if err != nil {
			return err
		}
		byID := make(map[string]domain.Terminal, len(current))
		occupied := map[uint32]bool{}
		targetCount := 0
		for _, terminal := range current {
			byID[terminal.ID] = terminal
			if terminal.GroupID == targetID {
				targetCount++
			}
			// 每个分组有自己的 IP 段；已在目标段内的保留原地址，来回移动不能给机房重新编号。
			if moveSet[terminal.ID] && ensureTerminalIPInGroup(terminal.IP, lockedTarget) != nil {
				continue // 旧地址随移动释放
			}
			ip, err := parseTerminalIP(terminal.IP)
			if err != nil {
				return err
			}
			occupied[ipv4Uint32(ip)] = true
		}
		reserveClusterAddrs(ctx, tx, occupied)
		plans := make([]movePlan, 0, len(sortedIDs))
		for _, id := range sortedIDs {
			terminal, ok := byID[id]
			if !ok {
				return fmt.Errorf("terminal %s: %w", id, errs.ErrNotFound)
			}
			sourceGroup, err := tx.Groups().Get(ctx, terminal.GroupID)
			if err != nil {
				return err
			}
			if bootModeOf(sourceGroup) != bootModeOf(lockedTarget) {
				return ErrGroupCrossBootMode
			}
			if terminal.IsSuper && terminal.GroupID != targetID {
				return superModeRefusal(terminal, "移动客户机到其他分组")
			}
			if err := ensureNoInstallation(ctx, tx, terminal.MAC); err != nil {
				return err
			}
			newIP := terminal.IP
			if ensureTerminalIPInGroup(terminal.IP, lockedTarget) != nil {
				if newIP, err = allocateIPFromGroup(lockedTarget, occupied); err != nil {
					return err
				}
			}
			// 换组会换地址，运行中的机器不能换；批量里混进一台开着的，事后难以分辨是哪台。
			if err := refuseAddressChangeWhileRunning(terminal, newIP, targetID); err != nil {
				return err
			}
			// 外部分组的在线状态不可观测；移动会重新分配地址，必须先确认这些客户机已关机。
			if terminal.GroupID != targetID && !req.ConfirmOffline &&
				(sourceGroup.BootMode == domain.GroupBootModeExternal || lockedTarget.BootMode == domain.GroupBootModeExternal) {
				return errs.Invalid("外部分组的客户机状态不可观测；请先确认这些客户机已关机，再移动分组")
			}
			ip, err := parseTerminalIP(newIP)
			if err != nil {
				return err
			}
			occupied[ipv4Uint32(ip)] = true
			if terminal.GroupID != targetID {
				targetCount++
			}
			plans = append(plans, movePlan{terminal: terminal, newIP: newIP})
		}
		// 所有可预见的拒绝条件（运行中、容量、启动方式、外部确认）都通过后才允许清理存储。
		if targetCount > lockedTarget.ClientMax {
			return ErrTerminalGroupFull
		}
		if s.Storage != nil && lockedTarget.BootMode != domain.GroupBootModeExternal {
			// 先验证全部计划的路由快照，再开始任何清理：后一台快照失效时，
			// 不能留下前一台已被清理、整个请求却回滚的部分副作用。
			for _, plan := range plans {
				if plan.terminal.GroupID == targetID {
					continue
				}
				// 清理用的存储节点来自事务外快照。客户机若在快照之后才出现，或其落点已变化，
				// 这个快照不可信：拒绝并要求刷新，而不是拿空节点调用存储。
				snapshot, ok := terminalsByID[plan.terminal.ID]
				if !ok || agents[plan.terminal.ID] == nil || !sameServerID(snapshot.StorageServerID, plan.terminal.StorageServerID) {
					return errs.Conflict("客户机「" + plan.terminal.Name + "」在移动期间发生变化，请刷新后重试")
				}
			}
			for _, plan := range plans {
				if plan.terminal.GroupID == targetID {
					continue
				}
				if err := agents[plan.terminal.ID].CleanupClientClones(ctx, plan.terminal.MAC, nil); err != nil {
					return err
				}
			}
		}
		for _, plan := range plans {
			terminal, newIP := plan.terminal, plan.newIP
			updated := terminal
			updated.GroupID, updated.IP = targetID, newIP
			if updated.GroupID != terminal.GroupID || updated.IP != terminal.IP {
				ok, err := tx.Terminals().SetGroupAndIP(ctx, updated)
				if err != nil {
					return err
				}
				if !ok {
					return errs.Conflict("客户机「" + terminal.Name + "」在移动期间发生变化，请刷新后重试")
				}
			}
			moved = append(moved, updated)
			if terminal.IP != newIP {
				releases = append(releases, movedLease{oldIP: terminal.IP, mac: terminal.MAC})
			}
		}
		for _, terminal := range moved {
			for _, clone := range clonesOfMAC(clones, terminal.MAC) {
				if err := tx.ClientClones().Delete(ctx, clone.ID); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return MoveTerminalsResult{}, err
	}
	// 租约等事务提交后再放：事务失败时机器仍用旧地址，不能先把它的租约收走。
	for _, release := range releases {
		releaseLease(ctx, s.DHCP, s.Logger, release.oldIP, release.mac)
	}
	if err := syncDHCP(ctx, s.Store, s.DHCP, s.Logger); err != nil {
		return MoveTerminalsResult{}, err
	}
	return MoveTerminalsResult{Moved: len(moved), Items: moved}, nil
}

// sameServerID 比较两台客户机记录的存储落点，nil 与空串都表示未记录。
func sameServerID(a, b *string) bool {
	as, bs := "", ""
	if a != nil {
		as = *a
	}
	if b != nil {
		bs = *b
	}
	return as == bs
}

// prepareSuperSwitch 是切换超管在改标志之外要做的事，两个按钮和编辑表单共用。
// 运行中拒绝：记录的状态比刚开机滞后一轮统计，以实时会话为准；删正在用的超管盘会让机器蓝屏。
// 真正切换时不保存地丢弃超管盘：取消超管本就如此；设为超管时残留的盘只能是先前丢弃的遗留。
// 在本节点丢弃：超管机位于写入者上，前写入者降级时已丢自己的（quiesceStandby），切换也在写入者上执行。
func (s TerminalService) prepareSuperSwitch(ctx context.Context, current domain.Terminal, enable bool) error {
	if s.Storage == nil || current.IsSuper == enable {
		return nil
	}
	live, err := s.activeMACsAllHosts(ctx)
	if err != nil {
		return err
	}
	return s.prepareSuperSwitchOn(ctx, current, enable, live)
}

// superSwitchRefusal 只做超管切换的前置判断，不触碰存储；供清理前统一校验。
func superSwitchRefusal(current domain.Terminal, enable bool, live []string) error {
	if current.IsSuper == enable {
		return nil
	}
	refusal := TerminalRunningSuperChange{Name: current.Name, MAC: current.MAC, Enable: enable}
	if current.State == domain.TerminalStateOnline {
		return refusal
	}
	mac := storage.NormalizeMAC(current.MAC)
	for _, m := range live {
		if storage.NormalizeMAC(m) == mac {
			return refusal
		}
	}
	return nil
}

// prepareSuperSwitchOn 用调用方在事务外取得的会话快照完成超管切换。
func (s TerminalService) prepareSuperSwitchOn(ctx context.Context, current domain.Terminal, enable bool, live []string) error {
	if s.Storage == nil || current.IsSuper == enable {
		return nil
	}
	if err := superSwitchRefusal(current, enable, live); err != nil {
		return err
	}
	_, err := s.Storage.SuperStop(ctx, storage.SuperStopReq{MAC: current.MAC})
	if err != nil && (errors.Is(err, storage.ErrClientSessionActive) || strings.Contains(err.Error(), storage.ErrClientSessionActive.Error())) {
		// 远端存储的错误跨 HTTP 后只剩文本；两种形式都按同一冲突处理。
		return errs.Conflict("客户机仍有活动的 iSCSI 会话，已保留超管盘；请关机后重试")
	}
	return err
}

func (s TerminalService) EnableSuper(ctx context.Context, id string) (domain.Terminal, error) {
	terminalAllocMu.Lock()
	defer terminalAllocMu.Unlock()

	terminal, err := s.Store.Terminals().Get(ctx, id)
	if err != nil {
		return domain.Terminal{}, err
	}
	if g, err := s.Store.Groups().Get(ctx, terminal.GroupID); err != nil {
		return domain.Terminal{}, err
	} else if g.BootMode == domain.GroupBootModeExternal {
		return domain.Terminal{}, errs.Invalid("外部 iSCSI 分组不支持超管机")
	}
	if err := EnsureSuperAvailable(ctx, s.Store, terminal); err != nil {
		return domain.Terminal{}, err
	}
	return s.setSuper(ctx, terminal, true)
}

func (s TerminalService) DisableSuper(ctx context.Context, id string) (domain.Terminal, error) {
	terminalAllocMu.Lock()
	defer terminalAllocMu.Unlock()

	terminal, err := s.Store.Terminals().Get(ctx, id)
	if err != nil {
		return domain.Terminal{}, err
	}
	return s.setSuper(ctx, terminal, false)
}

// setSuper 与启动建盘共用生命周期锁与配置版本协议：切换超管会改变构建请求，
// 必须在锁内重新读取当前记录、清理后递增版本，旧启动请求会被建盘 fencing 拒绝。
func (s TerminalService) setSuper(ctx context.Context, terminal domain.Terminal, enable bool) (domain.Terminal, error) {
	unlockLifecycle := LockClientLifecycle(terminal.MAC)
	defer unlockLifecycle()
	// 会话快照在事务外解析；清理与提交放在同一个行锁事务里，旧启动要么先完成建盘、
	// 要么在看到新版本后放弃，不能插在清理与提交之间。
	var live []string
	if s.Storage != nil && terminal.IsSuper != enable {
		var err error
		live, err = s.activeMACsAllHosts(ctx)
		if err != nil {
			return domain.Terminal{}, err
		}
	}
	var updated domain.Terminal
	err := s.Store.Tx(ctx, func(tx store.Store) error {
		if err := tx.LockTerminal(ctx, terminal.ID); err != nil {
			return err
		}
		locked, err := tx.Terminals().Get(ctx, terminal.ID)
		if err != nil {
			return err
		}
		if locked.MAC != terminal.MAC || locked.IsSuper != terminal.IsSuper {
			return errs.Conflict("客户机状态已变化，请刷新后重试")
		}
		if err := s.prepareSuperSwitchOn(ctx, locked, enable, live); err != nil {
			return err
		}
		locked.IsSuper = enable
		locked.ConfigVersion++
		if err := tx.Terminals().Update(ctx, locked); err != nil {
			return err
		}
		updated = locked
		return nil
	})
	return updated, err
}

func (s TerminalService) StopSuper(ctx context.Context, id string, req SuperStopRequest) (SuperStopResult, error) {
	terminal, err := s.Store.Terminals().Get(ctx, id)
	if err != nil {
		return SuperStopResult{}, err
	}
	if g, err := s.Store.Groups().Get(ctx, terminal.GroupID); err != nil {
		return SuperStopResult{}, err
	} else if g.BootMode == domain.GroupBootModeExternal {
		return SuperStopResult{}, errs.Invalid("外部 iSCSI 分组不支持超管机")
	}
	if !terminal.IsSuper {
		return SuperStopResult{}, ErrTerminalSuperRequired
	}
	if terminal.State != domain.TerminalStateOffline && !s.Async {
		return SuperStopResult{}, ErrTerminalOfflineNeeded
	}
	group, err := s.Store.Groups().Get(ctx, terminal.GroupID)
	if err != nil {
		return SuperStopResult{}, err
	}
	cfg, err := s.Store.Configs().Get(ctx, group.SystemConfigID)
	if err != nil {
		return SuperStopResult{}, err
	}
	images, err := s.superStopImages(ctx, group, cfg, req.DataDisks)
	if err != nil {
		return SuperStopResult{}, err
	}
	// 在检查名字之前就占住镜像，并一直持有到等关机结束：期间在这些镜像上启动的任何操作都会与保存冲突。
	claim, err := claimImages(ctx, s.Store, domain.TaskTypeSuperStop, images...)
	if err != nil {
		return SuperStopResult{}, err
	}
	defer claim.Drop()
	// 名字为空表示丢弃超管机的修改；否则会成为快照，须遵守与手工建还原点相同的命名规则。
	reductionName, displayName := "", ""
	if strings.TrimSpace(req.ReductionName) != "" {
		reductions, err := s.Store.Reductions().ListByConfig(ctx, cfg.ID)
		if err != nil {
			return SuperStopResult{}, err
		}
		if displayName, reductionName, err = validateReductionName(req.ReductionName, reductions); err != nil {
			return SuperStopResult{}, err
		}
	}
	dataDisks, err := s.resolveSuperStopDisks(ctx, group, req.DataDisks)
	if err != nil {
		return SuperStopResult{}, err
	}
	storageReq := storage.SuperStopReq{MAC: terminal.MAC, ConfigID: cfg.ID, ReductionName: reductionName}
	for _, disk := range dataDisks {
		storageReq.DataDisks = append(storageReq.DataDisks, storage.SuperStopDisk{LUN: disk.lun, ConfigID: disk.config.ID, ReductionName: disk.name})
	}
	var result SuperStopResult
	task, err := claim.Run(ctx, s.runner(), domain.TaskTypeSuperStop, terminal.MAC, func(ctx context.Context, task domain.Task) error {
		var err error
		result, err = s.executeStopSuper(ctx, task, terminal, cfg, storageReq, reductionName, displayName, dataDisks)
		return err
	})
	if err != nil {
		return SuperStopResult{}, err
	}
	if s.Async {
		return SuperStopResult{TaskID: task.ID}, nil
	}
	result.TaskID = task.ID
	return result, nil
}

// superStopImages 列出保存涉及的镜像：系统配置的镜像和要保存的数据盘的镜像。未知盘交给 resolveSuperStopDisks 拒绝。
func (s TerminalService) superStopImages(ctx context.Context, group domain.Group, cfg domain.Config, requests []SuperStopDiskRequest) ([]string, error) {
	images := []string{cfg.ImageID}
	if len(requests) == 0 {
		return images, nil
	}
	disks, err := GroupDataDisks(ctx, s.Store, group.ID)
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, req := range requests {
		if strings.TrimSpace(req.ReductionName) != "" {
			wanted[req.DiskID] = true
		}
	}
	for _, disk := range disks {
		if !wanted[disk.ID] {
			continue
		}
		dataCfg, err := s.Store.Configs().Get(ctx, disk.ConfigID)
		if err != nil {
			return nil, err
		}
		images = append(images, dataCfg.ImageID)
	}
	return images, nil
}

// resolveSuperStopDisks 把操作者逐盘的选择解析为分组盘及其 LUN，名字按该数据配置自身的还原点校验，与手工建还原点一致。
func (s TerminalService) resolveSuperStopDisks(ctx context.Context, group domain.Group, requests []SuperStopDiskRequest) ([]superStopDisk, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	disks, err := GroupDataDisks(ctx, s.Store, group.ID)
	if err != nil {
		return nil, err
	}
	lunByDisk := make(map[string]int, len(disks))
	diskByID := make(map[string]domain.GroupDisk, len(disks))
	for i, disk := range disks {
		lunByDisk[disk.ID] = DataDiskLUN(i)
		diskByID[disk.ID] = disk
	}
	seen := make(map[string]bool, len(requests))
	resolved := make([]superStopDisk, 0, len(requests))
	for _, req := range requests {
		if strings.TrimSpace(req.ReductionName) == "" {
			continue
		}
		disk, ok := diskByID[req.DiskID]
		if !ok {
			return nil, errs.Invalid("分组 " + group.Name + " 没有数据盘 " + req.DiskID + "，请刷新后重试")
		}
		if seen[disk.ID] {
			return nil, errs.Invalid("数据盘 " + disk.MountTarget + " 重复")
		}
		seen[disk.ID] = true
		cfg, err := s.Store.Configs().Get(ctx, disk.ConfigID)
		if err != nil {
			return nil, err
		}
		reductions, err := s.Store.Reductions().ListByConfig(ctx, cfg.ID)
		if err != nil {
			return nil, err
		}
		displayName, name, err := validateReductionName(req.ReductionName, reductions)
		if err != nil {
			return nil, fmt.Errorf("数据盘 %s：%w", disk.MountTarget, err)
		}
		resolved = append(resolved, superStopDisk{disk: disk, config: cfg, lun: lunByDisk[disk.ID], name: name, displayName: displayName})
	}
	return resolved, nil
}

func (s TerminalService) executeStopSuper(ctx context.Context, task domain.Task, terminal domain.Terminal, cfg domain.Config, storageReq storage.SuperStopReq, reductionName, displayName string, dataDisks []superStopDisk) (SuperStopResult, error) {
	if err := s.waitTerminalOffline(ctx, terminal.ID, 2*time.Minute); err != nil {
		return SuperStopResult{}, err
	}
	// 从换盘到写还原点行，对复制而言是一次变更；不包括上面的等待，那可能要几分钟。
	defer storage.ChangeCatalogue()()
	saved, err := s.hostFor(ctx, terminal).SuperStop(ctx, storageReq)
	if err != nil {
		var missing storage.SuperSessionMissing
		if errors.As(err, &missing) {
			return SuperStopResult{}, superSessionMissingError(terminal, missing.LUN, dataDisks)
		}
		// 去掉存储层的包装前缀，只给出中文原因和处理办法。
		var unsafe storage.SuperHiveUnsafe
		if errors.As(err, &unsafe) {
			return SuperStopResult{}, errs.Invalid(fmt.Sprintf("超管机 %s 保存失败：%s", terminal.MAC, unsafe.Error()))
		}
		return SuperStopResult{}, err
	}
	// 存还原点不改超管状态：机器仍是超管机，开机可接着装；结束编辑走「取消超管」，那里会连盘一起丢弃。
	// 因此在取消超管前，它仍占着这些配置：别人不能在同配置开超管，镜像页也不能直接给这些配置建还原点。
	var result SuperStopResult
	if reductionName != "" {
		reduction := saved.System
		reduction.ConfigID = cfg.ID
		reduction.Name = reductionName
		reduction.DisplayName = displayName
		result.Reduction = &reduction
	}
	// 每块保存的数据盘成为其所属配置的还原点，按 LUN 与盘对应，以存储层报告的实际保存结果为准。
	savedByLUN := make(map[int]domain.Reduction, len(saved.DataDisks))
	for _, item := range saved.DataDisks {
		savedByLUN[item.LUN] = item.Reduction
	}
	type dataSave struct {
		config    domain.Config
		reduction domain.Reduction
	}
	dataSaves := make([]dataSave, 0, len(dataDisks))
	for _, disk := range dataDisks {
		reduction, ok := savedByLUN[disk.lun]
		if !ok {
			return SuperStopResult{}, fmt.Errorf("数据盘 %s 未保存：存储层没有返回它的还原点", disk.disk.MountTarget)
		}
		reduction.ConfigID = disk.config.ID
		reduction.Name = disk.name
		reduction.DisplayName = disk.displayName
		dataSaves = append(dataSaves, dataSave{config: disk.config, reduction: reduction})
		result.DataReductions = append(result.DataReductions, reduction)
	}
	if err := s.Store.Tx(ctx, func(tx store.Store) error {
		if result.Reduction != nil {
			if err := tx.Reductions().Create(ctx, *result.Reduction); err != nil {
				return err
			}
			// 模板还在盘里：上一个点能开机的机型，这个点也能。
			if err := hwprofile.InheritLatest(ctx, tx, *result.Reduction, time.Now().UTC()); err != nil {
				return err
			}
			// 保存的点成为当前点，并像「设为当前」一样下发到跟随该配置的分组。
			if err := setConfigCurrent(ctx, tx, cfg.ID, result.Reduction.ID); err != nil {
				return err
			}
		}
		for _, item := range dataSaves {
			if err := tx.Reductions().Create(ctx, item.reduction); err != nil {
				return err
			}
			if err := setConfigCurrent(ctx, tx, item.config.ID, item.reduction.ID); err != nil {
				return err
			}
		}
		// 重读再改：等关机期间终端可能被改过，不能用开始时读到的整行覆盖。
		current, err := tx.Terminals().Get(ctx, terminal.ID)
		if err != nil {
			return err
		}
		if err := tx.Terminals().Update(ctx, current); err != nil {
			return err
		}
		taskResult := terminal.MAC
		if result.Reduction != nil {
			taskResult = result.Reduction.ID
		} else if len(result.DataReductions) > 0 {
			taskResult = result.DataReductions[0].ID
		}
		return s.runner().Finish(ctx, tx, task, taskResult)
	}); err != nil {
		return SuperStopResult{}, err
	}
	if (reductionName != "" || len(dataSaves) > 0) && s.BackupTrigger != nil {
		go func() {
			if err := s.BackupTrigger(context.Background()); err != nil && s.Logger != nil {
				s.Logger.Error("backup trigger failed", "error", err)
			}
		}()
	}
	return result, nil
}

// superSessionMissingError 说明勾选的哪块盘机器从未持有（盘分给分组后它还没以超管身份开过机）以及该怎么做。
func superSessionMissingError(terminal domain.Terminal, lun int, dataDisks []superStopDisk) error {
	disk := "系统盘"
	for _, d := range dataDisks {
		if d.lun == lun {
			disk = "数据盘 " + d.disk.MountTarget
		}
	}
	return errs.Invalid(fmt.Sprintf("超管机 %s 没有%s的会话可保存：它还没有带着这块盘以超管机开机过。去掉这块盘的勾选，或先开机再停机", terminal.MAC, disk))
}

func (s TerminalService) waitTerminalOffline(ctx context.Context, id string, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for {
		terminal, err := s.Store.Terminals().Get(ctx, id)
		if err != nil {
			return err
		}
		if terminal.State == domain.TerminalStateOffline {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrTerminalOfflineNeeded
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s TerminalService) runner() tasks.Runner {
	return tasks.Runner{Store: s.Store, Now: s.Now, Async: s.Async}
}

func (s TerminalService) validateTerminal(ctx context.Context, terminal domain.Terminal, currentID string) error {
	return s.validateTerminalOn(ctx, s.Store, terminal, currentID)
}

func (s TerminalService) validateTerminalOn(ctx context.Context, st store.Store, terminal domain.Terminal, currentID string) error {
	installations, err := st.InstallSessions().List(ctx)
	if err != nil {
		return err
	}
	for _, v := range installations {
		if v.Active() && (v.MAC == storage.NormalizeMAC(terminal.MAC) || v.IP == terminal.IP) {
			return errs.Conflict("客户机或 IP 正在从 ISO 创建镜像，请先完成或取消安装任务")
		}
	}
	group, err := st.Groups().Get(ctx, terminal.GroupID)
	if err != nil {
		return err
	}
	terminals, err := st.Terminals().List(ctx)
	if err != nil {
		return err
	}
	countInGroup := 0
	for _, item := range terminals {
		if item.ID == currentID {
			continue
		}
		if item.MAC == terminal.MAC {
			return ErrTerminalMACExists
		}
		if item.IP == terminal.IP {
			return ErrTerminalIPExists
		}
		if item.GroupID == terminal.GroupID {
			countInGroup++
		}
	}
	if countInGroup >= group.ClientMax {
		return ErrTerminalGroupFull
	}
	if err := ensureTerminalIPInGroup(terminal.IP, group); err != nil {
		return err
	}
	return nil
}

func terminalFromRequest(current domain.Terminal, req TerminalRequest) (domain.Terminal, error) {
	mac, err := normalizeTerminalMAC(req.MAC)
	if err != nil {
		return domain.Terminal{}, err
	}
	ip := strings.TrimSpace(req.IP)
	if ip == "" {
		ip = current.IP
	}
	if ip != "" {
		if _, err := parseTerminalIP(ip); err != nil {
			return domain.Terminal{}, err
		}
	}
	if ip == "" && current.ID != "" {
		return domain.Terminal{}, ErrTerminalInvalidIP
	}
	groupID := strings.TrimSpace(req.GroupID)
	if groupID == "" {
		return domain.Terminal{}, ErrTerminalInvalidIP
	}
	state, err := normalizeTerminalState(req.State, current.State)
	if err != nil {
		return domain.Terminal{}, err
	}
	current.MAC = mac
	current.IP = ip
	current.GroupID = groupID
	current.IsSuper = req.IsSuper
	current.State = state
	current.Name = strings.TrimSpace(req.Name)
	return current, nil
}

func normalizeTerminalMAC(value string) (string, error) {
	mac := storage.NormalizeMAC(value)
	if len(mac) != 12 {
		return "", ErrTerminalInvalidMAC
	}
	for _, r := range mac {
		if (r < '0' || r > '9') && (r < 'A' || r > 'F') {
			return "", ErrTerminalInvalidMAC
		}
	}
	return mac, nil
}

func parseTerminalIP(value string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil || !ip.Is4() {
		return netip.Addr{}, ErrTerminalInvalidIP
	}
	return ip, nil
}

func ensureTerminalIPInGroup(value string, group domain.Group) error {
	pool, err := groupAddressPool(group.StartIP, group.ClientMax)
	if err != nil {
		return err
	}
	ip, err := parseTerminalIP(value)
	if err != nil {
		return err
	}
	if !pool.contains(ipv4Uint32(ip)) {
		return terminalIPOutsideGroup(fmt.Sprintf("%s 不在分组 %s 的范围 %s–%s 内；留空自动分配", ip, group.Name, ipv4String(pool.start), ipv4String(pool.end)))
	}
	return nil
}

// terminalIPOutsideGroup 是带上地址范围的 ErrTerminalInvalidIP：判断通用错误的调用方仍能匹配，操作者也能看到地址没落在哪个窗口。
type terminalIPOutsideGroup string

func (e terminalIPOutsideGroup) Error() string { return string(e) }
func (e terminalIPOutsideGroup) Is(target error) bool {
	return target == ErrTerminalInvalidIP || target == errs.ErrInvalid
}

func ipv4String(value uint32) string {
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)}).String()
}

// bootModeOf 把分组的启动方式落到本地/外部两种语义；零值按本地处理。
func bootModeOf(group domain.Group) domain.GroupBootMode {
	if group.BootMode == domain.GroupBootModeExternal {
		return domain.GroupBootModeExternal
	}
	return domain.GroupBootModeLocal
}

// normalizeTerminalState：从未连接过的机器视为离线，控制台只显示在线和离线；仍接受 "unknown"（旧导出文件）。
func normalizeTerminalState(value, fallback domain.TerminalState) (domain.TerminalState, error) {
	if value == "" {
		if fallback == "" {
			return domain.TerminalStateOffline, nil
		}
		return fallback, nil
	}
	switch value {
	case domain.TerminalStateUnknown:
		return domain.TerminalStateOffline, nil
	case domain.TerminalStateOnline, domain.TerminalStateOffline:
		return value, nil
	default:
		return "", ErrTerminalInvalidState
	}
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func (s TerminalService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}
