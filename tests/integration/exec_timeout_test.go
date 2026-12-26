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

// A real sshd has to agree with how a timed-out command's process group is
// found, down to a process it left in the background.
func TestExecStreamContext_DeadlineKillsBackgroundProcess(t *testing.T) {
	conn := GetSSHConnection(t)
	client, ok := conn.Client.(*sshutil.Client)
	if !ok {
		t.Fatalf("unexpected client %T", conn.Client)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	var stdout bytes.Buffer
	_, err := client.ExecStreamContext(ctx, "sleep 60 >/dev/null 2>&1 & echo $!; wait", &stdout, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline error", err)
	}
	pid := strings.TrimSpace(stdout.String())
	if pid == "" {
		t.Fatal("the command printed no pid")
	}
	if _, _, code, err := client.Exec("kill -0 " + pid); err != nil || code == 0 {
		t.Fatalf("pid %s is still running (exit %d, err %v)", pid, code, err)
	}
}
