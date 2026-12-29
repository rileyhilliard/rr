package cli

import (
	"os"
	"time"
)

// stopRepeat is how long the same stop can take to arrive twice. GNU timeout
// signals rr and then its whole process group, so rr gets two SIGTERMs.
const stopRepeat = 100 * time.Millisecond

// forceQuitOnNextStop is for after the first signal, while rr winds down. It
// returns when signals is closed.
func forceQuitOnNextStop(signals <-chan os.Signal) {
	first := time.Now()
	for range signals {
		if time.Since(first) >= stopRepeat {
			forceQuit()
		}
	}
}
