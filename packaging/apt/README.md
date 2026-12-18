# APT repository

<https://naeem-akhter.github.io/pgsm_exporter/apt> serves the `.deb`
packages of the last five releases. The Docs workflow rebuilds it on every
deployment and after every published release:

1. `fetch-debs.sh` downloads the packages and verifies that the release
   workflow built them (cosign, SHA-256).
2. `build-repo.sh` writes the indexes, signs them, and checks the
   signature against `pgsm-exporter.asc`, the public key users install.

`test-repo.sh` runs the whole thing with a throwaway key: install,
upgrade and removal on Debian and Ubuntu, and that apt refuses a changed
index, a changed package and an unknown key. CI runs it on pull requests.

## The signing key

The primary key only certifies and stays with the maintainer. CI has a
signing subkey, which can be replaced without changing the primary key.
To create them (GnuPG 2.2 or later; it asks for a passphrase):

```bash
export GPG_TTY=$(tty)
gpg --quick-generate-key "pgsm_exporter APT repository" ed25519 cert never
FPR=$(gpg --list-keys --with-colons "pgsm_exporter APT repository" | awk -F: '/^fpr/{print $10; exit}')
gpg --quick-add-key "$FPR" ed25519 sign never

# The public key, committed here
gpg --armor --export "$FPR" > packaging/apt/pgsm-exporter.asc

# The subkey and its passphrase, for CI. The github-pages environment only
# gives them to workflow runs on main.
gpg --armor --export-secret-subkeys "$FPR" | gh secret set APT_SIGNING_KEY --env github-pages
gh secret set APT_SIGNING_PASSPHRASE --env github-pages
```

The primary key's fingerprint is
`AEF5 3441 B3C9 96DE 243F  1558 0740 E377 0407 3F02`.

Back up the primary key (`gpg --armor --export-secret-keys "$FPR"`) and the
revocation certificate in `~/.gnupg/openpgp-revocs.d/` somewhere offline.

Replacing the subkey changes `pgsm-exporter.asc`, so users must download
it again: announce it in the release notes.
