#!/usr/bin/env bash
# Build a signed APT repository from a directory of .deb packages.
#
#   packaging/apt/build-repo.sh <debs> <output> <public key> <base URL>
#
# The private key must be in gpg's keyring (GNUPGHOME); its passphrase, if
# it has one, in APT_SIGNING_PASSPHRASE. The result is
# checked against <public key>, the file users install, so a wrong or
# expired signing key fails here and not on their machines.
# Needs apt-ftparchive (apt-utils), gpg and gpgv.
set -euo pipefail

debs=${1:?usage: $0 <debs> <output> <public key> <base URL>}
out=${2:?output directory}
public=${3:?public key file}
url=${4:?base URL}
suite=stable
component=main
archs="amd64 arm64"

mkdir -p "$out/pool/$component"
cp "$debs"/*.deb "$out/pool/$component/"
cp "$public" "$out/pgsm-exporter.asc"
cat > "$out/pgsm-exporter.sources" <<SOURCES
Types: deb
URIs: $url
Suites: $suite
Components: $component
Signed-By: /etc/apt/keyrings/pgsm-exporter.asc
SOURCES

cd "$out"
opts=(-o APT::FTPArchive::MD5=false -o APT::FTPArchive::SHA1=false)
for arch in $archs; do
  dir=dists/$suite/$component/binary-$arch
  mkdir -p "$dir"
  apt-ftparchive "${opts[@]}" --arch "$arch" packages "pool/$component" > "$dir/Packages"
  [[ -s $dir/Packages ]] || { echo "no packages for $arch" >&2; exit 1; }
  gzip -9nk "$dir/Packages"
done
apt-ftparchive "${opts[@]}" \
  -o APT::FTPArchive::Release::Origin=pgsm_exporter \
  -o APT::FTPArchive::Release::Label=pgsm_exporter \
  -o APT::FTPArchive::Release::Suite=$suite \
  -o APT::FTPArchive::Release::Codename=$suite \
  -o APT::FTPArchive::Release::Components=$component \
  -o APT::FTPArchive::Release::Architectures="$archs" \
  release "dists/$suite" > Release.tmp
mv Release.tmp "dists/$suite/Release"

sign() { # by file descriptor, so the passphrase is in no process list
  gpg --batch --yes --digest-algo SHA256 --pinentry-mode loopback --passphrase-fd 3 "$@" 3<<<"${APT_SIGNING_PASSPHRASE:-}"
}
sign --clearsign -o "dists/$suite/InRelease" "dists/$suite/Release"
sign --armor --detach-sign -o "dists/$suite/Release.gpg" "dists/$suite/Release"

keyring=$(mktemp)
trap 'rm -f "$keyring"' EXIT
gpg --batch --yes --dearmor -o "$keyring" pgsm-exporter.asc
gpgv --keyring "$keyring" "dists/$suite/InRelease"
gpgv --keyring "$keyring" "dists/$suite/Release.gpg" "dists/$suite/Release"
