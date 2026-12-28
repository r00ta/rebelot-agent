# Security policy

`rebelot-agent` is alpha software. Security fixes are made on `main` only; there are no maintained release branches.

## Reporting a vulnerability

Please do not open a public issue. Use **Report a vulnerability** on the repository's **Security** tab to report it
privately. Include the affected commit, the impact, and steps to reproduce it. Never include real tokens.

## Scope

The agent runs as root and executes whatever its controller sends, including shell scripts and whole-disk wipes. A
controller, or anyone able to alter plain HTTP traffic, therefore has full control of the machine by design. See the
[security model](ARCHITECTURE.md#7-security-model).

Useful reports include a way to make the agent act on a disk its plan does not list, bypass a documented refusal, run
a plan bound to another machine, or disclose a token.
