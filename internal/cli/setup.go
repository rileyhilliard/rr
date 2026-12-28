package cli

import (
	stderrors "errors"
	"fmt"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/setup"
	"github.com/rileyhilliard/rr/internal/tty"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// SetupOptions holds options for the setup command.
type SetupOptions struct {
	Host           string // Host to set up: a configured host's name, or an SSH target
	NonInteractive bool   // Fail with what to do instead of prompting

	// Probe tests the connection. Defaults to host.Probe.
	Probe func(sshAlias string, timeout time.Duration) (time.Duration, error)
}

// Setup configures SSH keys and tests connection to a host.
// This is a guided wizard that helps users get passwordless SSH working.
func Setup(opts SetupOptions) error {
	if opts.Host == "" {
		return errors.New(errors.ErrConfig,
			"Which host should I set up?",
			"Usage: rr setup <host>  (e.g., rr setup user@myserver)")
	}

	// A configured host is set up at its first address. A local host runs on
	// this machine, so there's no SSH to set up. An unreadable global config
	// isn't an error here: the argument may be a user@host that isn't
	// configured at all.
	target := opts.Host
	if globalCfg, err := config.LoadGlobal(); err == nil {
		if h, ok := globalCfg.Hosts[opts.Host]; ok {
			if h.Local {
				return errors.New(errors.ErrConfig,
					fmt.Sprintf("'%s' is a local host; there's no SSH to set up", opts.Host),
					"It runs on this machine already. Run 'rr doctor' to check it, or name a remote host.")
			}
			if len(h.SSH) > 0 {
				target = h.SSH[0]
			}
		}
	}

	if target == opts.Host {
		fmt.Printf("Setting up SSH for '%s'\n\n", target)
	} else {
		fmt.Printf("Setting up SSH for '%s' (%s)\n\n", opts.Host, target)
	}

	// Step 1: Check for local SSH keys
	keys := setup.FindLocalKeys()
	var selectedKey *setup.KeyInfo

	if len(keys) == 0 {
		fmt.Printf("%s No SSH keys found\n\n", ui.SymbolPending)

		if opts.NonInteractive {
			return errors.New(errors.ErrSSH,
				"No SSH keys on this machine",
				"Generate one first: ssh-keygen -t ed25519")
		}

		// Offer to generate a key
		var generateKey bool
		form := huh.NewForm(
			huh.NewGroup(
				huh.NewConfirm().
					Title("No SSH keys found. Generate one now?").
					Value(&generateKey),
			),
		)

		if err := form.Run(); err != nil {
			return errors.WrapWithCode(err, errors.ErrSSH,
				"Couldn't get your input",
				"Your terminal might not support the prompts.")
		}

		if !generateKey {
			fmt.Println("Cannot proceed without SSH keys.")
			return nil
		}

		// Generate key
		keyPath := setup.DefaultKeyPath()
		spinner := ui.NewSpinner("Generating SSH key")
		spinner.Start()

		if err := setup.GenerateKey(keyPath, "ed25519"); err != nil {
			spinner.Fail()
			return err
		}

		spinner.Success()
		fmt.Printf("%s Generated key at %s\n\n", ui.SymbolSuccess, keyPath)
	}

	// Select the best key
	selectedKey = setup.GetPreferredKey()
	if selectedKey == nil {
		return errors.New(errors.ErrSSH,
			"Couldn't find any usable SSH keys",
			"Generate one: ssh-keygen -t ed25519")
	}

	fmt.Printf("%s Using SSH key: %s (%s)\n", ui.SymbolSuccess, selectedKey.Path, selectedKey.Type)

	// Step 2: Test connection
	fmt.Println()
	spinner := ui.NewSpinner("Testing SSH connection")
	spinner.Start()

	probe := opts.Probe
	if probe == nil {
		probe = host.Probe
	}
	latency, err := probe(target, 10*time.Second)
	if err != nil {
		spinner.Fail()

		// The host didn't accept the key, so offer to copy it. A jump host's
		// refusal says nothing about the host. And when authentication only
		// ran out of time, the host may accept the key already: what's
		// missing is an answer to the agent's prompt.
		var probeErr *host.ProbeError
		if stderrors.As(err, &probeErr) && probeErr.Reason == host.ProbeFailAuth && probeErr.Via == "" &&
			!stderrors.Is(err, sshutil.ErrAuthUnfinished) {
			fmt.Printf("\n%s Connection works but authentication failed\n\n", ui.SymbolPending)
			return offerKeyCopy(opts, target, selectedKey, err)
		}

		return connectError(err, target)
	}

	spinner.Success()
	fmt.Printf("%s Connected in %dms\n", ui.SymbolSuccess, latency.Milliseconds())

	// Step 3: Test passwordless auth
	fmt.Println()
	spinner = ui.NewSpinner("Testing passwordless authentication")
	spinner.Start()

	authOk, err := setup.TestPasswordlessAuth(target)
	if err != nil {
		spinner.Fail()
		return err
	}

	if !authOk {
		spinner.Fail()
		fmt.Printf("\n%s Passwordless auth not working\n\n", ui.SymbolPending)
		return offerKeyCopy(opts, target, selectedKey, keyRefused(target))
	}

	spinner.Success()

	// Success summary
	fmt.Println()
	fmt.Printf("%s Setup complete for '%s'\n\n", ui.SymbolSuccess, opts.Host)
	fmt.Println("You can now:")
	fmt.Println("  rr init        - Create a config file using this host")
	fmt.Println("  rr sync        - Sync files to remote")
	fmt.Println("  rr run <cmd>   - Run commands remotely")

	return nil
}

// connectError reports that target couldn't be reached. The dial's own error
// says what to do, such as accepting the key of a host that's new to this
// machine.
func connectError(err error, target string) *errors.Error {
	var dialErr *errors.Error
	if stderrors.As(err, &dialErr) {
		return errors.WrapWithCode(err, dialErr.Code, dialErr.Message, dialErr.Suggestion)
	}
	return errors.WrapWithCode(err, errors.ErrSSH,
		fmt.Sprintf("Can't connect to %s", target),
		"Make sure the host is up and SSH works: ssh "+sshutil.SSHCommandTarget(target))
}

// offerKeyCopy asks to copy key to target, which doesn't accept it yet (cause
// is the refusal). Without a terminal to ask on, it fails with the command
// that does it.
func offerKeyCopy(opts SetupOptions, target string, key *setup.KeyInfo, cause error) error {
	if opts.NonInteractive {
		return errors.WrapWithCode(cause, errors.ErrSSH,
			fmt.Sprintf("%s doesn't accept your SSH key yet", target),
			"Copy it from a terminal, because ssh may ask for a password: "+setup.CopyKeyCommand(target, key.PublicPath))
	}

	var copyKey bool
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title("Copy SSH key to remote host?").
				Description("This will enable passwordless login").
				Value(&copyKey),
		),
	)
	if err := form.Run(); err != nil {
		return errors.WrapWithCode(err, errors.ErrSSH,
			"Couldn't get your input",
			"Your terminal might not support the prompts.")
	}

	if copyKey {
		return copyKeyAndTest(target, key)
	}
	fmt.Println(setup.CopyKeyManual(target, key.PublicPath))
	return nil
}

// keyRefused is the failure when the system's ssh, not rr's own dial, was
// refused.
func keyRefused(target string) error {
	return &host.ProbeError{SSHAlias: target, Reason: host.ProbeFailAuth}
}

// copyKeyAndTest copies the SSH key and verifies it works.
func copyKeyAndTest(target string, key *setup.KeyInfo) error {
	// No spinner: ssh asks for the password on this terminal, and a spinner
	// would draw over the prompt.
	fmt.Printf("\nCopying SSH key to %s. Enter your password there if ssh asks for it.\n", target)
	if err := setup.CopyKey(target, key.Path); err != nil {
		fmt.Println()
		fmt.Println(setup.CopyKeyManual(target, key.PublicPath))
		return err
	}
	fmt.Printf("%s Copied SSH key\n", ui.SymbolSuccess)

	// Verify it worked
	spinner := ui.NewSpinner("Verifying passwordless login")
	spinner.Start()

	authOk, err := setup.TestPasswordlessAuth(target)
	if err != nil {
		spinner.Fail()
		return err
	}
	if !authOk {
		spinner.Fail()
		return errors.WrapWithCode(keyRefused(target), errors.ErrSSH,
			fmt.Sprintf("Copied the key, but %s still doesn't accept it", target),
			"The server may not allow keys (PubkeyAuthentication). See why: ssh -v "+sshutil.SSHCommandTarget(target))
	}

	spinner.Success()

	// Success
	fmt.Println()
	fmt.Printf("%s Setup complete! Passwordless login to '%s' is working.\n\n", ui.SymbolSuccess, target)
	fmt.Println("Next steps:")
	fmt.Println("  rr init        - Create a config file using this host")
	fmt.Println("  rr sync        - Sync files to remote")
	fmt.Println("  rr run <cmd>   - Run commands remotely")

	return nil
}

// setupCommand is the implementation called by the cobra command.
func setupCommand(host string) error {
	return Setup(SetupOptions{
		Host:           host,
		NonInteractive: !tty.IsTerminal(),
	})
}
