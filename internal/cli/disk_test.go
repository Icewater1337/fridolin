package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestDiskUsageGolden(t *testing.T) {
	assertGolden(t, "cli/disk-usage.golden", []byte(diskUsage))
}

func TestDiskCmdArguments(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "fridolin disk status"},
		{[]string{"--help"}, 0, "fridolin disk clean"},
		{[]string{"clean", "extra"}, 2, "takes no arguments"},
		{[]string{"status", "--config", "/nonexistent/config.json"}, 1, "loading config"},
	} {
		var out, errb bytes.Buffer
		code := diskCmd(tc.args, &out, &errb)
		if code != tc.code || !strings.Contains(out.String()+errb.String(), tc.want) {
			t.Errorf("disk %q: exit %d, out %q, err %q", tc.args, code, out.String(), errb.String())
		}
	}
}
