#!/bin/sh
# Builds the desktop app and its installers into dist/:
#   Windows  audiomux-Setup-<version>-<arch>.exe   (per-user installer)
#   macOS    audiomux-<version>-macos-<arch>.zip   (AudioMux.app)
#   Linux    audiomux_<version>_<arch>.deb
# Needs Go 1.26+, go-winres, makensis, zip and dpkg-deb; rcodesign (optional) ad-hoc signs the Mac app.
# RELEASE_TAG (e.g. v1.0.0-rc.1) is the version the app reports and compares with newer releases;
# without it the app is a "dev" build that doesn't check for updates.
set -e
cd "$(dirname "$0")"
VERSION=0.0.1
APP_VERSION=${RELEASE_TAG#v}

rm -rf dist cmd/audiomux/rsrc_windows_*.syso && mkdir -p dist/stage
trap 'rm -rf dist/stage cmd/audiomux/rsrc_windows_*.syso' EXIT
go-winres simply --arch amd64,arm64 --out cmd/audiomux/rsrc --icon assets/icon.png --manifest gui --product-name AudioMux \
  --file-description AudioMux --product-version "$VERSION" --file-version "$VERSION" --original-filename audiomux.exe

build() { # os arch extra-ldflags output
  CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -ldflags="-s -w -X main.version=${APP_VERSION:-dev} $3" -o "$4" ./cmd/audiomux
}

for arch in amd64 arm64; do
  a=$(echo $arch | sed s/amd64/x64/)
  stage=dist/stage/$arch
  mkdir -p "$stage"

  build windows $arch -H=windowsgui "$stage/audiomux.exe"
  makensis -V2 -DVERSION=$VERSION -DEXE="$PWD/$stage/audiomux.exe" -DICON="$PWD/assets/icon.ico" \
    -DOUT="$PWD/dist/audiomux-Setup-$VERSION-$a.exe" packaging/installer.nsi

  app="$stage/AudioMux.app"
  mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
  build darwin $arch "" "$app/Contents/MacOS/audiomux"
  cp assets/icon.icns "$app/Contents/Resources/"
  sed "s/@VERSION@/$VERSION/g" packaging/Info.plist > "$app/Contents/Info.plist"
  if command -v rcodesign >/dev/null; then out=$(rcodesign sign "$app" 2>&1) || { echo "$out"; exit 1; }; fi
  (cd "$stage" && zip -qry "../../audiomux-$VERSION-macos-$a.zip" AudioMux.app)

  deb=$stage/deb
  mkdir -p "$deb/DEBIAN" "$deb/usr/bin" "$deb/usr/share/applications" "$deb/usr/share/icons/hicolor/scalable/apps"
  build linux $arch "" "$deb/usr/bin/audiomux"
  cp packaging/audiomux.desktop "$deb/usr/share/applications/"
  cp assets/icon.svg "$deb/usr/share/icons/hicolor/scalable/apps/audiomux.svg"
  cat > "$deb/DEBIAN/control" <<EOF
Package: audiomux
Version: $VERSION
Architecture: $arch
Maintainer: AudioMux <audiomux@localhost>
Replaces: sony-headset
Conflicts: sony-headset
Depends: libpulse0, pulseaudio-utils, libgtk-3-0t64 | libgtk-3-0, libwebkit2gtk-4.1-0 | libwebkit2gtk-4.0-37, bluez
Section: sound
Priority: optional
Description: AudioMux, a control app for Sony WH-CH720N headphones and Galaxy Buds
 Battery, noise cancelling, equalizer and multipoint device management.
EOF
  dpkg-deb --root-owner-group --build "$deb" "dist/audiomux_${VERSION}_$arch.deb" >/dev/null
done
ls -1 dist
