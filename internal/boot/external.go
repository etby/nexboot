package boot

import (
	"fmt"
	"net"
	"strings"

	"github.com/tianwei/diskless/internal/domain"
	"github.com/tianwei/diskless/internal/storage/iscsi"
)

// ExternalSystemDisk 是一台外部分组客户机要 sanhook 的外部 iSCSI 系统盘坐标。
// Portal 已由服务层规范化为 host 或 host:port。
type ExternalSystemDisk struct {
	Portal    string
	TargetIQN string
	LUN       int
}

// BuildExternal 生成外部分组客户机的 iPXE 脚本：直接连接外部存储上的系统盘并引导。
// 外部模式不使用 CHAP，也不清零网关——Windows 系统盘由管理员在外部存储上准备，
// 本机没有可注入的开机脚本去恢复它；清零会让外置 Windows 启动后静默丢失网关和 DNS。
func (b Builder) BuildExternal(t domain.Terminal, disk ExternalSystemDisk) (string, error) {
	if strings.TrimSpace(t.MAC) == "" {
		return "", fmt.Errorf("terminal mac is required")
	}
	if disk.Portal == "" || disk.TargetIQN == "" {
		return "", fmt.Errorf("external portal and target iqn are required")
	}
	// iPXE 的 iSCSI URI 是五段式 iscsi:<server>::<port>:<lun>:<targetname>：
	// server 不含端口，protocol 段留空，port 段留空表示 3260，LUN 必须写成十六进制
	// （RFC 4173 规定 LUN 为十六进制，写成十进制 10 会被当成 16）。
	server, port := disk.Portal, ""
	if host, p, err := net.SplitHostPort(disk.Portal); err == nil {
		server, port = host, p
	} else if strings.Contains(disk.Portal, ":") {
		return "", fmt.Errorf("external portal must be host or host:port")
	}
	target := fmt.Sprintf("iscsi:%s::%s:%x:%s", server, port, disk.LUN, disk.TargetIQN)
	lines := []string{
		"#!ipxe",
		"set keep-san 1",
		"set initiator-iqn " + iscsi.InitiatorIQN(t.MAC),
		fmt.Sprintf("sanhook --drive 0x80 %s || goto nd-hook-failed", target),
		"sanboot --drive 0x80 || goto nd-boot-failed",
		"exit",
		":nd-hook-failed",
		"set nd-errno ${errno}",
		"set nd-stage sanhook",
		"goto nd-failed",
		":nd-boot-failed",
		"set nd-errno ${errno}",
		"set nd-stage sanboot",
		":nd-failed",
		"echo Boot failed at ${nd-stage} (error ${nd-errno}), reported to the server",
		"imgfetch /boot/failed?mac=${net0/mac}&stage=${nd-stage}&err=${nd-errno}&platform=${platform} || echo Could not reach the server",
		"sleep 30",
		"exit",
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// ExternalDiskMissingScript 是客户机没有绑定外部系统盘时的提示脚本。200 返回、不 sanboot，
// 让客户机停在明确提示上，绝不回退到本地镜像或其他来源。
func ExternalDiskMissingScript() string {
	return "#!ipxe\n" +
		"echo External system disk is not configured for this machine.\n" +
		"echo Ask the administrator to set Portal, Target IQN and LUN in NexBoot.\n" +
		"sleep 30\n" +
		"exit\n"
}

// ExternalDiskInvalidScript 是绑定存在但无法生成安全脚本时的提示脚本，同样失败关闭。
func ExternalDiskInvalidScript() string {
	return "#!ipxe\n" +
		"echo The external system disk binding for this machine is invalid.\n" +
		"echo Ask the administrator to check Portal, Target IQN and LUN in NexBoot.\n" +
		"sleep 30\n" +
		"exit\n"
}
