package exec

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSubdirCheck(t *testing.T) {
	tests := []struct {
		projectDir string
		path       string
		wantErr    bool
	}{
		{projectDir: "/srv/app", path: ""},
		{projectDir: "/srv/app", path: "."},
		{projectDir: "/srv/app", path: "sub"},
		{projectDir: "/srv/app/", path: "sub"},
		{projectDir: "/srv/app", path: "../app/sub"},
		{projectDir: "/srv/app", path: "..", wantErr: true},
		{projectDir: "/srv/app", path: "../app-old", wantErr: true},
		{projectDir: "/", path: "sub"},
		{projectDir: "~", path: "sub"},
		{projectDir: "~", path: "..", wantErr: true},
		{projectDir: "~/app", path: "sub"},
		{projectDir: "~/app", path: "..", wantErr: true},
		{projectDir: "~/app", path: "../../~/app", wantErr: true},
		{projectDir: "~", path: "../~", wantErr: true},
		{projectDir: "~/../shared", path: "sub"},
		{projectDir: "~/../shared", path: "..", wantErr: true},
		{projectDir: ".", path: "sub"},
		{projectDir: ".", path: "../sub", wantErr: true},
		{projectDir: "app", path: "sub"},
		{projectDir: "app", path: "../other", wantErr: true},
		{projectDir: "..", path: "sub"},
		{projectDir: "..", path: "..", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.projectDir+" and "+tt.path, func(t *testing.T) {
			err := Subdir{Path: tt.path, Explicit: true}.Check(tt.projectDir)
			if tt.wantErr {
				assert.ErrorContains(t, err, "escapes the remote project root")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// The cd works from wherever setup left the shell, so a relative project dir
// is anchored to home.
func TestSubdirEnter_StartsFromTheProjectRoot(t *testing.T) {
	for projectDir, want := range map[string]string{
		"/srv/app":    "cd '/srv/app/sub' && ",
		"/srv/app/":   "cd '/srv/app/sub' && ",
		"/":           "cd '/sub' && ",
		"~":           "cd ~/'sub' && ",
		"~/app":       "cd ~/'app/sub' && ",
		"~/../shared": "cd ~/'../shared/sub' && ",
		"app":         "cd ~/'app/sub' && ",
		".":           "cd ~/'sub' && ",
	} {
		t.Run(projectDir, func(t *testing.T) {
			for _, path := range []string{"sub", "gone/../sub"} {
				got := Subdir{Path: path, Explicit: true}.Enter(projectDir, "make")
				assert.Equal(t, want+ShellGroup("make"), got, path)
			}
		})
	}
}
