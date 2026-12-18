#!/usr/bin/env bash
# Download the .deb packages of the newest published releases into a
# directory, after checking that the release workflow built them: cosign
# verifies checksums.txt, which covers the packages.
#
#   packaging/apt/fetch-debs.sh <directory> [releases, default 5]
#
# Needs gh (with GH_TOKEN in CI) and cosign.
set -euo pipefail

dest=${1:?usage: $0 <directory> [releases]}
keep=${2:-5}
repo=Naeem-Akhter/pgsm_exporter
mkdir -p "$dest"

tags=$(gh release list --repo "$repo" --exclude-drafts --exclude-pre-releases --limit "$keep" --json tagName --jq '.[].tagName')
[[ -n $tags ]] || { echo "no published releases" >&2; exit 1; }
for tag in $tags; do
  tmp=$(mktemp -d)
  gh release download "$tag" --repo "$repo" --dir "$tmp" \
    --pattern '*.deb' --pattern checksums.txt --pattern checksums.txt.sigstore.json
  cosign verify-blob "$tmp/checksums.txt" --bundle "$tmp/checksums.txt.sigstore.json" \
    --certificate-identity "https://github.com/$repo/.github/workflows/release.yml@refs/tags/$tag" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
  (cd "$tmp" && grep '\.deb$' checksums.txt | sha256sum --strict -c -)
  mv "$tmp"/*.deb "$dest"
  rm -rf "$tmp"
done
