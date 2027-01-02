package parallel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestLocalWorker_ExecuteTask_Success(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "echo hello"}}
	hosts := map[string]config.Host{}
	resolved := &config.ResolvedConfig{
		Project: &config.Config{},
		Global:  &config.GlobalConfig{},
	}

	orchestrator := NewOrchestrator(tasks, hosts, nil, resolved, Config{})
	worker := &localWorker{orchestrator: orchestrator}

	task := TaskInfo{
		Name:    "test-task",
		Index:   0,
		Command: "echo hello",
	}

	result := worker.executeTask(context.Background(), task)

	assert.Equal(t, "test-task", result.TaskName)
	assert.Equal(t, 0, result.TaskIndex)
	assert.Equal(t, "local", result.Host)
	assert.Equal(t, 0, result.ExitCode)
	assert.Nil(t, result.Error)
	assert.Contains(t, string(result.Output), "hello")
	assert.True(t, result.Duration > 0)
}

func TestLocalWorker_ExecuteTask_Failure(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "exit 42"}}
	hosts := map[string]config.Host{}
	resolved := &config.ResolvedConfig{
		Project: &config.Config{},
		Global:  &config.GlobalConfig{},
	}

	orchestrator := NewOrchestrator(tasks, hosts, nil, resolved, Config{})
	worker := &localWorker{orchestrator: orchestrator}

	task := TaskInfo{
		Name:    "failing-task",
		Index:   1,
		Command: "exit 42",
	}

	result := worker.executeTask(context.Background(), task)

	assert.Equal(t, "failing-task", result.TaskName)
	assert.Equal(t, 1, result.TaskIndex)
	assert.Equal(t, "local", result.Host)
	assert.Equal(t, 42, result.ExitCode)
	assert.True(t, result.Duration > 0)
}

func TestLocalWorker_ExecuteTask_WithEnv(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "echo $MY_TEST_VAR"}}
	hosts := map[string]config.Host{}
	resolved := &config.ResolvedConfig{
		Project: &config.Config{},
		Global:  &config.GlobalConfig{},
	}

	orchestrator := NewOrchestrator(tasks, hosts, nil, resolved, Config{})
	worker := &localWorker{orchestrator: orchestrator}

	task := TaskInfo{
		Name:    "env-task",
		Index:   0,
		Command: "echo $MY_TEST_VAR",
		Env: map[string]string{
			"MY_TEST_VAR": "test_value_123",
		},
	}

	result := worker.executeTask(context.Background(), task)

	assert.Equal(t, 0, result.ExitCode)
	assert.Contains(t, string(result.Output), "test_value_123")
}

func TestLocalWorker_ExecuteTask_WithWorkDir(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "pwd"}}
	hosts := map[string]config.Host{}
	resolved := &config.ResolvedConfig{
		Project: &config.Config{},
		Global:  &config.GlobalConfig{},
	}

	orchestrator := NewOrchestrator(tasks, hosts, nil, resolved, Config{})
	worker := &localWorker{orchestrator: orchestrator}

	task := TaskInfo{
		Name:    "workdir-task",
		Index:   0,
		Command: "pwd",
		WorkDir: "/tmp",
	}

	result := worker.executeTask(context.Background(), task)

	assert.Equal(t, 0, result.ExitCode)
	assert.Contains(t, string(result.Output), "/tmp")
}

func TestLocalWorker_ExecuteTask_WithSetup(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "echo done"}}
	hosts := map[string]config.Host{}
	resolved := &config.ResolvedConfig{
		Project: &config.Config{},
		Global:  &config.GlobalConfig{},
	}

	orchestrator := NewOrchestrator(tasks, hosts, nil, resolved, Config{
		Setup: "export SETUP_RAN=true",
	})
	worker := &localWorker{orchestrator: orchestrator}

	task := TaskInfo{
		Name:    "setup-task",
		Index:   0,
		Command: "echo done",
	}

	result := worker.executeTask(context.Background(), task)

	assert.Equal(t, 0, result.ExitCode)
	assert.Contains(t, string(result.Output), "done")
}

func TestLocalWorker_ExecuteTask_SetupFailure(t *testing.T) {
	tasks := []TaskInfo{{Name: "test", Command: "echo should not run"}}
	hosts := map[string]config.Host{}
	resolved := &config.ResolvedConfig{
		Project: &config.Config{},
		Global:  &config.GlobalConfig{},
	}

	orchestrator := NewOrchestrator(tasks, hosts, nil, resolved, Config{
		Setup: "exit 1",
	})
	worker := &localWorker{orchestrator: orchestrator}

	task := TaskInfo{
		Name:    "setup-fail-task",
		Index:   0,
		Command: "echo should not run",
	}

	result := worker.executeTask(context.Background(), task)

	assert.NotEqual(t, 0, result.ExitCode)
	assert.NotNil(t, result.Error)
	assert.NotContains(t, string(result.Output), "should not run")
}

func TestTaskInfo_ID(t *testing.T) {
	info := TaskInfo{
		Name:  "test-task",
		Index: 5,
	}

	assert.Equal(t, "test-task#5", info.ID())
}

// TestResolveWorkDir tests the resolveWorkDir helper function that determines
// the sync directory. This is the core fix for issue #163.
func TestResolveWorkDir(t *testing.T) {
	tests := []struct {
		name     string
		resolved *config.ResolvedConfig
		expected string
	}{
		{
			name: "uses ProjectRoot when set",
			resolved: &config.ResolvedConfig{
				ProjectRoot: "/home/user/myproject",
				Project:     &config.Config{},
				Global:      &config.GlobalConfig{},
			},
			expected: "/home/user/myproject",
		},
		{
			name: "returns empty when ProjectRoot is empty",
			resolved: &config.ResolvedConfig{
				ProjectRoot: "",
				Project:     &config.Config{},
				Global:      &config.GlobalConfig{},
			},
			expected: "",
		},
		{
			name:     "returns empty when resolved is nil",
			resolved: nil,
			expected: "",
		},
		{
			name: "handles absolute path",
			resolved: &config.ResolvedConfig{
				ProjectRoot: "/var/lib/app",
			},
			expected: "/var/lib/app",
		},
		{
			name: "handles path with spaces",
			resolved: &config.ResolvedConfig{
				ProjectRoot: "/home/user/my project",
			},
			expected: "/home/user/my project",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resolveWorkDir(tt.resolved)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// A host that accepts connections but never answers is given up on after the
// configured probe_timeout, as in a single run.
func TestHostWorker_ConnectsWithProbeTimeout(t *testing.T) {
	// A key of its own, since rr doesn't dial at all without one.
	home := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	key := filepath.Join(home, "id_ed25519")
	require.NoError(t, os.WriteFile(key, pem.EncodeToMemory(block), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("RR_TEST_SSH_KEY", key)

	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { silent.Close() })
	box := config.Host{SSH: []string{silent.Addr().String()}}
	resolved := &config.ResolvedConfig{Global: &config.GlobalConfig{
		Defaults: config.GlobalDefaults{ProbeTimeout: 300 * time.Millisecond},
	}}
	worker := &hostWorker{
		orchestrator: NewOrchestrator(nil, map[string]config.Host{"box": box}, nil, resolved, Config{}),
		hostName:     "box",
		host:         box,
	}

	err = worker.ensureConnection(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "within 300ms")
}

func TestConnectTimeout(t *testing.T) {
	configured := &config.ResolvedConfig{Global: &config.GlobalConfig{
		Defaults: config.GlobalDefaults{ProbeTimeout: 5 * time.Second},
	}}
	tests := []struct {
		name     string
		flag     time.Duration
		resolved *config.ResolvedConfig
		want     time.Duration
	}{
		{name: "the flag wins over the config", flag: 9 * time.Second, resolved: configured, want: 9 * time.Second},
		{name: "the config without a flag", resolved: configured, want: 5 * time.Second},
		{name: "the default without either", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, connectTimeout(Config{ProbeTimeout: tt.flag}, tt.resolved))
		})
	}
}

// TestHostWorker_FullCommand_MergesEnvAndSetup checks that parallel subtasks
// get the same env and setup merge as single tasks: host env < defaults env
// < task env, and host setup_commands then defaults.setup.
func TestHostWorker_FullCommand_MergesEnvAndSetup(t *testing.T) {
	project := &config.Config{Defaults: config.ProjectDefaults{
		Env:   map[string]string{"FROM_DEFAULTS": "d"},
		Setup: []string{"source .venv/bin/activate"},
	}}

	tests := []struct {
		name     string
		resolved *config.ResolvedConfig
		taskEnv  map[string]string
		want     string
	}{
		{
			name:     "host, defaults and task layers",
			resolved: &config.ResolvedConfig{Project: project},
			taskEnv:  map[string]string{"FROM_TASK": "t"},
			want:     "cd '/srv/app' && { source ~/.profile\n} && { source .venv/bin/activate\n} && export FROM_DEFAULTS=\"d\" && export FROM_HOST=\"h\" && export FROM_TASK=\"t\" && { make test\n}",
		},
		{
			name:     "setup step with no task env still gets host and defaults",
			resolved: &config.ResolvedConfig{Project: project},
			want:     "cd '/srv/app' && { source ~/.profile\n} && { source .venv/bin/activate\n} && export FROM_DEFAULTS=\"d\" && export FROM_HOST=\"h\" && { make test\n}",
		},
		{
			name: "no project config",
			want: "cd '/srv/app' && { source ~/.profile\n} && export FROM_HOST=\"h\" && { make test\n}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &hostWorker{
				orchestrator: &Orchestrator{resolved: tt.resolved},
				hostName:     "box",
				host: config.Host{
					Env:           map[string]string{"FROM_HOST": "h"},
					SetupCommands: []string{"source ~/.profile"},
				},
			}
			assert.Contains(t, w.fullCommand("make test", tt.taskEnv, "/srv/app", uncoordinated), tt.want)
		})
	}
}

// TestHostWorker_FullCommand_TaskEnvWins checks precedence when all three
// layers set the same key.
func TestHostWorker_FullCommand_TaskEnvWins(t *testing.T) {
	w := &hostWorker{
		orchestrator: &Orchestrator{resolved: &config.ResolvedConfig{Project: &config.Config{
			Defaults: config.ProjectDefaults{Env: map[string]string{"K": "defaults"}},
		}}},
		host: config.Host{Env: map[string]string{"K": "host"}},
	}
	assert.Contains(t, w.fullCommand("run", map[string]string{"K": "task"}, "", uncoordinated), `export K="task" &&`)
	assert.Contains(t, w.fullCommand("run", nil, "", uncoordinated), `export K="defaults" &&`)
}

// TestLocalWorker_DefaultsEnvAndSetup checks local parallel runs get
// defaults.env and defaults.setup like local single tasks do.
func TestLocalWorker_DefaultsEnvAndSetup(t *testing.T) {
	resolved := &config.ResolvedConfig{
		Project: &config.Config{Defaults: config.ProjectDefaults{
			Env:   map[string]string{"RR_DEF": "from-defaults", "RR_OVERRIDE": "defaults"},
			Setup: []string{"export RR_SETUP=from-setup"},
		}},
		Global: &config.GlobalConfig{},
	}
	orchestrator := NewOrchestrator(nil, map[string]config.Host{}, nil, resolved, Config{})
	worker := &localWorker{orchestrator: orchestrator}

	result := worker.executeTask(context.Background(), TaskInfo{
		Name:    "t",
		Command: `echo "$RR_DEF $RR_SETUP $RR_OVERRIDE"`,
		Env:     map[string]string{"RR_OVERRIDE": "task"},
	})

	require.Equal(t, 0, result.ExitCode, string(result.Output))
	assert.Contains(t, string(result.Output), "from-defaults from-setup task")
}

// TestLocalWorker_EnvExpandsLikeSingleTasks checks a local parallel subtask
// gets env through the same shell exports as a single task, so a value like
// "$HOME/bin:$PATH" expands instead of arriving literally.
func TestLocalWorker_EnvExpandsLikeSingleTasks(t *testing.T) {
	t.Setenv("HOME", "/home/rr-test")
	resolved := &config.ResolvedConfig{
		Project: &config.Config{Defaults: config.ProjectDefaults{
			Env: map[string]string{"RR_PATH": "$HOME/bin"},
		}},
		Global: &config.GlobalConfig{},
	}
	orchestrator := NewOrchestrator(nil, map[string]config.Host{}, nil, resolved, Config{})
	worker := &localWorker{orchestrator: orchestrator}

	result := worker.executeTask(context.Background(), TaskInfo{
		Name:    "t",
		Command: `echo "$RR_PATH|$RR_MSG"`,
		Env:     map[string]string{"RR_MSG": "say \"hi\" `nope`"},
	})

	require.Equal(t, 0, result.ExitCode, string(result.Output))
	assert.Equal(t, "/home/rr-test/bin|say \"hi\" `nope`\n", string(result.Output))
}

// TestLocalWorker_SetupStepSeesDefaults checks the parallel `setup:` step runs
// after defaults.setup with defaults.env applied, locally as well as remote.
func TestLocalWorker_SetupStepSeesDefaults(t *testing.T) {
	resolved := &config.ResolvedConfig{
		Project: &config.Config{Defaults: config.ProjectDefaults{
			Env:   map[string]string{"RR_DEF": "yes"},
			Setup: []string{"export RR_SETUP=yes"},
		}},
		Global: &config.GlobalConfig{},
	}
	orchestrator := NewOrchestrator(nil, map[string]config.Host{}, nil, resolved, Config{
		Setup: `test "$RR_DEF" = yes && test "$RR_SETUP" = yes`,
	})
	worker := &localWorker{orchestrator: orchestrator}

	result := worker.executeTask(context.Background(), TaskInfo{Name: "t", Command: "true"})

	assert.Equal(t, 0, result.ExitCode)
	assert.NoError(t, result.Error)
}

// TestHostWorker_SyncOptions checks the worker asks the caller for sync
// options for its own host, so parallel syncs get the same invalidation,
// provenance and prune callbacks as single runs, and says whether the host is
// locked, which decides if the sync may prune.
func TestHostWorker_SyncOptions(t *testing.T) {
	var gotHost string

	tests := []struct {
		name     string
		cfg      Config
		hostLock *lock.Lock
		wantIdle time.Duration
		wantHost string
	}{
		{
			name: "callback set",
			cfg: Config{SyncOptions: func(hostName string) *rrsync.SyncOptions {
				gotHost = hostName
				return &rrsync.SyncOptions{PruneIdleAfter: time.Hour}
			}},
			hostLock: &lock.Lock{},
			wantIdle: time.Hour,
			wantHost: "gpu-box",
		},
		{
			name: "no callback and no lock",
		},
		{
			name:     "no options from the callback",
			cfg:      Config{SyncOptions: func(string) *rrsync.SyncOptions { return nil }},
			hostLock: &lock.Lock{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotHost = ""
			w := &hostWorker{orchestrator: &Orchestrator{config: tt.cfg}, hostName: "gpu-box", hostLock: tt.hostLock}
			opts := w.syncOptions()
			assert.Equal(t, tt.hostLock != nil, opts.GuardRemoval != nil)
			opts.GuardRemoval = nil
			assert.Equal(t, &rrsync.SyncOptions{PruneIdleAfter: tt.wantIdle}, opts)
			assert.Equal(t, tt.wantHost, gotHost)
		})
	}
}

// A subtask stopped by its timeout exits 124, as a single task does.
func TestLocalWorker_TimeoutExitCode(t *testing.T) {
	resolved := &config.ResolvedConfig{Project: &config.Config{}, Global: &config.GlobalConfig{}}
	worker := &localWorker{orchestrator: NewOrchestrator(nil, map[string]config.Host{}, nil, resolved, Config{})}

	result := worker.executeTask(context.Background(), TaskInfo{
		Name: "t", Command: "exec sleep 30", Timeout: 200 * time.Millisecond,
	})

	require.ErrorIs(t, result.Error, context.DeadlineExceeded)
	assert.Equal(t, config.TimeoutExitCode, result.ExitCode)
}

func TestConnectWithin_StopsWithTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := connectWithin(time.Minute)(ctx, "box", config.Host{SSH: []string{"box.invalid"}})
	assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
}
