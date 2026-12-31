# Security Policy

## Supported Versions

Only the latest minor release series is actively maintained with security fixes. Older minor series are not backported.

| Version | Supported |
| --- | --- |
| Latest minor release (`v0.7.x`) | Yes |
| Older minor releases | No |

See [docs/release.md](docs/release.md) for the patch release policy.

## Reporting a Vulnerability

Please do **not** report security vulnerabilities through public GitHub issues or pull requests.

Instead, report them privately using [GitHub Private Vulnerability Reporting](https://github.com/superbrothers/cluster-api-provider-bringyourownhost/security/advisories/new).

Please include as much of the following information as possible:

- Affected version(s) of `cluster-api-provider-bringyourownhost` and `byoh-hostagent`
- A description of the issue and its impact
- Reproduction steps or a minimal proof of concept, if available

## Deployment Assumptions and Threat Model

This provider is designed for private, closed networks where hosts connect directly to the management cluster `kube-apiserver` without an intermediate gateway or reverse proxy. See [docs/multitenancy.md](docs/multitenancy.md) for the trust boundaries, tenant isolation invariants, and documented exceptions.
