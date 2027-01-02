package parallel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

func TestPullsOverlap(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"same file", "report.xml", "report.xml", true},
		{"same file in another case", "Report.xml", "report.xml", true},
		{"same file in another Unicode form", "caf\u00e9.xml", "cafe\u0301.xml", true},
		{"two files", "a.xml", "b.xml", false},
		{"file in a pulled directory", "reports", "reports/a.xml", true},
		{"two directories with a common prefix", "reports", "reports-old", false},
		{"two files of one directory", "reports/a.xml", "reports/b.xml", false},
		{"leading ./", "./report.xml", "report.xml", true},
		{"trailing slash", "reports/", "reports", true},
		{"unclean path", "out//./report.xml", "out/report.xml", true},
		{"the whole project", ".", "report.xml", true},

		{"wildcard over the file", "reports/*.xml", "reports/a.xml", true},
		{"wildcard over the file in another case", "Reports/*.xml", "reports/a.xml", true},
		{"wildcard in another directory", "reports/*.xml", "coverage/a.xml", false},
		{"wildcard inside a pulled directory", "reports/*.xml", "reports", true},
		{"directory with a name the wildcard's begins with", "reports/*.xml", "report", false},
		{"wildcard over a directory around the file", "rep*", "reports/a.xml", true},
		{"wildcard within a name", "report-*.xml", "report-1.xml", true},
		{"two numbered wildcards", "report-1-*.xml", "report-2-*.xml", false},
		{"one wildcard begins with the other", "reports/*", "reports/junit-*.xml", true},
		{"question mark", "report-?.xml", "report-1.xml", true},
		{"bracket", "report-[12].xml", "report-3.xml", true},
		{"wildcard after ./", "./reports/*.xml", "reports/a.xml", true},
		{"wildcard at the start", "*.xml", "coverage/a.out", true},

		// Every path is in the project directory on the host.
		{"leading slash", "/out/report.xml", "out/report.xml", true},
		{"leading slash and another file", "/tmp/a.xml", "tmp/b.xml", false},
		{"two files in a directory named ~", "~/a.xml", "~/b.xml", false},
		{"leading slash with a wildcard", "/*.xml", "/tmp/b.xml", true},
		{"out of the project and back", "../app/report.xml", "report.xml", true},
		{"up again, which a link could make another place", "a/../b.xml", "report.xml", true},
		{"up after a wildcard", "a/*/../../report.xml", "report.xml", true},
		{"any number of directories down", "reports/1/**/*.xml", "reports/2/**/*.xml", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sourcesOf(tt.a), sourcesOf(tt.b)
			assert.Equal(t, tt.want, pullsOverlap(a, b))
			assert.Equal(t, tt.want, pullsOverlap(b, a), "the other way around")
		})
	}
}

func TestPullsOverlap_AnyOfSeveralItems(t *testing.T) {
	junit := sourcesOf("junit.xml", "coverage/")
	assert.True(t, pullsOverlap(junit, sourcesOf("log.txt", "coverage/a.out")))
	toCoverage := pullSources([]config.PullItem{{Src: "log.txt", Dest: "coverage"}}, "")
	assert.False(t, pullsOverlap(junit, toCoverage), "dest is on this machine")
	assert.False(t, pullsOverlap(junit, nil), "nothing to pull")
	assert.False(t, pullsOverlap(nil, nil))
}

// sourcesOf is the sources of a task with these paths in its pull.
func sourcesOf(paths ...string) []pullSource { return sourcesIn("", paths...) }

// sourcesIn is sourcesOf for the project in dir.
func sourcesIn(dir string, paths ...string) []pullSource {
	items := make([]config.PullItem, len(paths))
	for i, src := range paths {
		items[i].Src = src
	}
	return pullSources(items, dir)
}

func TestPullsOverlap_ThroughSymlinks(t *testing.T) {
	project := filepath.Join(t.TempDir(), "link-to-project")
	require.NoError(t, os.Symlink(t.TempDir(), project))
	require.NoError(t, os.MkdirAll(filepath.Join(project, "out", "web"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(project, "out", "1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(project, "out", "2"), 0o755))
	for name, target := range map[string]string{
		"current":      "reports", // which is only on the host
		"latest":       "current",
		"out/web/up":   "../../reports",
		"report.xml":   "reports/a.xml",
		"elsewhere":    "/srv/reports",
		"elsewhere-2":  "/srv/other",
		"out/1/last":   "run-3",
		"out/2/shared": "../../reports",
		"circle":       "circle",
		"out/Current2": "../current",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(project, name)))
	}
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"linked directory", "reports/a.xml", "current/a.xml", true},
		{"other file through a link", "reports/a.xml", "current/b.xml", false},
		{"link to a link", "reports/a.xml", "latest/a.xml", true},
		{"link that goes up", "reports/a.xml", "out/web/up/a.xml", true},
		{"linked file", "reports/a.xml", "report.xml", true},
		{"the whole directory", "reports/", "current", true},
		{"wildcard behind a link", "reports/a.xml", "latest/*.xml", true},
		{"two wildcards", "reports/web-*.xml", "current/api-*.xml", false},
		{"up from a link, on a host", "other/a.xml", "out/web/up/../other/a.xml", true},
		{"up from a link, on this machine", "out/web/a.xml", "out/web/up/../a.xml", true},
		{"link out of the project, which could lead anywhere", "reports/a.xml", "elsewhere/a.xml", true},
		{"two links to absolute paths, which could be links themselves", "elsewhere/a.xml", "elsewhere-2/a.xml", true},
		{"leading slash before a link", "/current/a.xml", "reports/a.xml", true},
		{"circle", "reports/a.xml", "circle/a.xml", true},

		{"wildcard that matches a link", "cur*/a.xml", "reports/a.xml", true},
		{"set that matches a link", "[!x]urrent/a.xml", "reports/a.xml", true},
		{"wildcard that matches a linked file", "repor?.xml", "reports/a.xml", true},
		{"link below a wildcard", "out/*/up/a.xml", "reports/a.xml", true},
		{"wildcard that matches links below another", "out/*/sh*/a.xml", "reports/a.xml", true},
		{"wildcard over a link that stays there", "out/1/*", "out/web/a.xml", false},
		{"wildcard that matches no link", "out/w*/a.xml", "reports/a.xml", false},
		{"links any number of directories down", "out/**/a.xml", "reports/a.xml", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sourcesIn(project, tt.a), sourcesIn(project, tt.b)
			assert.Equal(t, tt.want, pullsOverlap(a, b))
			assert.Equal(t, tt.want, pullsOverlap(b, a), "the other way around")
		})
	}
}
