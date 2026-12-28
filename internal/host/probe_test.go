package host

import (
	"errors"
	"io/fs"
	"testing"
	"time"

	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/stretchr/testify/assert"
)

func TestCategorizeProbeError_Timeout(t *testing.T) {
	testCases := []string{
		"i/o timeout",
		"connection timeout",
		"dial tcp: timeout",
	}

	for _, errMsg := range testCases {
		err := categorizeProbeError("test-host", errors.New(errMsg))
		if err == nil {
			t.Errorf("categorizeProbeError(%q) returned nil", errMsg)
			continue
		}

		if err.Reason != ProbeFailTimeout {
			t.Errorf("categorizeProbeError(%q).Reason = %v, want ProbeFailTimeout", errMsg, err.Reason)
		}
	}
}

func TestCategorizeProbeError_Refused(t *testing.T) {
	err := categorizeProbeError("test-host", errors.New("connection refused"))
	if err == nil {
		t.Fatal("categorizeProbeError returned nil")
		return
	}

	if err.Reason != ProbeFailRefused {
		t.Errorf("Reason = %v, want ProbeFailRefused", err.Reason)
	}
}

func TestCategorizeProbeError_Unreachable(t *testing.T) {
	testCases := []string{
		"no route to host",
		"network is unreachable",
		"host is down",
	}

	for _, errMsg := range testCases {
		err := categorizeProbeError("test-host", errors.New(errMsg))
		if err == nil {
			t.Errorf("categorizeProbeError(%q) returned nil", errMsg)
			continue
		}

		if err.Reason != ProbeFailUnreachable {
			t.Errorf("categorizeProbeError(%q).Reason = %v, want ProbeFailUnreachable", errMsg, err.Reason)
		}
	}
}

func TestCategorizeProbeError_Auth(t *testing.T) {
	testCases := []string{
		"unable to authenticate",
		"no supported methods remain",
		"permission denied (publickey)",
		"authentication failed",
	}

	for _, errMsg := range testCases {
		err := categorizeProbeError("test-host", errors.New(errMsg))
		if err == nil {
			t.Errorf("categorizeProbeError(%q) returned nil", errMsg)
			continue
		}

		if err.Reason != ProbeFailAuth {
			t.Errorf("categorizeProbeError(%q).Reason = %v, want ProbeFailAuth", errMsg, err.Reason)
		}
	}
}

// "Permission denied" from this machine's file system isn't the host refusing
// the key.
func TestCategorizeProbeError_LocalPermissionIsNotAuth(t *testing.T) {
	err := categorizeProbeError("test-host", &fs.PathError{Op: "open", Path: "known_hosts", Err: fs.ErrPermission})
	assert.Equal(t, ProbeFailUnknown, err.Reason)
}

func TestCategorizeProbeError_HostKey(t *testing.T) {
	err := categorizeProbeError("test-host", errors.New("host key verification failed"))
	if err == nil {
		t.Fatal("categorizeProbeError returned nil")
		return
	}

	if err.Reason != ProbeFailHostKey {
		t.Errorf("Reason = %v, want ProbeFailHostKey", err.Reason)
	}
}

func TestCategorizeProbeError_Unknown(t *testing.T) {
	err := categorizeProbeError("test-host", errors.New("some random error"))
	if err == nil {
		t.Fatal("categorizeProbeError returned nil")
		return
	}

	if err.Reason != ProbeFailUnknown {
		t.Errorf("Reason = %v, want ProbeFailUnknown", err.Reason)
	}
}

func TestCategorizeProbeError_Nil(t *testing.T) {
	err := categorizeProbeError("test-host", nil)
	if err != nil {
		t.Errorf("categorizeProbeError(nil) = %v, want nil", err)
	}
}

func TestProbeError_Unwrap(t *testing.T) {
	cause := errors.New("underlying error")
	probeErr := &ProbeError{
		SSHAlias: "test",
		Reason:   ProbeFailTimeout,
		Cause:    cause,
	}

	unwrapped := probeErr.Unwrap()
	if unwrapped != cause {
		t.Errorf("Unwrap() = %v, want %v", unwrapped, cause)
	}
}

// The detail is one line: never a structured error's layout and advice, which
// can be a list of commands.
func TestProbeError_DetailOfAStructuredCause(t *testing.T) {
	encrypted := rrerrors.New(rrerrors.ErrSSH, "Found SSH key(s) but they're encrypted: id_a", "Add your key(s) to the agent:\n  ssh-add id_a")
	tests := []struct {
		name  string
		cause error
		want  string
	}{
		{"plain", errors.New("boom"), "boom"},
		{"structured", encrypted, "Found SSH key(s) but they're encrypted: id_a"},
		{"structured with a cause", rrerrors.WrapWithCode(errors.New("boom"), rrerrors.ErrSSH, "Couldn't connect", "Try ssh."), "boom"},
		{"structured in a structured one", rrerrors.WrapWithCode(encrypted, rrerrors.ErrSSH, "Couldn't connect", "Try ssh."), "Found SSH key(s) but they're encrypted: id_a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &ProbeError{SSHAlias: "dev", Reason: ProbeFailUnknown, Cause: tt.cause}
			assert.Equal(t, "probe dev failed: unknown error ("+tt.want+")", err.Error())
		})
	}
}

func TestProbeAll_EmptyList(t *testing.T) {
	results := ProbeAll([]string{}, 1*time.Second)
	if len(results) != 0 {
		t.Errorf("ProbeAll([]) returned %d results, want 0", len(results))
	}
}

func TestProbeResult_Fields(t *testing.T) {
	result := ProbeResult{
		SSHAlias: "test-host",
		Latency:  100 * time.Millisecond,
		Error:    nil,
		Success:  true,
	}

	if result.SSHAlias != "test-host" {
		t.Errorf("SSHAlias = %q, want 'test-host'", result.SSHAlias)
	}

	if result.Latency != 100*time.Millisecond {
		t.Errorf("Latency = %v, want 100ms", result.Latency)
	}

	if !result.Success {
		t.Error("Success should be true")
	}
}

func TestCategorizeProbeError_DNS(t *testing.T) {
	testCases := []string{
		"no such host",
		"lookup myhost.example.com: failed",
		"nodename nor servname provided",
		"name or service not known",
	}

	for _, errMsg := range testCases {
		err := categorizeProbeError("test-host", errors.New(errMsg))
		if err == nil {
			t.Errorf("categorizeProbeError(%q) returned nil", errMsg)
			continue
		}

		if err.Reason != ProbeFailDNS {
			t.Errorf("categorizeProbeError(%q).Reason = %v, want ProbeFailDNS", errMsg, err.Reason)
		}
	}
}

func TestCategorizeProbeError_ConnReset(t *testing.T) {
	testCases := []string{
		"connection reset by peer",
		"broken pipe",
	}

	for _, errMsg := range testCases {
		err := categorizeProbeError("test-host", errors.New(errMsg))
		if err == nil {
			t.Errorf("categorizeProbeError(%q) returned nil", errMsg)
			continue
		}

		if err.Reason != ProbeFailConnReset {
			t.Errorf("categorizeProbeError(%q).Reason = %v, want ProbeFailConnReset", errMsg, err.Reason)
		}
	}
}
