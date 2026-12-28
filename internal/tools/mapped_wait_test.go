package tools

import (
	"strings"
	"testing"
)

func TestMappedWaitPrefix(t *testing.T) {
	for _, mode := range []WaitMode{WaitModeAllow, WaitModeBlock, WaitModeLocal} {
		for _, cidr := range []string{"::ffff:192.0.2.1/24", "::ffff:c000:201/95", "::ffff:0:0/0"} {
			if err := CheckWaitRules(mode, []string{cidr}); err == nil || !strings.Contains(err.Error(), "/96") {
				t.Errorf("%s %s: %v", mode, cidr, err)
			}
		}
		for _, cidr := range []string{"::ffff:192.0.2.0/96", "::ffff:192.0.2.1/120", "::ffff:192.0.2.1/128", "2001:db8::/32", "192.0.2.0/24"} {
			if err := CheckWaitRules(mode, []string{cidr}); err != nil {
				t.Errorf("%s %s: %v", mode, cidr, err)
			}
		}
	}
}
