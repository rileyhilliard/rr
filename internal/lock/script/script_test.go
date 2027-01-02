package script

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/lock/script/shelltest"
)

// everyCommand has each command that runs on a host, by the name on its first line.
// One whose text depends on its parameters is there with the longest.
func everyCommand() map[string]string {
	h := Host{Dir: "$HOME/it is/rr-locks", MutexWait: 10 * time.Second, MutexGrace: 3 * time.Second, RemovalGuard: time.Minute, TicketTTL: 20 * time.Second}
	info := []byte(`{"command":"printf 'it''s\n'"}`)
	run := Run{Dir: h.RunDir("0123"), Info: info}
	commands := map[string]string{}
	for _, cmd := range []string{
		h.Claim(info, "echo > key.1", "0123abcd"), h.RestoreInfo(info), h.UpdateInfo(h.LockDir(), info, info),
		h.ReadHolder(h.LockDir()), h.Touch(run.Dir, info, true), h.RemoveWhole(info, time.Minute, StopJobs), h.ReleaseWhole(info),
		h.ReadState("~/it's here", &Ticket{Name: "1-2-3", Content: "{}"}, false), h.JoinQueue("{}", 5, "2-3"),
		h.MakeDir(), h.DeleteLock(), h.CheckQueue(), h.DeleteTickets("1-2-3", "it's"), h.FindJobs([]string{h.LockDir(), run.Dir}),
		h.Join(Joining{Key: "0123", Dir: "/srv/it's", FoldedDir: "/srv/it's", Info: info, Group: info, Slots: 4, MakeJobKey: "echo > key.1", ComingBack: "0123abcd"}),
		h.AddSlot(run), h.DropSlot(run, 1), h.CloseEmpty(), h.RemoveRun(run, HasSlot(1), true), h.Retire(run, time.Minute),
		h.EndJobs(run, IsMarked("x"), StopJobs), h.GuardRemoval(run, `"$1/$2"`, `mv "$1/$2" "$1/gone"`, 90),
	} {
		first, _, _ := strings.Cut(cmd, "\n")
		commands[strings.TrimPrefix(first, namePrefix)] = cmd
	}
	return commands
}

func TestScripts_EveryFileIsACommandOrALibrary(t *testing.T) {
	commands := everyCommand()
	for path, text := range sources() {
		name := strings.TrimSuffix(filepath.Base(path), ".sh")
		if strings.HasPrefix(path, "commands/") {
			assert.Contains(t, commands, name)
			assert.Contains(t, commands[name], text, "%s runs its file", name)
			continue
		}
		used := slices.ContainsFunc(slices.Collect(maps.Values(commands)), func(cmd string) bool { return strings.Contains(cmd, text) })
		assert.True(t, used, "no command uses %s", path)
	}
}

func TestScripts_EveryShellCanReadThem(t *testing.T) {
	commands := everyCommand()
	shelltest.InEach(t, func(t *testing.T, shell string) {
		for name, cmd := range commands {
			out, err := exec.Command(shell, "-n", "-c", cmd).CombinedOutput()
			assert.NoError(t, err, "%s: %s", name, out)
			assert.Empty(t, string(out), name)
		}
	})
}

// shellcheck sees each command as the host gets it, so it also finds a variable that
// nothing sets, or that a library needs and the command doesn't have.
func TestScripts_Shellcheck(t *testing.T) {
	shellcheck, err := exec.LookPath("shellcheck")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("CI has to have shellcheck")
		}
		t.Skip("no shellcheck here")
	}
	for name, cmd := range everyCommand() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			check := exec.Command(shellcheck, "--shell=sh", "--format=gcc", "-") // with .shellcheckrc
			check.Stdin = strings.NewReader(cmd)
			out, err := check.CombinedOutput()
			assert.NoError(t, err, "%s", out)
		})
	}
}

// Comments stay here, so they can be as long as they need to be.
func TestScripts_AreSentWithoutComments(t *testing.T) {
	comment := regexp.MustCompile(`(?m)^\s*#.*$`)
	for name, cmd := range everyCommand() {
		assert.NotRegexp(t, comment, cmd, name)
	}
	entries, err := files.ReadDir("commands")
	require.NoError(t, err)
	for _, entry := range entries {
		text, err := files.ReadFile("commands/" + entry.Name())
		require.NoError(t, err)
		assert.Regexp(t, comment, string(text), "%s says what it does", entry.Name())
	}
}

// A login shell's startup files can print things around what a command says.
func TestParseState_SkipsWhatItDoesNotKnow(t *testing.T) {
	var skipped []string
	state := ParseState([]byte("Welcome!\ndir 2f61\nshared 2\nrun 5 r s1,0, d2f620a i7b7d 0123\nrun half\nticket i 2-b\nticket i7b7d 1-a\n"),
		func(line string) { skipped = append(skipped, line) })
	assert.Equal(t, State{
		Dir: "/a", Shared: true, Capacity: 2,
		Runs:    []SharedRun{{Key: "0123", Dir: "/b", Info: []byte("{}"), Age: 5 * time.Second, Slots: []int{0, 1}}},
		Tickets: []Ticket{{Name: "1-a", Content: "{}"}, {Name: "2-b"}},
	}, state)
	assert.Equal(t, []string{"Welcome!\n", "run half\n"}, skipped)
}
