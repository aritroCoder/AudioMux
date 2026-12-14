#!/bin/sh
set -eu
adb install -r android/app/build/outputs/apk/debug/app-debug.apk
adb install -r android/app/build/outputs/apk/androidTest/debug/app-debug-androidTest.apk
adb shell pm grant io.github.aritrocoder.audiomux android.permission.BLUETOOTH_CONNECT
adb shell am instrument -w io.github.aritrocoder.audiomux.test/io.github.aritrocoder.audiomux.SmokeTest | tee android/app/build/smoke-test.log
grep -q 'AudioMux Android smoke test passed' android/app/build/smoke-test.log
# Exercise the signed release APK too, after removing the differently signed debug build.
adb uninstall io.github.aritrocoder.audiomux
adb install android/app/build/outputs/apk/release/app-release.apk
adb shell pm grant io.github.aritrocoder.audiomux android.permission.BLUETOOTH_CONNECT
adb logcat -c
adb shell am start -W -n io.github.aritrocoder.audiomux/.MainActivity
# An Activity with an empty or crashed WebView can still have a live PID.
# Wait for the page to run the Android controls and acknowledge readiness.
attempt=0
until adb logcat -d -s AudioMux:I | grep -q 'Dashboard ready'; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 45 ]; then
        adb logcat -d -b crash
        echo "Android dashboard failed to initialize" >&2
        exit 1
    fi
    sleep 2
done
sleep 5
adb shell pidof io.github.aritrocoder.audiomux
adb logcat -d -b crash > android/app/build/crash.log
if grep -q 'io.github.aritrocoder.audiomux' android/app/build/crash.log; then
    cat android/app/build/crash.log
    exit 1
fi
