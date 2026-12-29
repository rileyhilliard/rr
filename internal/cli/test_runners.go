package cli

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/rileyhilliard/rr/internal/util"
)

// testRunner is what rr knows about a test runner's command line. An argument
// it doesn't list could take the next word as its value, or choose tests in
// some other way, so rr draws no conclusion from a command that has one.
type testRunner struct {
	subcommands []string // words that can come first and aren't a path
	filters     []string // choose tests by name, with a value
	values      []string // take a value, and don't change which tests run
	switches    []string // take no value, and don't change which tests run
	// regexPaths is set when the runner reads a path as a regular expression.
	regexPaths bool
	// noPathWith has characters that the runner doesn't accept in a path.
	noPathWith string
}

var (
	vitestRunner = testRunner{
		subcommands: []string{"run", "watch", "dev"},
		filters:     []string{"-t", "--testNamePattern"},
		// --silent takes the word after it, a test file too.
		values: []string{
			"--reporter", "--outputFile", "--pool", "--maxWorkers", "--minWorkers", "--retry", "--bail",
			"--testTimeout", "--hookTimeout", "--config", "-c", "--silent",
		},
		// It ignores what comes after "--".
		switches: []string{"--run", "--passWithNoTests", "--coverage", "--shard=1/1"},
	}
	jestRunner = testRunner{
		filters: []string{"-t", "--testNamePattern"},
		values:  []string{"--reporters", "--maxWorkers", "-w", "--testTimeout", "--config", "-c"},
		switches: []string{
			"--ci", "--runInBand", "-i", "--passWithNoTests", "--silent", "--coverage", "--verbose", "--shard=1/1", "--",
		},
		regexPaths: true,
	}
	pytestRunner = testRunner{
		filters: []string{"-k", "-m"},
		values: []string{
			"-n", "--numprocesses", "--tb", "--maxfail", "--durations", "--cov", "--cov-report", "--timeout",
			"--junitxml", "--junit-xml", "--color", "-W", "-p", "-c", "--log-level",
		},
		switches: []string{"-q", "-qq", "-v", "-vv", "-x", "-s", "-l", "-ra", "--quiet", "--verbose", "--exitfirst", "--no-header", "--"},
		// It takes "[" for the start of a test's parameters.
		noPathWith: "[",
	}
	playwrightRunner = testRunner{
		filters: []string{"-g", "--grep"},
		values: []string{
			"--reporter", "--workers", "-j", "--retries", "--timeout", "--max-failures", "--output", "--trace",
			"--config", "-c",
		},
		switches:   []string{"-x", "--quiet", "--headed", "--fully-parallel", "--forbid-only", "--pass-with-no-tests", "--shard=1/1"},
		regexPaths: true,
	}
	bunTestRunner = testRunner{
		filters:  []string{"-t", "--test-name-pattern"},
		values:   []string{"--timeout", "--reporter", "--reporter-outfile"},
		switches: []string{"--coverage"},
	}
	goTestRunner = testRunner{
		filters:  []string{"-run", "--run", "-test.run", "--test.run"},
		values:   []string{"-count", "-timeout", "-p", "-parallel", "-tags", "-cpu", "-coverprofile", "-covermode"},
		switches: []string{"-v", "-race", "-short", "-cover", "-json", "-failfast"},
	}
)

// findTestRunner returns the runner that a command names, and the words before
// and after its name. It's nil when there's none, or more than one word that
// could be it, as in "docker exec jest npx vitest".
func findTestRunner(words []string) (runner *testRunner, before, after []string) {
	for i, word := range words {
		name, _, _ := strings.Cut(filepath.Base(word), "@") // vitest@3.2.4
		length := 1
		var found *testRunner
		switch name {
		case "vitest":
			found = &vitestRunner
		case "jest":
			found = &jestRunner
		case "pytest", "py.test":
			found = &pytestRunner
		case "playwright", "bun", "go":
			if i+1 == len(words) || words[i+1] != "test" {
				continue
			}
			found = map[string]*testRunner{"playwright": &playwrightRunner, "bun": &bunTestRunner, "go": &goTestRunner}[name]
			length = 2
		default:
			continue
		}
		if runner != nil {
			return nil, nil, nil
		}
		runner, before, after = found, words[:i], words[i+length:]
	}
	return runner, before, after
}

// testChoice is an argument that chooses which tests run. flag is empty for a path.
type testChoice struct{ flag, value string }

// choices lists the arguments that choose tests, in order. known is false when
// there are others that rr can't tell the effect of.
func (r *testRunner) choices(arguments []string) (choices []testChoice, known bool) {
	if len(arguments) > 0 && slices.Contains(r.subcommands, arguments[0]) {
		arguments = arguments[1:]
	}
	for i := 0; i < len(arguments); i++ {
		word := arguments[i]
		flag, value, hasValue := strings.Cut(word, "=")
		switch {
		case !strings.HasPrefix(word, "-"):
			choices = append(choices, testChoice{value: word})
		case slices.Contains(r.switches, word):
		case slices.Contains(r.filters, flag):
			if !hasValue {
				if i++; i == len(arguments) {
					return nil, false
				}
				value = arguments[i]
			}
			choices = append(choices, testChoice{flag, value})
		case slices.Contains(r.values, flag):
			if !hasValue && i+1 < len(arguments) && !strings.HasPrefix(arguments[i+1], "-") {
				i++
			}
		default:
			return nil, false
		}
	}
	return choices, true
}

// testSelection is everything in command that chose which tests to run, as
// written there, and what to check about it. It's empty when that's nothing, or
// when rr can't tell: naming one argument while another is at fault would send
// the reader the wrong way.
func testSelection(command string) (selection, check string) {
	runner, _, after := findTestRunner(commandWords(command))
	if runner == nil {
		return "", ""
	}
	choices, known := runner.choices(after)
	if !known {
		return "", ""
	}
	var words []string
	var path, filter bool
	for _, choice := range choices {
		value := util.ShellQuote(choice.value)
		if choice.flag == "" {
			path = true
			words = append(words, value)
		} else {
			filter = true
			words = append(words, choice.flag+" "+value)
		}
	}
	switch {
	case path && filter:
		check = "path and the filter"
	case filter:
		check = "filter"
	case path && runner != &goTestRunner: // a Go package can be there and have no tests
		check = "path"
	default:
		return "", ""
	}
	return strings.Join(words, " "), check
}
