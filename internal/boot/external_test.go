package boot

import (
	"strings"
	"testing"

	"github.com/tianwei/diskless/internal/domain"
)

// BuildExternal 的 iSCSI URI 必须严格符合 iPXE/RFC 4173 的五段式：
// iscsi:<server>::<port>:<lun>:<targetname>。port 段为空表示 3260，LUN 是十六进制。
func TestBuildExternalUsesFiveFieldISCSIUri(t *testing.T) {
	for _, tc := range []struct {
		name   string
		portal string
		lun    int
		want   string
	}{
		{"default port, lun 0", "10.0.0.5", 0, "iscsi:10.0.0.5:::0:iqn.2026-01.com.example:win"},
		{"default port, lun 9 stays decimal-looking", "10.0.0.5", 9, "iscsi:10.0.0.5:::9:iqn.2026-01.com.example:win"},
		{"lun 10 is hex a", "10.0.0.5", 10, "iscsi:10.0.0.5:::a:iqn.2026-01.com.example:win"},
		{"lun 16 is hex 10", "10.0.0.5", 16, "iscsi:10.0.0.5:::10:iqn.2026-01.com.example:win"},
		{"lun 255 is hex ff", "10.0.0.5", 255, "iscsi:10.0.0.5:::ff:iqn.2026-01.com.example:win"},
		{"custom port and hostname", "truenas.local:3261", 7, "iscsi:truenas.local::3261:7:iqn.2026-01.com.example:win"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script, err := Builder{}.BuildExternal(
				domain.Terminal{MAC: "AABBCCDDEE01"},
				ExternalSystemDisk{Portal: tc.portal, TargetIQN: "iqn.2026-01.com.example:win", LUN: tc.lun},
			)
			if err != nil {
				t.Fatal(err)
			}
			want := "sanhook --drive 0x80 " + tc.want + " || goto nd-hook-failed"
			if !strings.Contains(script, want) {
				t.Fatalf("script missing %q:\n%s", want, script)
			}
		})
	}
}

func TestBuildExternalRejectsPortalWithUnsplitColon(t *testing.T) {
	if _, err := (Builder{}).BuildExternal(
		domain.Terminal{MAC: "AABBCCDDEE01"},
		ExternalSystemDisk{Portal: "10.0.0.5:3260:extra", TargetIQN: "iqn.2026-01.com.example:win"},
	); err == nil {
		t.Fatal("malformed portal accepted")
	}
}
