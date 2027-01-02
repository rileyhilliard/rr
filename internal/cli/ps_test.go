//go:build !windows

package cli

// Most of these run `rr ps` as a process, against this machine's local host
// with lock files written the way other rr runs write them. The local host
// needs a POSIX shell, hence no Windows.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	stderrors "errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/lock/script"
	"github.com/rileyhilliard/rr/internal/lock/script/shelltest"
)

// psGlobalConfig has this machine (dev) and two hosts nothing listens on.
const psGlobalConfig = `version: 1
hosts:
  aaa:
    ssh: ["127.0.0.1:1"]
    dir: ~/rr/aaa
  dev:
    local: true
  zzz:
    ssh: ["127.0.0.1:1"]
    dir: ~/rr/zzz
`

// writePsGlobalConfig writes the global config, and an SSH key next to it: rr
// needs one before it dials, and a CI runner has none.
func writePsGlobalConfig(t *testing.T, content string) {
	t.Helper()
	writeGlobalConfig(t, content)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	sshDir := filepath.Join(os.Getenv("HOME"), ".ssh")
	require.NoError(t, os.MkdirAll(sshDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(block), 0o600))
	t.Setenv("SSH_AUTH_SOCK", "")
}

// psProject puts the test in a project with this hosts line, and returns the
// directory its hosts keep their locks in.
func psProject(t *testing.T, hostsLine string) (lockBase string) {
	t.Helper()
	writePsGlobalConfig(t, psGlobalConfig)
	lockBase = filepath.Join(t.TempDir(), "locks")
	inProject(t, "version: 1\n"+hostsLine+"\nlock:\n  stale: 10m\n  dir: "+lockBase+"\n")
	return lockBase
}

// rrExit is what one rr process printed and returned.
type rrExit struct {
	stdout, stderr string
	code           int
}

// runPsProcess runs rr with args in the test's directory.
func runPsProcess(t *testing.T, args ...string) rrExit {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), runCLIEnv+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	require.NoError(t, ctx.Err(), "rr %v hung; stderr:\n%s", args, stderr.String())
	var exitErr *exec.ExitError
	if err != nil {
		require.ErrorAs(t, err, &exitErr)
	}
	return rrExit{stdout: stdout.String(), stderr: stderr.String(), code: cmd.ProcessState.ExitCode()}
}

// psHostsJSON returns data.hosts from an rr ps envelope as plain JSON values,
// so the tests spell out the field names instead of reusing the product's.
func psHostsJSON(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			Hosts []map[string]any `json:"hosts"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &envelope), stdout)
	require.True(t, envelope.Success, stdout)
	return envelope.Data.Hosts
}

// psHostStates lists each host as "name status", in the order printed.
func psHostStates(t *testing.T, stdout string) []string {
	t.Helper()
	var states []string
	for _, h := range psHostsJSON(t, stdout) {
		states = append(states, fmt.Sprintf("%s %s", h["name"], h["status"]))
	}
	return states
}

// psErrorCode returns the public code in a structured error.
func psErrorCode(t *testing.T, stderr string) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	return envelope.Error.Code
}

// settleAges replaces each age in got with the one want has, if got is that
// old or up to a minute older: the clock runs on while the test does.
func settleAges(got, want any) {
	switch want := want.(type) {
	case map[string]any:
		got, ok := got.(map[string]any)
		if !ok {
			return
		}
		for key := range want {
			wantAge, isNumber := want[key].(float64)
			gotAge, _ := got[key].(float64)
			if key == "age_s" && isNumber && gotAge >= wantAge && gotAge <= wantAge+60 {
				got[key] = wantAge
				continue
			}
			settleAges(got[key], want[key])
		}
	case []any:
		got, ok := got.([]any)
		if !ok || len(got) != len(want) {
			return
		}
		for i := range want {
			settleAges(got[i], want[i])
		}
	}
}

// writeHolder makes a held lock with this info.json.
func writeHolder(t *testing.T, lockBase, info string) (infoFile string) {
	t.Helper()
	lockDir := filepath.Join(lockBase, "rr.lock")
	require.NoError(t, os.MkdirAll(lockDir, 0o755))
	infoFile = filepath.Join(lockDir, "info.json")
	require.NoError(t, os.WriteFile(infoFile, []byte(info), 0o644))
	return infoFile
}

// addTicket queues a run that joined that long ago. nameEnd is the ticket's
// name after its time.
func addTicket(t *testing.T, lockBase string, age time.Duration, nameEnd, content string) {
	t.Helper()
	queueDir := filepath.Join(lockBase, "rr.queue")
	require.NoError(t, os.MkdirAll(queueDir, 0o755))
	name := fmt.Sprintf("%d-%s", time.Now().Add(-age).Unix(), nameEnd)
	require.NoError(t, os.WriteFile(filepath.Join(queueDir, name), []byte(content), 0o644))
}

// ago is a time that long before now, as lock files record it.
func ago(age time.Duration) string {
	return time.Now().Add(-age).Format(time.RFC3339)
}

// filesUnder lists every path under dir with its size and time.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if stderrors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files = append(files, fmt.Sprintf("%s %d %s", path, info.Size(), info.ModTime()))
		return nil
	})
	require.NoError(t, err)
	return files
}

func TestPs_ReportsHolderAndQueue(t *testing.T) {
	const holderElsewhere = `"user":"sam","hostname":"desk","pid":41,"command":"rr test","machine_token":"00000000000000000000000000000000"`

	tests := []struct {
		name  string
		setup func(t *testing.T, lockBase string)
		want  string // the host in data.hosts
	}{
		{
			name:  "nobody has ever used the host",
			setup: func(*testing.T, string) {},
			want:  `{"name":"dev","status":"free","holders":[],"slots":1,"free_slots":1,"waiting":[]}`,
		},
		{
			name: "held from another machine",
			setup: func(t *testing.T, lockBase string) {
				writeHolder(t, lockBase, `{`+holderElsewhere+`,"dir":"~/rr/app","started":"`+ago(192*time.Second)+`"}`)
			},
			want: `{"name":"dev","status":"busy","waiting":[],"slots":1,"free_slots":0,
				"holder":{"user":"sam","hostname":"desk","command":"rr test","dir":"~/rr/app","pid":41,"age_s":192,"same_machine":false},
				"holders":[{"user":"sam","hostname":"desk","command":"rr test","dir":"~/rr/app","pid":41,"age_s":192,"same_machine":false,"held_slots":[0]}]}`,
		},
		{
			name: "a lock from an older rr has no dir",
			setup: func(t *testing.T, lockBase string) {
				writeHolder(t, lockBase, `{`+holderElsewhere+`,"started":"`+ago(5*time.Second)+`"}`)
			},
			want: `{"name":"dev","status":"busy","waiting":[],"slots":1,"free_slots":0,
				"holder":{"user":"sam","hostname":"desk","command":"rr test","pid":41,"age_s":5,"same_machine":false},
				"holders":[{"user":"sam","hostname":"desk","command":"rr test","pid":41,"age_s":5,"same_machine":false,"held_slots":[0]}]}`,
		},
		{
			name: "a lock without a readable holder is still held",
			setup: func(t *testing.T, lockBase string) {
				require.NoError(t, os.MkdirAll(filepath.Join(lockBase, "rr.lock"), 0o755))
			},
			want: `{"name":"dev","status":"busy","holders":[],"slots":1,"free_slots":0,"waiting":[]}`,
		},
		{
			name: "a stale lock is free",
			setup: func(t *testing.T, lockBase string) {
				infoFile := writeHolder(t, lockBase, `{`+holderElsewhere+`,"started":"`+ago(time.Hour)+`"}`)
				lastHeartbeat := time.Now().Add(-11 * time.Minute)
				require.NoError(t, os.Chtimes(infoFile, lastHeartbeat, lastHeartbeat))
			},
			want: `{"name":"dev","status":"free","holders":[],"slots":1,"free_slots":1,"waiting":[]}`,
		},
		{
			name: "a lock held by a dead process here is free",
			setup: func(t *testing.T, lockBase string) {
				finished := exec.Command("true")
				require.NoError(t, finished.Run())
				info, err := lock.NewLockInfo("rr test")
				require.NoError(t, err)
				info.PID = finished.Process.Pid
				content, err := info.Marshal()
				require.NoError(t, err)
				writeHolder(t, lockBase, string(content))
			},
			want: `{"name":"dev","status":"free","holders":[],"slots":1,"free_slots":1,"waiting":[]}`,
		},
		{
			name: "waiting runs are listed next first",
			setup: func(t *testing.T, lockBase string) {
				writeHolder(t, lockBase, `{`+holderElsewhere+`,"dir":"~/rr/app","started":"`+ago(300*time.Second)+`"}`)
				addTicket(t, lockBase, 30*time.Second, "13-aaaaaaaa-r644870f4",
					`{"user":"kim","hostname":"tower","command":"rr verify","dir":"~/rr/api","pid":13,"since":"`+ago(30*time.Second)+`","resuming":true}`)
				addTicket(t, lockBase, 90*time.Second, "11-cccccccc-w045ad805",
					`{"user":"ada","hostname":"mini","command":"rr lint","dir":"~/rr/web","pid":11,"since":"`+ago(90*time.Second)+`"}`)
				addTicket(t, lockBase, 60*time.Second, "12-bbbbbbbb", "") // an older rr writes no content
			},
			want: `{"name":"dev","status":"busy","slots":1,"free_slots":0,
				"holder":{"user":"sam","hostname":"desk","command":"rr test","dir":"~/rr/app","pid":41,"age_s":300,"same_machine":false},
				"holders":[{"user":"sam","hostname":"desk","command":"rr test","dir":"~/rr/app","pid":41,"age_s":300,"same_machine":false,"held_slots":[0]}],
				"waiting":[
					{"user":"ada","hostname":"mini","command":"rr lint","dir":"~/rr/web","pid":11,"age_s":90,"same_machine":false,"resuming":false,"exclusive":true},
					{"pid":12,"age_s":60,"same_machine":false,"resuming":false,"exclusive":true},
					{"user":"kim","hostname":"tower","command":"rr verify","dir":"~/rr/api","pid":13,"age_s":30,"same_machine":false,"resuming":true,"exclusive":true}]}`,
		},
		{
			name: "runs can wait for a host that is free right now",
			setup: func(t *testing.T, lockBase string) {
				addTicket(t, lockBase, 2*time.Second, "12-bbbbbbbb", "")
			},
			want: `{"name":"dev","status":"free","holders":[],"slots":1,"free_slots":0,"waiting":[{"pid":12,"age_s":2,"same_machine":false,"resuming":false,"exclusive":true}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lockBase := psProject(t, "hosts: [dev]")
			tt.setup(t, lockBase)
			before := filesUnder(t, lockBase)

			got := runPsProcess(t, "ps")

			require.Equal(t, 0, got.code, got.stderr)
			assert.Empty(t, got.stderr)
			var want map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.want), &want))
			hosts := psHostsJSON(t, got.stdout)
			require.Len(t, hosts, 1)
			settleAges(hosts[0], want)
			assert.Equal(t, want, hosts[0])
			assert.Equal(t, before, filesUnder(t, lockBase), "rr ps changes nothing on the host")
		})
	}
}

// slotsProject is psProject with slots for this machine.
func slotsProject(t *testing.T, slots int) (lockBase string) {
	t.Helper()
	lockBase = psProject(t, "hosts: [dev]")
	global := strings.Replace(psGlobalConfig, "local: true", fmt.Sprintf("local: true\n    slots: %d", slots), 1)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".rr", "config.yaml"), []byte(global), 0o644))
	return lockBase
}

// slotHolder is a run on another machine that shares a host.
type slotHolder struct {
	pid   int
	dir   string
	since time.Duration
	slots []int
}

// shareHost has these runs join a host. They use the command that a real run uses,
// so what they leave on the host is what rr expects to find there. Only their slots
// are set afterwards, since a run can't choose one.
func shareHost(t *testing.T, lockBase string, capacity int, runs ...slotHolder) {
	t.Helper()
	const user = `"user":"sam","hostname":"desk","machine_token":"00000000000000000000000000000000"`
	shared := script.Host{Dir: lockBase, MutexWait: 10 * time.Second, MutexGrace: 3 * time.Second, RemovalGuard: time.Minute}
	require.NoError(t, os.MkdirAll(lockBase, 0o755))
	for _, run := range runs {
		code, output := shelltest.Run(t, "/bin/sh", shared.Join(script.Joining{
			Key:       fmt.Sprintf("%032x", run.pid),
			Dir:       run.dir,
			FoldedDir: strings.ToLower(run.dir),
			Info:      fmt.Appendf(nil, `{%s,"pid":%d,"command":"run %d","dir":%q,"started":%q}`, user, run.pid, run.pid, run.dir, ago(run.since)),
			Group:     fmt.Appendf(nil, `{%s,"pid":0,"command":"shared by several rr runs","started":%q,"shared":%d}`, user, ago(24*time.Hour), capacity),
			Slots:     capacity,
		}))
		require.Zero(t, code, output)
		// The next one to join must not find these slots taken.
		require.NoError(t, os.Remove(filepath.Join(shared.RunDir(fmt.Sprintf("%032x", run.pid)), "slot."+strings.TrimSpace(output))))
	}
	for _, run := range runs {
		for _, slot := range run.slots {
			file := filepath.Join(shared.RunDir(fmt.Sprintf("%032x", run.pid)), fmt.Sprintf("slot.%d", slot))
			require.NoError(t, os.WriteFile(file, nil, 0o644))
		}
	}
}

func TestPs_HostWithSlots(t *testing.T) {
	older := slotHolder{pid: 41, dir: "/srv/rr/a", since: 300 * time.Second, slots: []int{1}}
	newer := slotHolder{pid: 42, dir: "/srv/rr/b", since: 60 * time.Second, slots: []int{0, 2}}
	const olderJSON = `"user":"sam","hostname":"desk","command":"run 41","dir":"/srv/rr/a","pid":41,"age_s":300,"same_machine":false`
	const newerJSON = `"user":"sam","hostname":"desk","command":"run 42","dir":"/srv/rr/b","pid":42,"age_s":60,"same_machine":false`
	const bothJSON = `"status":"busy","holder":{` + olderJSON + `},"holders":[{` + olderJSON + `,"held_slots":[1]},{` + newerJSON + `,"held_slots":[0,2]}]`

	tests := []struct {
		name  string
		setup func(t *testing.T, lockBase string)
		want  string
	}{
		{
			name:  "free",
			setup: func(*testing.T, string) {},
			want:  `{"name":"dev","status":"free","holders":[],"slots":4,"free_slots":4,"waiting":[]}`,
		},
		{
			name: "one run has all of it",
			setup: func(t *testing.T, lockBase string) {
				writeHolder(t, lockBase, `{"user":"sam","hostname":"desk","command":"bench","pid":41}`)
			},
			want: `{"name":"dev","status":"busy","slots":1,"free_slots":0,"waiting":[],
				"holder":{"user":"sam","hostname":"desk","command":"bench","pid":41,"same_machine":false},
				"holders":[{"user":"sam","hostname":"desk","command":"bench","pid":41,"same_machine":false,"held_slots":[0]}]}`,
		},
		{
			name:  "two runs share it",
			setup: func(t *testing.T, lockBase string) { shareHost(t, lockBase, 4, newer, older) },
			want:  `{"name":"dev",` + bothJSON + `,"slots":4,"free_slots":1,"waiting":[]}`,
		},
		{
			name:  "two runs share it at another value",
			setup: func(t *testing.T, lockBase string) { shareHost(t, lockBase, 8, newer, older) },
			want:  `{"name":"dev",` + bothJSON + `,"slots":8,"free_slots":0,"waiting":[]}`,
		},
		{
			name: "an exclusive run waits for two that share it",
			setup: func(t *testing.T, lockBase string) {
				shareHost(t, lockBase, 4, newer, older)
				addTicket(t, lockBase, 30*time.Second, "13-aaaaaaaa-w644870f4", `{"command":"bench","pid":13,"real_dir":"/srv/rr/c","since":"`+ago(30*time.Second)+`"}`)
				addTicket(t, lockBase, 10*time.Second, "14-aaaaaaaa-w045ad805", `{"command":"test","pid":14,"real_dir":"/srv/rr/d","slots":4,"since":"`+ago(10*time.Second)+`"}`)
			},
			want: `{"name":"dev",` + bothJSON + `,"slots":4,"free_slots":0,"waiting":[
				{"command":"bench","pid":13,"age_s":30,"same_machine":false,"resuming":false,"exclusive":true},
				{"command":"test","pid":14,"age_s":10,"same_machine":false,"resuming":false,"exclusive":false}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lockBase := slotsProject(t, 4)
			tt.setup(t, lockBase)
			got := runPsProcess(t, "ps")
			require.Equal(t, 0, got.code, got.stderr)
			var want map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.want), &want))
			hosts := psHostsJSON(t, got.stdout)
			require.Len(t, hosts, 1)
			settleAges(hosts[0], want)
			assert.Equal(t, want, hosts[0])
		})
	}
}

// A lock that can't be read keeps every run out, so the host isn't free.
func TestPs_UnreadableLock(t *testing.T) {
	lockBase := slotsProject(t, 4)
	lockDir := filepath.Join(lockBase, "rr.lock")
	require.NoError(t, os.MkdirAll(lockBase, 0o755))
	require.NoError(t, os.WriteFile(lockDir, nil, 0o644))

	got := runPsProcess(t, "ps")
	require.Equal(t, 0, got.code, got.stderr)
	hosts := psHostsJSON(t, got.stdout)
	require.Len(t, hosts, 1)
	assert.Contains(t, hosts[0]["error"], lockDir+" is not a directory")
	delete(hosts[0], "error")
	assert.Equal(t, map[string]any{
		"name": "dev", "status": "busy", "holders": []any{}, "waiting": []any{}, "slots": 4.0, "free_slots": 0.0,
	}, hosts[0])
}

// Real runs, so what the lock package writes is what rr ps reads.
func TestPs_RunsFromThisMachine(t *testing.T) {
	lockBase := psProject(t, "hosts: [dev]")
	lockCfg := config.LockConfig{Enabled: true, Timeout: time.Second, Stale: 10 * time.Minute, Dir: lockBase}
	holdLocalHostLock(t, lockCfg)
	waiting := lock.JoinQueue(t.Context(), host.NewLocalHostConnection("dev", config.Host{Local: true, Dir: "/srv/rr/web"}), lockCfg, "rr lint")
	t.Cleanup(func() { waiting.Leave(context.Background()) })

	got := runPsProcess(t, "ps")

	require.Equal(t, 0, got.code, got.stderr)
	hosts := psHostsJSON(t, got.stdout)
	require.Len(t, hosts, 1)
	holder, _ := hosts[0]["holder"].(map[string]any)
	assert.Equal(t, "rr test (other run)", holder["command"])
	assert.EqualValues(t, os.Getpid(), holder["pid"])
	assert.Equal(t, true, holder["same_machine"])
	queue, _ := hosts[0]["waiting"].([]any)
	require.Len(t, queue, 1)
	first, _ := queue[0].(map[string]any)
	assert.Equal(t, "rr lint", first["command"])
	assert.Equal(t, "/srv/rr/web", first["dir"])
	assert.Equal(t, true, first["same_machine"])
}

func TestPs_UnreadableQueueKeepsTheHolder(t *testing.T) {
	lockBase := psProject(t, "hosts: [dev]")
	writeHolder(t, lockBase, `{"user":"sam","hostname":"desk","pid":41,"command":"rr test"}`)
	queueDir := filepath.Join(lockBase, "rr.queue")
	require.NoError(t, os.WriteFile(queueDir, nil, 0o644))

	got := runPsProcess(t, "ps")
	require.Equal(t, 0, got.code, got.stderr)
	hosts := psHostsJSON(t, got.stdout)
	require.Len(t, hosts, 1)
	assert.Contains(t, hosts[0]["error"], queueDir)
	delete(hosts[0], "error")
	assert.Equal(t, map[string]any{
		"name": "dev", "status": "busy", "waiting": []any{}, "slots": 1.0, "free_slots": 0.0,
		"holder": map[string]any{"user": "sam", "hostname": "desk", "command": "rr test", "pid": 41.0, "same_machine": false},
		"holders": []any{map[string]any{
			"user": "sam", "hostname": "desk", "command": "rr test", "pid": 41.0, "same_machine": false, "held_slots": []any{0.0},
		}},
	}, hosts[0])

	pretty := runPsProcess(t, "ps", "--pretty")
	require.Equal(t, 0, pretty.code, pretty.stderr)
	lines := strings.Split(strings.TrimSpace(pretty.stdout), "\n")
	require.Len(t, lines, 2, pretty.stdout)
	assert.Equal(t, "◆ dev: busy: 'rr test' by sam@desk (pid 41)", lines[0])
	assert.Contains(t, lines[1], "can't tell who is waiting: Couldn't read the queue on dev")
}

func TestPs_AsksTheRightHosts(t *testing.T) {
	tests := []struct {
		name      string
		hostsLine string
		args      []string
		want      []string
	}{
		{
			name:      "the project's hosts in its order, one of them down",
			hostsLine: "hosts: [zzz, dev]",
			args:      []string{"ps"},
			want:      []string{"zzz unreachable", "dev free"},
		},
		{
			name:      "every configured host when the project names none",
			hostsLine: "",
			args:      []string{"ps"},
			want:      []string{"aaa unreachable", "dev free", "zzz unreachable"},
		},
		{
			name:      "--host picks a host the project doesn't use",
			hostsLine: "hosts: [zzz]",
			args:      []string{"ps", "--host", "dev"},
			want:      []string{"dev free"},
		},
		{
			name:      "rr locks is the same command",
			hostsLine: "hosts: [dev]",
			args:      []string{"locks"},
			want:      []string{"dev free"},
		},
		{
			name:      "local mode asks this machine",
			hostsLine: "local_fallback: true",
			args:      []string{"ps"},
			want:      []string{"dev free"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			psProject(t, tt.hostsLine)
			got := runPsProcess(t, tt.args...)
			require.Equal(t, 0, got.code, got.stderr)
			assert.Empty(t, got.stderr)
			assert.Equal(t, tt.want, psHostStates(t, got.stdout))
		})
	}
}

// Without a project the locks are in the machine's real lock directory, so
// only the names are known here.
func TestPs_OutsideAProjectAsksEveryHost(t *testing.T) {
	psProject(t, "hosts: [zzz]")

	names := func(t *testing.T) []string {
		t.Helper()
		got := runPsProcess(t, "ps")
		require.Equal(t, 0, got.code, got.stderr)
		var names []string
		for _, h := range psHostsJSON(t, got.stdout) {
			names = append(names, fmt.Sprint(h["name"]))
		}
		return names
	}

	t.Run("no .rr.yaml", func(t *testing.T) {
		inEmptyProjectDir(t)
		assert.Equal(t, []string{"aaa", "dev", "zzz"}, names(t))
	})
	t.Run("a checkout without .rr.yaml inside a project's checkout", func(t *testing.T) {
		require.NoError(t, exec.Command("git", "init", "-q", ".").Run())
		require.NoError(t, exec.Command("git", "init", "-q", "inner").Run())
		t.Chdir("inner")
		assert.Equal(t, []string{"aaa", "dev", "zzz"}, names(t))
	})
}

// failedHostsJSON checks both streams and the single failure document.
func failedHostsJSON(t *testing.T, got rrExit, code string) []map[string]any {
	t.Helper()
	assert.Equal(t, 1, got.code)
	assert.Empty(t, got.stderr)
	var env struct {
		Success *bool
		Data    struct{ Hosts []map[string]any }
		Error   struct{ Code, Suggestion string }
	}
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &env), got.stdout)
	require.NotNil(t, env.Success)
	assert.False(t, *env.Success)
	assert.Equal(t, code, env.Error.Code)
	assert.Contains(t, env.Error.Suggestion, "error")
	assert.Contains(t, env.Error.Suggestion, "rr doctor")
	assert.NotContains(t, env.Error.Suggestion, "rr status")
	return env.Data.Hosts
}

func TestPs_NoHostAnswers(t *testing.T) {
	psProject(t, "hosts: [zzz, aaa]")

	got := runPsProcess(t, "ps")
	hosts := failedHostsJSON(t, got, "SSH_CONNECTION_FAILED")
	require.Len(t, hosts, 2)
	assert.Equal(t, "zzz", hosts[0]["name"])
	assert.Equal(t, "aaa", hosts[1]["name"])
	for _, h := range hosts {
		assert.Equal(t, "unreachable", h["status"])
		assert.Contains(t, h["error"], "connection refused")
		assert.Equal(t, []any{}, h["waiting"])
		assert.Equal(t, []any{}, h["holders"])
		assert.NotContains(t, h, "slots")
		assert.NotContains(t, h, "free_slots")
	}

	pretty := runPsProcess(t, "ps", "--pretty")
	assert.Equal(t, 1, pretty.code)
	assert.Equal(t, "◌ zzz: unreachable: connection refused\n◌ aaa: unreachable: connection refused\n", pretty.stdout)
	assert.Contains(t, pretty.stderr, "Couldn't reach any host")
}

func TestPs_InvalidInput(t *testing.T) {
	tests := []struct {
		name       string
		global     string
		args       []string
		wantCode   string
		wantStderr string
	}{
		{
			name:       "unknown host",
			global:     psGlobalConfig,
			args:       []string{"ps", "--host", "nope"},
			wantCode:   "HOST_NOT_FOUND",
			wantStderr: "nope",
		},
		{
			name:       "no hosts configured",
			global:     "version: 1\n",
			args:       []string{"ps"},
			wantCode:   "CONFIG_INVALID",
			wantStderr: "rr host add",
		},
		{
			name:       "slots that a host can't have",
			global:     "version: 1\nhosts:\n  dev:\n    local: true\n    slots: -1\n",
			args:       []string{"ps"},
			wantCode:   "CONFIG_INVALID",
			wantStderr: "slots is -1, but it needs to be a whole number from 1 to 1000",
		},
		{
			name:       "slots on a host that can't have them",
			global:     "version: 1\nhosts:\n  dev:\n    ssh: [dev]\n    dir: ~/rr/../app\n    slots: 2\n",
			args:       []string{"ps"},
			wantCode:   "CONFIG_INVALID",
			wantStderr: "a '..' in its dir",
		},
		{
			name:       "a host name without --host",
			global:     psGlobalConfig,
			args:       []string{"ps", "dev"},
			wantCode:   "CONFIG_INVALID",
			wantStderr: "rr ps --host dev",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeGlobalConfig(t, tt.global)
			inProject(t, "version: 1\n")
			got := runPsProcess(t, tt.args...)
			assert.Equal(t, 1, got.code)
			assert.Empty(t, got.stdout)
			assert.Equal(t, tt.wantCode, psErrorCode(t, got.stderr))
			assert.Contains(t, got.stderr, tt.wantStderr)
		})
	}
}

// Each host is only let go once both are connected, so asking them one after
// the other leaves the first waiting until rr gives up on it.
func TestPs_AsksHostsAtTheSameTime(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	bothConnected := make(chan struct{})
	go func() {
		first, err := listener.Accept()
		if err != nil {
			return
		}
		defer first.Close()
		second, err := listener.Accept()
		if err != nil {
			return
		}
		close(bothConnected)
		_ = second.Close()
	}()

	writePsGlobalConfig(t, fmt.Sprintf(`version: 1
hosts:
  aaa: {ssh: [%[1]q], dir: ~/rr/aaa}
  zzz: {ssh: [%[1]q], dir: ~/rr/zzz}
`, listener.Addr().String()))
	inProject(t, "version: 1\n")

	got := runPsProcess(t, "ps")

	assert.Equal(t, 1, got.code)
	select {
	case <-bothConnected:
	default:
		t.Fatalf("rr ps didn't connect to both hosts:\n%s", got.stdout)
	}
	hosts := failedHostsJSON(t, got, "SSH_CONNECTION_FAILED")
	require.Len(t, hosts, 2)
	for _, h := range hosts {
		assert.Equal(t, "unreachable", h["status"])
		assert.NotContains(t, h["error"], "didn't answer")
	}
}

// A hung server accepts connections and says nothing. The host next to it is
// still reported.
func TestPs_GivesUpOnASilentServer(t *testing.T) {
	psProject(t, "hosts: [dev]")
	listener, err := net.Listen("tcp", "127.0.0.1:0") // the OS accepts; nobody answers
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	answers := askWithin(t, 20*time.Second, map[string]config.Host{
		"hung": {SSH: []string{listener.Addr().String()}, Dir: "~/rr/app"},
		"dev":  {Local: true},
	}, t.TempDir())

	assert.Equal(t, "unreachable", answers["hung"].Status)
	assert.Contains(t, answers["hung"].Error, "within 100ms")
	assert.Equal(t, "free", answers["dev"].Status)
}

// A host can also freeze after it let rr in. Reading a pipe nobody writes to
// does the same to the lock's info file.
func TestPs_GivesUpOnAHostThatFreezes(t *testing.T) {
	psProject(t, "hosts: [dev]")
	defer func(d time.Duration) { psReadTimeout = d }(psReadTimeout)
	psReadTimeout = 900 * time.Millisecond
	lockBase := t.TempDir()
	info := filepath.Join(lockBase, "rr.lock", "info.json")
	require.NoError(t, os.Mkdir(filepath.Dir(info), 0o755))
	if out, err := exec.Command("mkfifo", info).CombinedOutput(); err != nil {
		t.Skipf("no mkfifo here: %s", out)
	}
	// Opening it for reading and writing ends the read that's still waiting.
	t.Cleanup(func() {
		if pipe, err := os.OpenFile(info, os.O_RDWR, 0); err == nil {
			_, _ = pipe.WriteString("{}\n")
			time.Sleep(50 * time.Millisecond)
			_ = pipe.Close()
		}
	})

	answers := askWithin(t, 20*time.Second, map[string]config.Host{"dev": {Local: true}}, lockBase)

	assert.Equal(t, "not_answering", answers["dev"].Status)
	assert.Contains(t, answers["dev"].Error, "'dev' didn't answer within 1s")
}

// askWithin asks every host with a probe timeout of 100ms, and fails the test
// when that takes longer than limit.
func askWithin(t *testing.T, limit time.Duration, hosts map[string]config.Host, lockBase string) map[string]PsHost {
	t.Helper()
	asked := make(chan []PsHost, 1)
	go func() {
		asked <- askHosts(slices.Sorted(maps.Keys(hosts)), hosts, config.LockConfig{Dir: lockBase}, 100*time.Millisecond)
	}()
	select {
	case answers := <-asked:
		byName := make(map[string]PsHost, len(answers))
		for i := range answers {
			byName[answers[i].Name] = answers[i]
		}
		return byName
	case <-time.After(limit):
		t.Fatal("still waiting for the hung host")
		return nil
	}
}

// droppedClient is a connection that died right after it was made.
type droppedClient struct{ *host.LocalClient }

func (droppedClient) Exec(string) (stdout, stderr []byte, exitCode int, err error) {
	return nil, nil, -1, stderrors.New("connection lost")
}

// The lock package reports a lock it couldn't look at as not held.
func TestPs_DroppedConnectionIsNotAFreeHost(t *testing.T) {
	conn := host.NewLocalHostConnection("dev", config.Host{Local: true})
	conn.Client = droppedClient{host.NewLocalClient()}

	got := readHost(conn, config.LockConfig{Dir: t.TempDir()})

	assert.Equal(t, "unreachable", got.Status)
	assert.Contains(t, got.Error, "connection lost")
}

func TestWritePsText(t *testing.T) {
	seconds := func(n int64) *int64 { return &n }
	number := func(n int) *int { return &n }
	answers := []PsHost{
		{Name: "gpu", Status: "busy",
			Holder: &PsRun{User: "sam", Hostname: "desk", Command: "rr test", Dir: "~/rr/app", PID: 41, AgeS: seconds(192), SameMachine: true},
			Waiting: []PsWaitingRun{
				{PsRun: PsRun{User: "ada", Hostname: "mini", Command: "cd api &&\n\tmake \x1b[2Jlint", Dir: "~/rr/web", PID: 11, AgeS: seconds(90)}},
				{PsRun: PsRun{PID: 12, AgeS: seconds(4)}, Resuming: true},
			}},
		{Name: "mini", Status: "free"},
		{Name: "old", Status: "busy"},
		{Name: "long", Status: "busy", Holder: &PsRun{Command: strings.Repeat("x", 100), PID: 7, AgeS: seconds(3725)}},
		{Name: "shared", Status: "busy", Slots: number(4),
			Holder: &PsRun{User: "sam", Hostname: "desk", Command: "rr test", Dir: "/srv/a", PID: 41, AgeS: seconds(192)},
			Holders: []PsHolder{
				{PsRun: PsRun{User: "sam", Hostname: "desk", Command: "rr test", Dir: "/srv/a", PID: 41, AgeS: seconds(192)}, Slots: []int{0, 2}},
				{Slots: []int{1}},
			},
			Waiting: []PsWaitingRun{
				{PsRun: PsRun{Command: "rr bench", PID: 12, AgeS: seconds(4)}, Exclusive: true},
				{PsRun: PsRun{Command: "rr lint", PID: 13, AgeS: seconds(2)}},
			}},
		{Name: "whole", Status: "busy", Slots: number(1), Holder: &PsRun{Command: "rr bench", PID: 7},
			Holders: []PsHolder{{PsRun: PsRun{Command: "rr bench", PID: 7}, Slots: []int{0}}},
			Waiting: []PsWaitingRun{{PsRun: PsRun{Command: "rr lint", PID: 13}, Exclusive: true}}}, // as on every host without slots
		{Name: "emptied", Status: "busy", Slots: number(1), configured: 4, Holder: &PsRun{Command: "rr bench", PID: 7},
			Holders: []PsHolder{{PsRun: PsRun{Command: "rr bench", PID: 7}, Slots: []int{0}}},
			Waiting: []PsWaitingRun{{PsRun: PsRun{Command: "rr bench", PID: 14}, Exclusive: true}}},
		{Name: "bare", Status: "unreachable", cause: errors.New(errors.ErrConfig, "Host 'bare' needs an address", "Add one.")},
	}

	var out bytes.Buffer
	require.NoError(t, writePsText(&out, answers))

	assert.Equal(t, `◆ gpu: busy for 3m12s: 'rr test' by sam@desk (pid 41, this machine) in ~/rr/app
    waiting for 1m30s: 'cd api && make [2Jlint' by ada@mini (pid 11) in ~/rr/web
    waiting to resume for 4s: a run (pid 12)
◇ mini: free
◆ old: busy, but its lock doesn't say who holds it
◆ long: busy for 1h2m5s: '`+strings.Repeat("x", 79)+`…' (pid 7)
◆ shared: busy, 3 of 4 slots used
    slots 0, 2 for 3m12s: 'rr test' by sam@desk (pid 41) in /srv/a
    slot 1: a run that doesn't say whose it is
    waiting for 4s, needs an empty host: 'rr bench' (pid 12)
    waiting for 2s: 'rr lint' (pid 13)
◆ whole: busy: 'rr bench' (pid 7)
    waiting: 'rr lint' (pid 13)
◆ emptied: busy: 'rr bench' (pid 7)
    waiting, needs an empty host: 'rr bench' (pid 14)
◌ bare: unreachable: Host 'bare' needs an address
`, out.String())
}

func TestSecondsSince(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	assert.Nil(t, secondsSince(time.Time{}, now), "an unknown start has no age")
	assert.EqualValues(t, 1, *secondsSince(now.Add(-1900*time.Millisecond), now))
	assert.EqualValues(t, 0, *secondsSince(now.Add(time.Minute), now), "a start on a clock ahead of ours")
}
