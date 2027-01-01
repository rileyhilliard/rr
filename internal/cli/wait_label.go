package cli

// What the spinner of a waiting run says in --pretty.

import (
	"fmt"
	"os"
	"time"

	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"

	"github.com/rileyhilliard/rr/internal/ui"
)

// spinnerFrameWidth is how many columns a spinner needs besides its label. Its
// symbol, space and dots are 5. The rest is for the codes that color the symbol:
// to clear a frame, the spinner writes a space for each of those too.
const spinnerFrameWidth = 29

// stdoutWidth is how many columns stdout's terminal has, or 0 when stdout isn't
// one. A var so tests can have a terminal.
var stdoutWidth = func() int {
	width, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0
	}
	return width
}

// waitLabel keeps the label of a waiting run's spinner on one line. A longer one
// would scroll the terminal with every frame.
type waitLabel struct {
	printed bool // the reason has a line of its own
}

// show says why the run waits: in spinner's label if that fits, or else on a line
// that it prints once, with short as the label. Without a terminal nothing is
// redrawn, so there everything fits.
func (l *waitLabel) show(spinner *ui.Spinner, reason, short string) {
	if width := stdoutWidth(); width == 0 || lipgloss.Width(reason)+spinnerFrameWidth <= width {
		spinner.SetLabel(reason)
		return
	}
	if !l.printed {
		l.printed = true
		printSpinnerNotice(reason)
	}
	spinner.SetLabel(short)
}

// shortWait says that a run waits, and not why.
func shortWait(notices []lockWaitNotice, timeout time.Duration) string {
	awaited := fmt.Sprintf("one of %d hosts", len(notices))
	if len(notices) == 1 {
		awaited = notices[0].host
	}
	return fmt.Sprintf("Waiting up to %s for %s", timeout, awaited)
}
