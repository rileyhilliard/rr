package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// A real sshd has to agree with how a stopped command's processes are found,
// down to a background one in a process group of its own.
func TestExecStreamContext_StopKillsBackgroundProcess(t *testing.T) {
	tests := []struct {
		name string
		stop func() (context.Context, context.CancelFunc)
		want error
	}{
		{
			name: "deadline",
			stop: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			want: context.DeadlineExceeded,
		},
		{
			name: "cancel",
			stop: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(time.Second, cancel)
				return ctx, cancel
			},
			want: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := GetSSHConnection(t)
			client, ok := conn.Client.(*sshutil.Client)
			if !ok {
				t.Fatalf("unexpected client %T", conn.Client)
			}
			ctx, cancel := tt.stop()
			defer cancel()

			var stdout bytes.Buffer
			_, err := client.ExecStreamContext(ctx, "set -m; sleep 60 >/dev/null 2>&1 & echo $!; wait", &stdout, io.Discard)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			pid := strings.TrimSpace(stdout.String())
			if pid == "" {
				t.Fatal("the command printed no pid")
			}
			if _, _, code, err := client.Exec("kill -0 " + pid); err != nil || code == 0 {
				t.Fatalf("pid %s is still running (exit %d, err %v)", pid, code, err)
			}
		})
	}
}
