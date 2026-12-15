#!/bin/sh
# Builds the existing Go backend as an Android JNI library, then packages it
# with Android's WebView and Bluetooth APIs. Requires Java 17, Gradle 8.13 and SDK/NDK.
set -eu
cd "$(dirname "$0")/.."
: "${ANDROID_HOME:?Set ANDROID_HOME to the Android SDK directory}"
ndk="$ANDROID_HOME/ndk/28.2.13676358/toolchains/llvm/prebuilt/linux-x86_64/bin"
version=$(sed -n 's/^VERSION=//p' build.sh)
tag=${RELEASE_TAG:-}
app_version=${tag#v}
mkdir -p android/app/src/main/jniLibs android/app/src/main/res/mipmap-hdpi dist
cp assets/icon.png android/app/src/main/res/mipmap-hdpi/ic_launcher.png

for arch in arm64 amd64; do
    case $arch in
        arm64) abi=arm64-v8a; target=aarch64-linux-android26;;
        amd64) abi=x86_64; target=x86_64-linux-android26;;
    esac
    mkdir -p "android/app/src/main/jniLibs/$abi"
    CGO_ENABLED=1 GOOS=android GOARCH=$arch CC="$ndk/$target-clang" \
        go build -buildmode=c-shared -trimpath -ldflags="-s -w -X main.version=${app_version:-dev} -extldflags=-Wl,-z,max-page-size=16384" \
        -o "android/app/src/main/jniLibs/$abi/libaudiomux.so" .
    rm "android/app/src/main/jniLibs/$abi/libaudiomux.h"
done

gradle -p android --console=plain lintRelease assembleRelease assembleDebug assembleDebugAndroidTest
cp android/app/build/outputs/apk/release/app-release.apk "dist/audiomux-$version-android.apk"
"$ANDROID_HOME/build-tools/35.0.0/apksigner" verify --verbose --print-certs "dist/audiomux-$version-android.apk"
"$ANDROID_HOME/build-tools/35.0.0/zipalign" -c -P 16 4 "dist/audiomux-$version-android.apk"
