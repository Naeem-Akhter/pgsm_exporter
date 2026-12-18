#!/usr/bin/env bash
# Test the APT repository with a throwaway key: install, upgrade from an
# older version and remove on each distribution, following the documented
# steps, and check that apt refuses a repository that was tampered with.
#
#   packaging/apt/test-repo.sh <debs, two versions or more> [image...]
#
# Needs Docker.
set -euo pipefail

debs=$(cd "${1:?usage: $0 <debs> [image...]}" && pwd)
shift
images=("$@")
[[ ${#images[@]} -gt 0 ]] || images=(debian:12 debian:13 ubuntu:22.04 ubuntu:24.04)
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
net=pgsm-apt-$$
cleanup() {
  docker rm -f "$net" > /dev/null 2>&1 || true
  docker network rm "$net" > /dev/null 2>&1 || true
  # The builder container's files belong to root.
  docker run --rm -v "$work":/w debian:13 sh -c 'rm -rf /w/*' || true
  rm -rf "$work"
}
trap cleanup EXIT

echo "== build"
docker run --rm -v "$here":/apt:ro -v "$debs":/debs:ro -v "$work":/work debian:13 bash -euc '
  apt-get -qq update && apt-get -qq install -y apt-utils gpg gpgv > /dev/null 2>&1
  # Keys like the real one (README.md): the signing subkey alone, with a
  # passphrase, in a keyring that does not have the primary key.
  export APT_SIGNING_PASSPHRASE=throwaway
  key() {
    export GNUPGHOME=$(mktemp -d)
    gpg() { command gpg --batch --quiet --pinentry-mode loopback --passphrase "$APT_SIGNING_PASSPHRASE" "$@"; }
    gpg --quick-generate-key "$1" ed25519 cert never
    fpr=$(gpg --list-keys --with-colons "$1" | awk -F: "/^fpr/{print \$10; exit}")
    gpg --quick-add-key "$fpr" ed25519 sign never
    gpg --armor --export "$fpr" > "/work/$1.asc"
    gpg --armor --export-secret-subkeys "$fpr" > "/tmp/$1.key"
    unset -f gpg
    export GNUPGHOME=$(mktemp -d)
    gpg --batch --quiet --import "/tmp/$1.key"
  }
  key good
  /apt/build-repo.sh /debs /work/site/good /work/good.asc http://repo/good

  # Changed after signing: the package index, and a package.
  cp -r /work/site/good /work/site/index
  cp -r /work/site/good /work/site/package
  for f in /work/site/index/dists/stable/main/binary-*/Packages; do sed -i "s/^Version: /Version: 99/" "$f"; gzip -9nkf "$f"; done
  for f in /work/site/package/pool/main/*.deb; do printf x >> "$f"; done
  # Signed by somebody else, with the key users have.
  key evil
  if /apt/build-repo.sh /debs /work/site/key /work/good.asc http://repo/key 2> /dev/null; then
    echo "build-repo.sh accepted a key that users do not have"; exit 1
  fi
  for r in index package key; do sed -i "s|http://repo/.*|http://repo/$r|" /work/site/$r/pgsm-exporter.sources; done
'
docker network create "$net" > /dev/null
docker run -d --name "$net" --network "$net" --network-alias repo -v "$work/site":/usr/share/nginx/html:ro nginx:alpine > /dev/null

for image in "${images[@]}"; do
  echo "== $image"
  docker run --rm --network "$net" "$image" bash -euc '
    export DEBIAN_FRONTEND=noninteractive
    apt-get -qq update && apt-get -qq install -y curl > /dev/null 2>&1
    use() { # the documented steps
      install -d -m 0755 /etc/apt/keyrings
      curl -fsSL -o /etc/apt/keyrings/pgsm-exporter.asc "http://repo/$1/pgsm-exporter.asc"
      curl -fsSL -o /etc/apt/sources.list.d/pgsm-exporter.sources "http://repo/$1/pgsm-exporter.sources"
      rm -rf /var/lib/apt/lists/repo_*
    }
    refuse() { # what, command...: it must fail, and not be installed
      what=$1; shift
      if "$@" > /tmp/out 2>&1; then cat /tmp/out; echo "NOT REFUSED: $what"; exit 1; fi
      echo "refused: $what ($(grep -m1 -oE "NO_PUBKEY|Missing key|not signed|Hash Sum mismatch|unexpected size" /tmp/out || { cat /tmp/out; exit 1; }))"
    }
    use key;     refuse "unknown key" apt-get update --error-on=any
    use index;   refuse "changed index" apt-get update --error-on=any
    use package; apt-get -qq update; refuse "changed package" apt-get install -y pgsm-exporter
    ! command -v pgsm_exporter

    use good; apt-get -qq update --error-on=any
    old=$(apt-cache madison pgsm-exporter | awk "{print \$3}" | sed -n 2p)
    new=$(apt-cache policy pgsm-exporter | awk "/Candidate:/{print \$2}")
    apt-get -qq install -y "pgsm-exporter=$old" > /dev/null 2>&1
    pgsm_exporter --version 2>&1 | grep -F "version $old"
    echo "PGSM_EXPORTER_DSN=kept" >> /etc/default/pgsm-exporter
    apt-get -qq upgrade -y > /dev/null 2>&1
    pgsm_exporter --version 2>&1 | grep -F "version $new"
    grep -q kept /etc/default/pgsm-exporter
    apt-get -qq purge -y pgsm-exporter > /dev/null 2>&1
    ! command -v pgsm_exporter
    echo "installed $old, upgraded to $new, configuration kept, removed"
  '
done
