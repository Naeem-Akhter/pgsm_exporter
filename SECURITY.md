# Security policy

## Supported versions

Security fixes go into the latest release.

## Reporting a vulnerability

Please do not open a public issue. Report it privately through GitHub:
**Security > Report a vulnerability** on this repository
(<https://github.com/Naeem-Akhter/pgsm_exporter/security/advisories/new>).

Include the version (`pgsm_exporter --version`), how to reproduce it and
the impact you see. You will get an answer within a week.

## Scope notes

- The exporter needs only `pg_read_all_stats`; do not run it as a
  superuser.
- `/api/v1/queries` returns SQL text and plans, which can contain literal
  values. Protect it with `--web.config.file` (TLS and basic auth) or turn
  it off with `--web.query-api=false`.
- Release images and checksums are signed with cosign; verify them as the
  README describes.
