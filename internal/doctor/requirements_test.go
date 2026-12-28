package doctor

import (
	"testing"

	"github.com/rileyhilliard/rr/internal/host"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequirementsCheck_Run(t *testing.T) {
	tests := []struct {
		name            string
		reqs            []string
		missing         []string
		wantStatus      CheckStatus
		wantFixable     bool
		wantSuggestions []string
	}{
		{
			name:       "all satisfied passes",
			reqs:       []string{"make"},
			wantStatus: StatusPass,
		},
		{
			// rr run refuses to start on a missing requirement, so doctor fails too.
			name:            "missing installable tool fails and points to rr provision",
			reqs:            []string{"make", "jq"},
			missing:         []string{"jq"},
			wantStatus:      StatusFail,
			wantFixable:     true,
			wantSuggestions: []string{"rr provision --host box"},
		},
		{
			name:            "missing tool without installer fails",
			reqs:            []string{"not-a-real-tool"},
			missing:         []string{"not-a-real-tool"},
			wantStatus:      StatusFail,
			wantFixable:     false,
			wantSuggestions: []string{"Install the missing tools on box"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := sshtesting.NewMockClient("box")
			for _, tool := range tt.reqs {
				client.SetCommandResponse("command -v "+tool, sshtesting.CommandResponse{Stdout: []byte("/usr/bin/" + tool + "\n")})
			}
			for _, tool := range tt.missing {
				// A missing tool prints check.go's not-found marker and exits 0.
				client.SetCommandResponse("command -v "+tool, sshtesting.CommandResponse{Stdout: []byte("rr-require: not found\n")})
			}

			check := &RequirementsCheck{
				HostName:     "box",
				Conn:         &host.Connection{Name: "box", Client: client},
				Requirements: tt.reqs,
			}
			result := check.Run()

			assert.Equal(t, tt.wantStatus, result.Status, result.Message)
			assert.Equal(t, tt.wantFixable, result.Fixable)
			for _, s := range tt.wantSuggestions {
				assert.Contains(t, result.Suggestion, s)
			}
		})
	}
}

// The installer's own message says what's wrong, such as a CPU it has no
// download for. The exit code alone doesn't.
func TestRequirementsCheck_FixReportsInstallerError(t *testing.T) {
	client := sshtesting.NewMockClient("box")
	client.SetCommandResponse("command -v kubectl", sshtesting.CommandResponse{Stdout: []byte("rr-require: not found\n")})
	client.SetCommandResponse("uname -s", sshtesting.CommandResponse{Stdout: []byte("Linux\n")})
	client.SetCommandResponse(`dl\.k8s\.io`, sshtesting.CommandResponse{
		Stderr:   []byte("rr cannot install kubectl for CPU riscv64\n"),
		ExitCode: 1,
	})
	check := &RequirementsCheck{
		HostName:     "box",
		Conn:         &host.Connection{Name: "box", Client: client},
		Requirements: []string{"kubectl"},
	}

	err := check.Fix()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "installation exited with code 1: rr cannot install kubectl for CPU riscv64")
}
