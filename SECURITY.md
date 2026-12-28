# Security policy

## Reporting a vulnerability

If you discover a security vulnerability in Road Runner, please report it responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Instead, [report it privately on GitHub](https://github.com/rileyhilliard/rr/security/advisories/new). Only you and the maintainers can see the report. Include the steps to reproduce it and the output of `rr version`.

You can expect an initial response within 48 hours. We'll work with you to understand the issue and coordinate a fix.

## Scope

Security issues we care about:

- Command injection vulnerabilities
- SSH key or credential exposure
- Lock file race conditions that could cause data corruption
- Path traversal in sync operations

## Supported versions

Only the [latest release](https://github.com/rileyhilliard/rr/releases/latest) gets security fixes. Upgrade to it before reporting, in case the problem is already fixed.
