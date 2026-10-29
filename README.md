<img src="assets/icon.svg" width="64" height="64" alt="">

# audiomux: a desktop control app for the Sony WH-CH720N

A desktop app for Windows, macOS and Linux that talks to the headset the way Sony's phone app does. It shows:

- connection status, battery, codec, firmware and which device is playing
- noise cancelling / ambient sound (with level and focus on voice)
- the equalizer: presets, plus the 5 bands and Clear Bass
- **every device paired to the headset**, including which ones are connected and which one is playing. You can connect, disconnect, switch playback, forget a device, or put the headset into pairing mode, all from whichever computer you're on. **Lock** on the playing device keeps playback there: if another connected device starts playing and the headset jumps to it, audiomux switches it straight back.

## Install

Pair the headset in your system's Bluetooth settings first, then install the package for your computer from `dist/` (build it with `./build.sh` if it isn't there):

| Computer | Package | How |
| --- | --- | --- |
| Windows | `audiomux-Setup-1.0.0-x64.exe` (`-arm64` for ARM PCs) | Run it. Installs for your user only (no admin prompt), adds Start menu and desktop shortcuts. Uninstall from Settings → Apps. |
| Mac with Apple silicon | `audiomux-1.0.0-macos-arm64.zip` (`-x64` for Intel) | Unzip and drag **audiomux** to Applications. |
| Linux (Debian/Ubuntu) | `audiomux_1.0.0_amd64.deb` (`_arm64`) | `sudo apt install ./audiomux_1.0.0_amd64.deb`, then open **audiomux** from your app menu. |

Open the app, pick the headset in the sidebar and press **Connect**. It remembers the headset and reconnects automatically. **Settings** in the sidebar turns that off, picks light, dark or system appearance, and can start the app in the background when you sign in (off by default; it uses the Run registry key on Windows, a LaunchAgent on macOS and an XDG autostart entry on Linux). Opening it again brings the existing window forward instead of starting a second copy, since only one copy can hold the headset's control channel.

The app also puts an icon in the notification area (the menu bar on macOS). Clicking it opens quick controls: battery, noise cancelling / ambient sound, multipoint devices, **Play here**, and Quit. While the icon is there, closing the main window keeps the app running in the background; use **Quit** in the popup (or ⌘Q on macOS) to exit. On Linux the icon needs a panel that supports StatusNotifierItem (KDE, XFCE, Cinnamon, waybar, or GNOME with the AppIndicator extension, which Ubuntu ships). Without one, closing the window quits as before.

### Platform notes

- **Windows:** the window uses the WebView2 runtime that ships with Windows 10 and 11. Install the app on Windows itself, not inside WSL, because WSL has no Bluetooth access.
- **macOS:** the app is ad-hoc signed, not notarized, so the first launch is blocked. Open System Settings → Privacy & Security and click **Open Anyway** (or run `xattr -cr /Applications/audiomux.app`). Then allow Bluetooth access when macOS asks.
- **Linux:** needs BlueZ, GTK 3 and WebKitGTK (the .deb pulls them in). Without WebKitGTK the app opens the dashboard in your browser instead.

Command-line options: `--address AC:80:0A:12:34:56`, `--background` to start in the tray without opening the window, and `--headless` to skip the window and only serve the dashboard at <http://127.0.0.1:8765/> (change the port with `--port`).

## Why the connection keeps dropping

The CH-720N's multipoint mode holds **two** devices at a time. With a phone, a Windows PC and a MacBook all paired, the three keep taking the two slots from each other. The fix is to decide which two stay connected. Use the Devices card to disconnect whichever one you aren't using. Also make sure "Connect to 2 devices simultaneously" is on, in Sony's Sound Connect app on your phone.

Each computer runs its own copy of this app. On the Android phone, use Sony's Sound Connect app (or Gadgetbridge). They control the same settings.

## Why there's no "driver"

The headset doesn't need one. Its audio (A2DP / hands-free) already runs on the Bluetooth drivers built into Windows, macOS and Linux, which is why Sony doesn't ship any. Its settings live behind a separate Sony protocol on an RFCOMM serial channel (service `956C7B26-D49A-4BA8-B03F-B17D393CB6E2`). This app is a client for that protocol. The byte layouts come from the reverse-engineering work in [Gadgetbridge](https://codeberg.org/Freeyourgadget/Gadgetbridge) and [mos9527/SonyHeadphonesClient](https://github.com/mos9527/SonyHeadphonesClient), checked against a real WH-CH720N on firmware 1.1.4. It ignores the noise-control query the docs describe (sub-type `0x15`) and answers `0x17`, so the app asks for both.

## Build and test

There's no C compiler and no cgo: macOS (AppKit, WebKit, IOBluetooth) and Linux (GTK, WebKitGTK) are reached through [purego](https://github.com/ebitengine/purego), and Windows through [go-webview2](https://github.com/jchv/go-webview2), so every platform cross-compiles from one Linux machine. Packaging needs Go 1.26+, [go-winres](https://github.com/tc-hib/go-winres) (`go install github.com/tc-hib/go-winres@v0.3.3`), `makensis` (NSIS), `zip` and `dpkg-deb`. [rcodesign](https://github.com/indygreg/apple-platform-rs) is optional and ad-hoc signs the Mac app; without a signature, Apple-silicon Macs call a downloaded app "damaged".

```sh
go test ./...   # framing, sequence handshake, a full session against a fake headset, server guards
./build.sh      # writes the Windows installers, Mac zips and Linux .debs to dist/
```

| File | What it does |
| --- | --- |
| `protocol.go` | Sony frame format, commands, and parsing of replies |
| `headset.go` | Connection loop, keepalive, reconnect, ACK/sequence handling |
| `transport_*.go` | Bluetooth RFCOMM per OS: BlueZ sockets, Winsock, IOBluetooth |
| `main.go` | Local HTTP server on a random loopback port (DNS-rebinding and CSRF guards) |
| `gui_*.go` | Native window and tray icon per OS (WebView2, WKWebView, WebKitGTK), and the single-instance lock |
| `dashboard.html` | The UI, embedded into the binary; `/?tray` is the tray popup's compact layout |
| `packaging/`, `assets/` | Installer script, Info.plist, .desktop entry, icons |

## Status

- **Windows:** tested end to end against a real WH-CH720N (firmware 1.1.4), including the installer, the native window and the single-instance check. Status, battery, codec, firmware, noise control, EQ and the paired-device list all work.
- **Linux and macOS:** build and pass the same protocol tests, but haven't been run against the headset or shown a window yet. macOS is the least proven. If something fails, the error shows in the dashboard's red banner.
