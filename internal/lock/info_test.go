package lock

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHolderCommand(t *testing.T) {
	sixty := strings.Repeat("x", 60)
	for _, tt := range []struct{ name, command, want string }{
		{"60", sixty, sixty},
		{"61", sixty + "x", sixty + "..."},
		{"5000", "make test " + strings.Repeat("x", 4990), "make test..."},
		{"whole word at limit", "go " + sixty[:57] + " next", "go " + sixty[:57] + "..."},
		{"lines", "make test\r\necho done", "make test"},
		{"blank first", "\n \t\n  make test\n", "make test"},
		{"tabs", "go\ttest\t" + sixty, "go test..."},
		{"unicode", sixty[:59] + "界x", sixty[:59] + "界..."},
		{"empty", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := LockInfo{User: "dev", Hostname: "other.invalid", PID: 42, Command: tt.command}
			want := "dev@other.invalid (pid 42)"
			if tt.want != "" {
				want = "'" + tt.want + "' held by " + want
			}
			assert.Equal(t, want, info.Describe())
		})
	}
}
