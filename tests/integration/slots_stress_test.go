package integration

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// stressClient is somebody who starts one run after the other from a worktree of
// their own.
type stressClient struct {
	machine *slotMachine
	dir     string
	run     *slotRun
	since   time.Time // when run was started
	job     string
	kill    bool // run gets killed as soon as its command has started
	killed  bool
}

// Six clients on two machines, three slots, and a random mix of runs that share,
// runs that want the host alone, and runs that are killed. The commands' own
// record says whether any two ever had what only one may have.
//
// A killed run is found dead by the next run of the same machine, so a client
// always comes back after one: otherwise the other machine would wait for
// lock.stale, as it should.
func TestSlots_Stress(t *testing.T) {
	const (
		length  = 15 * time.Second // new runs start for this long
		clients = 6
		slots   = 3
	)
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 0))

	h := newSlotHost(t, "")
	machines := []*slotMachine{h.machine(slots), h.machine(slots)}
	all := make([]*stressClient, clients)
	for i := range all {
		all[i] = &stressClient{machine: machines[i%len(machines)], dir: h.worktree(fmt.Sprintf("w%d", i))}
	}

	// Kinds of runs are dealt from a shuffled deck, so that every test run has
	// some of each.
	const share, alone, crash = "share", "alone", "crash"
	var deck []string
	deal := func() string {
		if len(deck) == 0 {
			deck = []string{share, share, share, share, alone, crash, crash}
			random.Shuffle(len(deck), func(i, j int) { deck[i], deck[j] = deck[j], deck[i] })
		}
		kind := deck[0]
		deck = deck[1:]
		return kind
	}

	started, killed, exclusive := 0, 0, 0
	startNext := func(c *stressClient, last bool) {
		started++
		c.job, c.since = fmt.Sprintf("job-%d", started), time.Now()
		c.kill, c.killed = false, false
		seconds := 0.2 + random.Float64()
		var flags []string
		switch {
		case started <= clients: // everybody's first run shares, for long enough to fill the host
			seconds = 3
		case last:
		default:
			switch deal() {
			case alone:
				flags = []string{"--exclusive"}
				exclusive++
			case crash:
				c.kill = true
			}
		}
		command := fmt.Sprintf("%s %.1f", h.job(c.job), seconds)
		c.run = c.machine.start(c.dir, slices.Concat([]string{"run"}, flags, []string{command})...)
	}
	for end := time.Now().Add(length); ; time.Sleep(50 * time.Millisecond) {
		over := time.Now().After(end)
		busy := 0
		for _, c := range all {
			switch {
			case c.run == nil && !over, c.killed:
				startNext(c, over)
			case c.run == nil:
				continue
			case c.run.hasExited():
				c.run.requireSuccess()
				c.run = nil
				if !over {
					startNext(c, false)
				}
			case c.kill && h.find(c.job) != nil:
				c.run.kill()
				c.killed = true
				killed++
			case time.Since(c.since) > slotPatience:
				h.failWith(c.job + " is still going")
			}
			if c.run != nil {
				busy++
			}
		}
		if over && busy == 0 {
			break
		}
	}

	jobs := h.requireSlotsKept()
	assert.Len(t, jobs, started, "every run got its turn")
	assert.Positive(t, exclusive)
	assert.Positive(t, killed)
	unfinished := 0
	for _, job := range jobs {
		if job.ended == 0 {
			unfinished++
		}
	}
	assert.LessOrEqual(t, unfinished, killed, "only killed runs don't get to the end of their command")
	most := mostAtOnce(h.jobs())
	t.Logf("%d runs, %d of them exclusive, %d killed, at most %d at once", started, exclusive, killed, most)
	assert.Equal(t, slots, most, "the slots were never all in use")
	h.requireHostFree()
}
