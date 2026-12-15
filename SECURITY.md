# Security policy

Renart is in public alpha. Security fixes are applied to the latest alpha
release; older alpha versions are not supported once a newer release is
available.

## Report a vulnerability

Please do not open a public issue for a suspected vulnerability. Use
[GitHub's private vulnerability reporting](https://github.com/renart-data/renart/security/advisories/new)
and include the affected version, impact, reproduction steps, and any proposed
mitigation. You should receive an acknowledgement within seven days.

## Local trust boundary

Renart reads and writes the current Git workspace and can execute
user-authored pipeline code. The web server listens on loopback by default.
A non-loopback bind requires the explicit `--unsafe-allow-remote` flag, and
then every request needs an access token: the value of `RENART_ACCESS_TOKEN`,
or a token generated and printed at startup. Setting `RENART_ACCESS_TOKEN` also
turns the check on for a loopback bind behind a reverse proxy. Use a long
random value (for example `openssl rand -hex 32`) and TLS, either
`--tls-cert`/`--tls-key` or a TLS-terminating proxy; without TLS the token and
all traffic cross the network unencrypted. The token is one shared secret, not
user accounts or roles: anyone who holds it can edit files and run code.

Without an access token, the server answers only requests addressed to
`localhost`, a name under `.localhost`, or an IP address, so a website cannot
reach it by pointing its own domain at `127.0.0.1` (DNS rebinding). To serve
Renart under another host name, for example behind a reverse proxy, set
`RENART_ACCESS_TOKEN`.

Renart's file operations stay inside the workspace: a path
that leads outside it through a symbolic link, or through a link that points
nowhere, is refused. Copy files into the repository rather than linking them
in from elsewhere.

Treat workspaces, pipeline code, dependencies, connection definitions, and
notebooks as executable input. Review unknown repositories before opening or
running them, and use least-privilege warehouse credentials.
