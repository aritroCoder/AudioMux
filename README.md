<img src="assets/icon.svg" width="64" height="64" alt="">

# audiomux: a control app for the Sony WH-CH720N and Galaxy Buds

An app for Windows, macOS, Linux and Android that talks to the headset the way Sony's phone app does. Galaxy Buds (Buds Pro and newer: Buds2, Buds2 Pro, Buds FE, Buds Core, Buds3 and so on) get a smaller set of controls; see [Galaxy Buds](#galaxy-buds). For the Sony it shows:

- connection status, battery, codec, firmware and which device is playing
- noise cancelling / ambient sound (with level and focus on voice)
- the equalizer: presets, plus the 5 bands and Clear Bass
- **every device paired to the headset**, including which ones are connected and which one is playing. You can connect, disconnect, switch playback, forget a device, or put the headset into pairing mode, all from whichever computer you're on. **Lock** on the playing device keeps playback there. It turns on the headset's own "fixed playback device" setting (Sound Connect calls it *Fixing playback device*), so another connected device starting to play never takes the audio, not even briefly; the device shows **Locked on headset**. Headsets without that setting fall back to audiomux switching playback straight back after the jump.

## Install

Pair the headset in your system's Bluetooth settings first, then download the package for your device from the [Releases](https://github.com/aritroCoder/AudioMux/releases) page (or build desktop packages with `./build.sh`, Android with `sh android/build.sh`):

| Device | Package | How |
| --- | --- | --- |
| Windows | `audiomux-Setup-1.0.0-x64.exe` (`-arm64` for ARM PCs) | Run it. Installs for your user only (no admin prompt), adds Start menu and desktop shortcuts. Uninstall from Settings → Apps. |
| Mac with Apple silicon | `audiomux-1.0.0-macos-arm64.dmg` (`-x64` for Intel; or the `.zip`) | Open it and drag **audiomux** to Applications. |
| Android 8.0+ (ARM64 phones and x86_64 devices) | `audiomux-1.0.0-android.apk` | Download the APK, allow installation from your browser or file manager, then open **audiomux** and allow **Nearby devices**. |
| Linux (Debian/Ubuntu) | `audiomux_1.0.0_amd64.deb` (`_arm64`) | `sudo apt install ./audiomux_1.0.0_amd64.deb`, then open **audiomux** from your app menu. |

Open the app, pick the headset in the sidebar and press **Connect**. The sidebar decides what's supported from the control services each device advertises (the service list your OS cached when you paired it), never from its name, which anyone can change. Galaxy Buds are also checked by model number once connected. It remembers the headset and reconnects automatically. **Settings** in the sidebar turns that off, picks light, dark or system appearance, and can start the app in the background when you sign in (off by default; it uses the Run registry key on Windows, a LaunchAgent on macOS and an XDG autostart entry on Linux). Opening it again brings the existing window forward instead of starting a second copy, since only one copy can hold the headset's control channel.

On desktop, the app also puts an icon in the notification area (the menu bar on macOS). Clicking it opens quick controls: battery, noise cancelling / ambient sound, multipoint devices, **Play here**, and Quit. While the icon is there, closing the main window keeps the app running in the background; use **Quit** in the popup (or ⌘Q on macOS) to exit. On Linux the icon needs a panel that supports StatusNotifierItem (KDE, XFCE, Cinnamon, waybar, or GNOME with the AppIndicator extension, which Ubuntu ships). Without one, closing the window quits as before.

### Platform notes

- **Windows:** the window uses the WebView2 runtime that ships with Windows 10 and 11. Install the app on Windows itself, not inside WSL, because WSL has no Bluetooth access.
- **macOS:** the app is ad-hoc signed, not notarized, so the first launch is blocked. Open System Settings → Privacy & Security and click **Open Anyway** (or run `xattr -cr /Applications/audiomux.app`). Then allow Bluetooth access when macOS asks.
- **Android:** pair your headset in Android’s Bluetooth settings first. Uses the same dashboard and Sony/Galaxy Buds protocols as desktop. The control connection runs while the app is open and closes when you leave it; Android background services and desktop sign-in/tray options are not included. Android hides the phone’s Bluetooth MAC, so select the phone explicitly in the headset’s device list to switch playback to it. Release APKs use a persistent signing key so updates install over earlier releases.
- **Linux:** needs BlueZ, GTK 3 and WebKitGTK (the .deb pulls them in). Without WebKitGTK the app opens the dashboard in your browser instead.

Command-line options: `--address AC:80:0A:12:34:56`, `--background` to start in the tray without opening the window, and `--headless` to skip the window and only serve the dashboard at <http://127.0.0.1:8765/> (change the port with `--port`).

## Why the connection keeps dropping

The CH-720N's multipoint mode holds **two** devices at a time. With a phone, a Windows PC and a MacBook all paired, the three keep taking the two slots from each other. The fix is to decide which two stay connected. Use the Devices card to disconnect whichever one you aren't using. Also make sure "Connect to 2 devices simultaneously" is on, in Sony's Sound Connect app on your phone.

Each computer or Android phone runs its own copy of audiomux. Sony’s Sound Connect app and Gadgetbridge control the same headset settings.

## Galaxy Buds

Pick the earbuds in the sidebar and press **Connect**, just as with the Sony; audiomux tries the Sony control service and then Samsung's (`2E73A4AD-332D-41FC-90E2-16BEF06523F2`) on its own. For Buds it shows battery per earbud and for the case, the model and firmware build, noise cancelling / ambient / off with the ambient level, and the six equalizer presets. Buds don't share their paired-device list, so the Multipoint and Devices cards are hidden, and they can't be switched off remotely. The Buds Core ignores ambient-level commands, so it gets no level slider. Buds only switch noise modes with both earbuds in, unless "noise controls with one earbud" is on in Galaxy Wearable; audiomux says so when that's why a mode didn't change. The protocol and byte layouts come from [GalaxyBudsClient](https://github.com/timschneeb/GalaxyBudsClient). Buds+, Buds Live and the original Buds use different layouts and aren't supported.

## Why there's no "driver"

The headset doesn't need one. Its audio (A2DP / hands-free) already runs on the Bluetooth drivers built into Windows, macOS and Linux, which is why Sony doesn't ship any. Its settings live behind a separate Sony protocol on an RFCOMM serial channel (service `956C7B26-D49A-4BA8-B03F-B17D393CB6E2`). This app is a client for that protocol. The byte layouts come from the reverse-engineering work in [Gadgetbridge](https://codeberg.org/Freeyourgadget/Gadgetbridge) and [mos9527/SonyHeadphonesClient](https://github.com/mos9527/SonyHeadphonesClient), checked against a real WH-CH720N on firmware 1.1.4. It ignores the noise-control query the docs describe (sub-type `0x15`) and answers `0x17`, so the app asks for both.

## Build and test

The desktop app needs no C compiler or cgo: macOS (AppKit, WebKit, IOBluetooth) and Linux (GTK, WebKitGTK) are reached through [purego](https://github.com/ebitengine/purego), and Windows through [go-webview2](https://github.com/jchv/go-webview2), so the desktop platforms cross-compile from one Linux machine. Packaging needs Go 1.26+, [go-winres](https://github.com/tc-hib/go-winres) (`go install github.com/tc-hib/go-winres@v0.3.3`), `makensis` (NSIS), `zip` and `dpkg-deb`. [rcodesign](https://github.com/indygreg/apple-platform-rs) is optional and ad-hoc signs the Mac app; without a signature, Apple-silicon Macs call a downloaded app "damaged".

```sh
go test ./...   # framing, sequence handshake, a full session against a fake headset, server guards
./build.sh      # writes the Windows installers, Mac zips and Linux .debs to dist/
```

For Android, install Java 17, Gradle 8.13, and the Android SDK (`platforms;android-36`, `build-tools;35.0.0`, `ndk;28.2.13676358`), set `ANDROID_HOME`, and run `sh android/build.sh` on Linux. This builds the Go backend as ARM64 and x86_64 JNI libraries and packages them with Android’s WebView and Bluetooth APIs into `dist/audiomux-1.0.0-android.apk`. Local builds without `ANDROID_KEYSTORE` use a debug key. Publishing requires GitHub Actions secrets `ANDROID_KEYSTORE_B64` (a base64-encoded keystore with alias `audiomux`) and `ANDROID_KEYSTORE_PASSWORD`; CI refuses to publish a debug-signed APK. Keep the keystore backed up: installed copies require the same key for updates.

CI (`.github/workflows/build.yml`) builds Android independently, checks lint, APK signing and 16 KB alignment, then runs an emulator smoke test covering JNI, authenticated API access, the dashboard, settings, and app lifecycle. It also runs `build.sh` on Linux, then tests the packages on Windows (install, upgrade, launch, uninstall) and macOS (signature, launch, plus the `.dmg`s). A push to `main` republishes the **Latest build** prerelease; pushing a `v*` tag whose version matches `VERSION` in `build.sh` (e.g. `v1.0.0-rc.1`) publishes that release.

| File | What it does |
| --- | --- |
| `protocol.go` | Sony frame format, commands, and parsing of replies |
| `buds.go` | The same for Galaxy Buds, plus their session start-up |
| `headset.go` | Connection loop, keepalive, reconnect, ACK/sequence handling |
| `transport_*.go` | Bluetooth RFCOMM per OS: BlueZ sockets, Winsock, IOBluetooth |
| `main.go` | Local HTTP server on a random loopback port (DNS-rebinding and CSRF guards) |
| `android/`, `bridge_android.c` | Android app, BluetoothSocket bridge, APK packaging and emulator smoke test |
| `gui_*.go` | Native window and tray icon per OS (WebView2, WKWebView, WebKitGTK), and the single-instance lock |
| `dashboard.html` | The UI, embedded into the binary; `/?tray` is the tray popup's compact layout |
| `packaging/`, `assets/` | Installer script, Info.plist, .desktop entry, icons |

## Status

- **Windows:** tested end to end against a real WH-CH720N (firmware 1.1.4), including the installer, the native window and the single-instance check. Status, battery, codec, firmware, noise control, EQ and the paired-device list all work.
- **Galaxy Buds:** tested on Windows against a real Buds Core (firmware R410XXU0AYI2): connection, model, firmware, battery, noise modes and EQ presets work. Other Buds models follow GalaxyBudsClient's layouts and haven't been run against hardware.
- **Android:** builds the shared Go protocol engine and native Bluetooth bridge. CI checks launch and API behavior on an emulator; physical headset connections have not been verified on Android.
- **Linux and macOS:** build and pass the same protocol tests, but haven't been run against the headset or shown a window yet. macOS is the least proven. If something fails, the error shows in the dashboard's red banner.
