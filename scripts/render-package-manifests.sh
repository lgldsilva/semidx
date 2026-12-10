#!/usr/bin/env bash
# Render package-manager manifests from a verified GitHub Release checksum file.
#
# Usage:
#   scripts/render-package-manifests.sh v0.44.9 checksums.txt out-dir
#
# The generated directory is deliberately not committed: each release has a
# different immutable version and checksum.  Review the output, then submit it
# to the package manager's repository/store using its normal review process.
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 vX.Y.Z checksums.txt output-dir" >&2
  exit 64
fi

tag="$1"
checksums="$2"
output_dir="$3"

if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?$ ]]; then
  echo "version must be a v-prefixed semantic version, got: $tag" >&2
  exit 64
fi
if [ ! -r "$checksums" ]; then
  echo "checksum file is not readable: $checksums" >&2
  exit 66
fi

version="${tag#v}"

for template in packaging/aur/PKGBUILD.in packaging/snap/snapcraft.yaml.in \
  packaging/winget/version.yaml.in packaging/winget/default.yaml.in \
  packaging/winget/installer.yaml.in packaging/chocolatey/semidx.nuspec.in \
  packaging/chocolatey/tools/chocolateyinstall.ps1.in \
  packaging/chocolatey/tools/chocolateyuninstall.ps1.in; do
  if [ ! -r "$template" ]; then
    echo "package template is not readable: $template" >&2
    exit 66
  fi
done

checksum_for() {
  local file="$1"
  local checksum
  checksum="$(awk -v file="$file" '$2 == file { print $1 }' "$checksums")"
  if [[ ! "$checksum" =~ ^[a-fA-F0-9]{64}$ ]]; then
    echo "missing or invalid SHA-256 for $file in $checksums" >&2
    exit 65
  fi
  printf '%s' "$checksum"
}

linux_amd64="$(checksum_for "semidx_${version}_linux_amd64.tar.gz")"
linux_arm64="$(checksum_for "semidx_${version}_linux_arm64.tar.gz")"
windows_amd64="$(checksum_for "semidx_${version}_windows_amd64.zip")"
windows_arm64="$(checksum_for "semidx_${version}_windows_arm64.zip")"

mkdir -p "$output_dir/aur"

sed \
  -e "s|@VERSION@|$version|g" \
  -e "s|@LINUX_AMD64_SHA256@|$linux_amd64|g" \
  -e "s|@LINUX_ARM64_SHA256@|$linux_arm64|g" \
  packaging/aur/PKGBUILD.in >"$output_dir/aur/PKGBUILD"

for snap_arch in amd64 arm64; do
  case "$snap_arch" in
    amd64) snap_checksum="$linux_amd64" ;;
    arm64) snap_checksum="$linux_arm64" ;;
  esac
  mkdir -p "$output_dir/snap/$snap_arch"
  sed \
    -e "s|@VERSION@|$version|g" \
    -e "s|@SNAP_ARCH@|$snap_arch|g" \
    -e "s|@SNAP_SHA256@|$snap_checksum|g" \
    packaging/snap/snapcraft.yaml.in >"$output_dir/snap/$snap_arch/snapcraft.yaml"
done

mkdir -p "$output_dir/winget"

# Render the three winget manifest files with both Windows checksums in one pass.
render_winget() {
  sed \
    -e "s|@VERSION@|$version|g" \
    -e "s|@WIN_AMD64_SHA256@|$windows_amd64|g" \
    -e "s|@WIN_ARM64_SHA256@|$windows_arm64|g" \
    "packaging/winget/$1" >"$output_dir/winget/$2"
}
render_winget "version.yaml.in" "Semidx.semidx.version.yaml"
render_winget "default.yaml.in" "Semidx.semidx.yaml"
render_winget "installer.yaml.in" "Semidx.semidx.installer.yaml"

mkdir -p "$output_dir/chocolatey/tools"

sed \
  -e "s|@VERSION@|$version|g" \
  -e "s|@WIN_AMD64_SHA256@|$windows_amd64|g" \
  -e "s|@WIN_ARM64_SHA256@|$windows_arm64|g" \
  packaging/chocolatey/semidx.nuspec.in >"$output_dir/chocolatey/semidx.nuspec"
sed \
  -e "s|@VERSION@|$version|g" \
  -e "s|@WIN_AMD64_SHA256@|$windows_amd64|g" \
  -e "s|@WIN_ARM64_SHA256@|$windows_arm64|g" \
  packaging/chocolatey/tools/chocolateyinstall.ps1.in \
  >"$output_dir/chocolatey/tools/chocolateyinstall.ps1"
# No placeholders in the uninstall stub; copy verbatim.
cp packaging/chocolatey/tools/chocolateyuninstall.ps1.in \
  "$output_dir/chocolatey/tools/chocolateyuninstall.ps1"

echo "Rendered AUR, Snap, winget and Chocolatey manifests for $tag in $output_dir."
echo "AUR: review, generate .SRCINFO with makepkg --printsrcinfo, then push to aur.archlinux.org."
echo "Snap: build each architecture from snap/{amd64,arm64} with the publisher account."
echo "winget: submit the winget/ manifests to microsoft/winget-pkgs under manifests/s/Semidx/semidx/<version>/."
echo "Chocolatey: review chocolatey/, then choco pack + choco push with the publisher account."
