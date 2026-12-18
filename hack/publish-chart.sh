#!/usr/bin/env bash
# Package the Helm chart, push it to an OCI registry and, with SIGN=1,
# sign it with cosign. A chart version that is already published is left
# alone, so users never see a version change its contents: bump "version"
# in Chart.yaml to publish a change.
#
#   hack/publish-chart.sh oci://ghcr.io/naeem-akhter/charts [helm push options]
set -euo pipefail

registry=${1:?usage: $0 oci://registry/path [helm push options]}
shift
chart=$(dirname "$0")/../deploy/helm/pgsm-exporter
name=$(awk '$1 == "name:" {print $2}' "$chart/Chart.yaml")
version=$(awk '$1 == "version:" {print $2}' "$chart/Chart.yaml")

# "not found" is the only answer that means it can be published; a
# registry that is down or refuses the login must not look like one.
if out=$(helm show chart "$registry/$name" --version "$version" "$@" 2>&1); then
  echo "chart $name $version is already published; nothing to do"
  exit 0
elif ! grep -qiE 'not found|name unknown|manifest unknown|denied' <<<"$out"; then
  echo "cannot tell whether chart $name $version exists: $out" >&2
  exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
helm package "$chart" --destination "$tmp"
out=$(helm push "$tmp/$name-$version.tgz" "$registry" "$@" 2>&1)
echo "$out"
digest=$(awk '$1 == "Digest:" {print $2}' <<<"$out")
[[ $digest == sha256:* ]] || { echo "no digest in helm's output" >&2; exit 1; }

if [[ ${SIGN:-} == 1 ]]; then
  cosign sign --yes "${registry#oci://}/$name@$digest"
fi
