package sshutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// What a host's ssh entry says beats ~/.ssh/config, as the command line does
// for ssh; what it leaves out still comes from the config.
func TestResolveSSHSettings_EntryWinsOverConfig(t *testing.T) {
	const config = "Host *\n  User bob\n  Port 2200\n"
	tests := []struct {
		name     string
		entry    string
		testUser string // RR_TEST_SSH_USER
		wantUser string
		wantPort string
	}{
		{name: "user and port in the entry", entry: "alice@10.0.0.5:2222", wantUser: "alice", wantPort: "2222"},
		{name: "only a user in the entry", entry: "alice@10.0.0.5", wantUser: "alice", wantPort: "2200"},
		{name: "only a port in the entry", entry: "10.0.0.5:2222", wantUser: "bob", wantPort: "2222"},
		{name: "port 22 written out", entry: "10.0.0.5:22", wantUser: "bob", wantPort: "22"},
		{name: "neither in the entry", entry: "10.0.0.5", wantUser: "bob", wantPort: "2200"},
		{name: "config still beats RR_TEST_SSH_USER", entry: "10.0.0.5", testUser: "ci", wantUser: "bob", wantPort: "2200"},
		{name: "entry beats RR_TEST_SSH_USER", entry: "alice@10.0.0.5", testUser: "ci", wantUser: "alice", wantPort: "2200"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withSSHConfig(t, config)
			t.Setenv("RR_TEST_SSH_USER", tt.testUser)

			settings := resolveSSHSettings(tt.entry)

			assert.Equal(t, "10.0.0.5", settings.hostname)
			assert.Equal(t, tt.wantUser, settings.user)
			assert.Equal(t, tt.wantPort, settings.port)
		})
	}
}

// The colons of a bare IPv6 address aren't a port separator.
func TestResolveSSHSettings_IPv6Entry(t *testing.T) {
	tests := []struct {
		entry       string
		wantUser    string
		wantAddress string
	}{
		{entry: "::1", wantUser: "local", wantAddress: "[::1]:22"},
		{entry: "fe80::1", wantUser: "local", wantAddress: "[fe80::1]:22"},
		{entry: "me@::1", wantUser: "me", wantAddress: "[::1]:22"},
		{entry: "[::1]", wantUser: "local", wantAddress: "[::1]:22"},
		{entry: "[::1]:2222", wantUser: "local", wantAddress: "[::1]:2222"},
		{entry: "me@[::1]:2222", wantUser: "me", wantAddress: "[::1]:2222"},
	}
	for _, tt := range tests {
		t.Run(tt.entry, func(t *testing.T) {
			withSSHConfig(t, "")
			t.Setenv("RR_TEST_SSH_USER", "")
			t.Setenv("USER", "local")

			settings := resolveSSHSettings(tt.entry)

			assert.Equal(t, tt.wantUser, settings.user)
			assert.Equal(t, tt.wantAddress, settings.address())
		})
	}
}
