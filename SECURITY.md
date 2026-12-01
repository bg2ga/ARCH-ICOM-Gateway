# Security Policy

## Reporting a vulnerability

Please do not disclose security vulnerabilities in a public issue. Contact the repository owner through the contact method on the GitHub profile.

## Deployment safety

- Do not expose the gateway management page directly to the public internet.
- Use a trusted LAN or VPN.
- Keep transmit disabled until a dummy load, low power, radio TX timeout and attended testing are in place.
- Never commit `config.json`, gateway passwords, private keys, tokens or local logs.

If a credential is committed, revoke or rotate it before removing it from Git history.