package parallel

import (
	"testing"

	"github.com/stretchr/testify/assert"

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
		{"unclean path", "out//x/../report.xml", "out/report.xml", true},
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

		{"absolute against relative", "/srv/app/report.xml", "report.xml", true},
		{"home against relative", "~/app/report.xml", "report.xml", true},
		{"home against absolute", "~/report.xml", "/tmp/out.xml", true},
		{"two absolute files", "/tmp/a.xml", "/tmp/b.xml", false},
		{"absolute file in a pulled directory", "/tmp/out/", "/tmp/out/a.xml", true},
		{"two files in the home directory", "~/a.xml", "~/b.xml", false},
		{"root with a wildcard", "/*.xml", "/tmp/b.xml", true},
		{"out of the project and back", "../app/report.xml", "report.xml", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := []config.PullItem{{Src: tt.a}}, []config.PullItem{{Src: tt.b}}
			assert.Equal(t, tt.want, pullsOverlap(a, b))
			assert.Equal(t, tt.want, pullsOverlap(b, a), "the other way around")
		})
	}
}

func TestPullsOverlap_AnyOfSeveralItems(t *testing.T) {
	junit := []config.PullItem{{Src: "junit.xml"}, {Src: "coverage/"}}
	assert.True(t, pullsOverlap(junit, []config.PullItem{{Src: "log.txt"}, {Src: "coverage/a.out"}}))
	assert.False(t, pullsOverlap(junit, []config.PullItem{{Src: "log.txt", Dest: "coverage"}}), "dest is on this machine")
	assert.False(t, pullsOverlap(junit, nil), "nothing to pull")
	assert.False(t, pullsOverlap(nil, nil))
}
