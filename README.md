<img src="assets/icon.svg" width="64" height="64" alt="">

# AudioMux: a control app for the Sony WH-CH720N and Galaxy Buds

An app for Windows, macOS, Linux and Android that talks to the headset the way Sony's phone app does. Galaxy Buds (Buds Pro and newer: Buds2, Buds2 Pro, Buds FE, Buds Core, Buds3 and so on) get a smaller set of controls; see [Galaxy Buds](#galaxy-buds). For the Sony it shows:

- connection status, battery, codec, firmware and which device is playing
- noise cancelling / ambient sound (with level and focus on voice)
- the equalizer: presets, plus the 5 bands and Clear Bass
- **every device paired to the headset**, including which ones are connected and which one is playing. You can connect, disconnect, switch playback, forget a device, or put the headset into pairing mode, all from whichever computer you're on. See [Locks and blocks](#locks-and-blocks) to keep other devices from taking over.

## Install

Pair the headset in your system's Bluetooth settings first, then download the package for your device from the [Releases](https://github.com/aritroCoder/AudioMux/releases) page (or build desktop packages with `./build.sh`, Android with `sh android/build.sh`):

| Device | Package | How |
| --- | --- | --- |
| Windows | `audiomux-Setup-0.0.1-x64.exe` (`-arm64` for ARM PCs) | Run it. Installs for your user only (no admin prompt), adds Start menu and desktop shortcuts. Uninstall from Settings → Apps. |
| Mac with Apple silicon | `audiomux-0.0.1-macos-arm64.dmg` (`-x64` for Intel; or the `.zip`) | Open it and drag **AudioMux** to Applications. |
| Android 8.0+ (ARM64 phones and x86_64 devices) | `audiomux-0.0.1-android.apk` | Download the APK, allow installation from your browser or file manager, then open **AudioMux** and allow **Nearby devices**. |
| Linux (Debian/Ubuntu) | `audiomux_0.0.1_amd64.deb` (`_arm64`) | `sudo apt install ./audiomux_0.0.1_amd64.deb`, then open **AudioMux** from your app menu. |

Open the app, pick the headset in the sidebar and press **Connect**. The sidebar decides what's supported from the control services each device advertises (the service list your OS cached when you paired it), never from its name, which anyone can change. Galaxy Buds are also checked by model number once connected. The main dashboard shows a rotating 3D illustration of the selected headset, even offline. Drag to turn it or press pause. If no supported headset is paired, choose a model from the preview menu. The illustrations represent device families and may differ in finish and detail. Rotation starts paused if your system requests reduced motion.

On Windows, macOS and Linux, select another supported headset and press **Connect** to keep both connected. The sidebar shows each headset’s status and battery. Select one in the sidebar or tray to control it. Each headset keeps its own playback lock and source blocks. Desktop builds can also [share playback](#shared-playback) across connected headsets. By default your operating system chooses the audio output.

The desktop app remembers which headsets to connect at startup. **Disconnect** or **Block** removes only that headset from the startup list. **Auto-reconnect** controls retries for all headsets after a dropped connection. Android controls one headset at a time.

Open **Settings** and choose a category in the sidebar, or from the tabs along the top on a phone, where **Home**, **Groups** and **Settings** sit in the bar at the bottom of the screen. Press **/** to search. **Esc** clears a search or closes Settings. Changes save as you make them. **Restore device defaults** asks for confirmation and lists the preferences it will reset. Pairings, Bluetooth groups, blocks and playback routing stay unchanged.

In **Settings → Appearance**, choose **Dune** for warm light colors, **Eclipse** for dark indigo, or **System** to follow your device. **General** also lets you start the desktop app in the background when you sign in. Opening it again brings the existing window forward instead of starting a second copy, since only one copy can hold the headset's control channel.

Home hides the **Equalizer** until you turn on **Settings → General → Show equalizer**. On Sony headsets, drag the points on the **Equalizer** curve up or down, or focus a point and use the arrow keys. Adjust **Clear Bass** separately. In **Multipoint**, open a device’s **…** menu for its Bluetooth address and the available connection and pairing actions. Select **Locked** to unlock playback.

On desktop, the app also puts an icon in the notification area (the menu bar on macOS). Clicking it opens quick controls: battery, noise cancelling / ambient sound, multipoint devices, **Play here**, and Quit. While the icon is there, closing the main window keeps the app running in the background; use **Quit** in the popup (or ⌘Q on macOS) to exit. On Linux the icon needs a panel that supports StatusNotifierItem (KDE, XFCE, Cinnamon, waybar, or GNOME with the AppIndicator extension, which Ubuntu ships). Without one, closing the window quits as before.

### Bluetooth sync

Use **Settings → Bluetooth sync** when AudioMux is installed on more than one device and those copies should stay in sync. Sync is optional. It uses a direct Bluetooth Classic connection between apps and works without Wi-Fi, an internet connection or an account. The apps exchange status, commands and [broadcast subgroups](#broadcast-subgroups). Group audio can also travel between computers, as described under [Audio between computers](#audio-between-computers).

1. Choose a Windows, macOS or Linux computer to host the group. Pair each other computer or Android phone with it in the system Bluetooth settings. Keep the host running and in Bluetooth range.
2. On the host, select **Create group**, then **Show code**. On each other device, enter that private code and select **Join group**. Android stays in the group after you leave the app (see [Platform notes](#platform-notes)).
3. A headset that one member controls syncs automatically to every other member that has it paired, even if that member has no Bluetooth connection to it. Press **Connect** to control a headset that no member controls yet. The group works without shared headsets. AudioMux matches Bluetooth addresses automatically. The host can relay controls for two members even if it doesn't use their headset itself.
4. Look for **Synced** on a headset controlled by another member. A paired headset that is connected only to other members shows **In use elsewhere** until one of them controls it. Use **Disconnect** to stop participating for that headset here until no member controls it. **Leave group** removes this installation. **End group** on the host revokes the code for everyone.

When the group is online, updated apps take turns opening each headset’s control channel. If an attempt fails, another member can try while the first waits. Once one member connects, the others use that connection. Different headsets can connect in parallel. A joining device waits briefly at startup for its group before trying independently if the host is unavailable.

**Bluetooth connected but controls unavailable on Windows?** The headset can accept audio while refusing control requests. AudioMux retries automatically when auto-reconnect is on. Select **Retry now** to skip the wait. An app outside the group, such as Sony Sound Connect, may keep a control session open. AudioMux cannot force that app to release it. Close the other app and retry. If controls still fail, turn the headset off and back on.

**Trust the group members.** The code is a reusable group key saved in local app settings. Anyone with it in Bluetooth range may be able to join. End the group and create a new one if the code is exposed. The host relays shared headset details, including Sony's paired sources. The current controller's source blocks replace the other participants' saved blocks for that headset, including when the list is empty. Those changes remain after leaving. Each member also shares its device name and the names and addresses of its paired audio devices, for the Groups map. Joining replaces this device's broadcast subgroups with the host's. Leaving keeps only the subgroups this computer plays.

- **Shared controls** include battery, codec, noise control and EQ where supported. For Sony, members can also switch playback, connect or disconnect sources, lock media and edit source blocks. A group lock requires approval on the playing computer before it can start hands-free audio. Power off, pairing mode and forgetting a source require the controlling app.
- **Local choices** include blocking a headset, auto-reconnect, appearance, hands-free settings, the capture source and device levels.
- **If a connection drops**, AudioMux clears the mirrored state. With auto-reconnect enabled it tries to control the headset directly. Locks belong to a live headset session and do not transfer. The group reconnects automatically when the host is reachable again. If multiple members have a direct control link, the host wins, followed by the earliest linked member.

### Broadcast subgroups

Select **Groups** in the sidebar to see every computer in your [Bluetooth group](#bluetooth-sync), the audio devices each one has paired, and how they connect. A device paired with several members appears once. Without sync, the map shows this computer only.

A broadcast subgroup plays one computer's audio on a set of audio devices. Subgroups live inside your Bluetooth group, so they are named differently from it. Select **New subgroup**, or **+** on a computer or device, then name the subgroup, choose the computer it **Plays from** and check its devices. A device can be paired with any member, not only the source. Each computer can play one subgroup and each device can belong to one subgroup. Create as many subgroups as you need, and turn each one on or off with its switch.

| Link | Meaning |
| --- | --- |
| Green | In use: the device plays the group's audio or is locked to its source. |
| Grey | Standby: the group is off, or the device is waiting for audio or a connection. |
| Dashed | Offline: the source or the device is out of reach. |

While a group is active, its devices are held for the computer that plays them, which is the source or the member that [carries](#audio-between-computers) them:

- **Sony headsets** lock media playback to that computer, even when another member controls the headset. A headset is never asked to connect to the source, since a multipoint headset would drop another phone or computer to make room. If it's connected only to other members, one of them carries it, or it waits there until one can. **Lock**, **Play here**, blocking the source and disconnecting it are refused until you turn the group off. Turn on **Exclusive** to also disconnect other phones and computers from the headset. The computer controlling the headset always stays connected.
- **Galaxy Buds and other speakers** are labelled **Not lockable**. The source plays to them while they're connected to it, but AudioMux can't stop another device from taking them over.
- Holds lock media only and never start hands-free mode. They survive restarts and reconnects. If the source computer disappears, its devices stay held for 60 seconds, then they're released until it returns.
- The group host keeps the groups. Every edit names the version it was based on, so two dashboards can't silently overwrite each other. While the host is out of reach, members show the last saved groups and editing is paused. Groups need AudioMux updated on every member, including the host.

#### Wired headsets

A headset plugged into a Windows, macOS or Linux computer joins the map as an audio device of that computer, labelled **Wired**. This covers USB headsets, such as the HyperX Cloud Core with its USB sound card, and headphones in the computer's headphone jack, such as the WH-CH720N on its cable. Add it to a subgroup like any other device and set its **Volume** and **Delay** under **Device levels**.

- Only the computer it's plugged into can play it. If that computer is the source, it plays the captured audio directly. Otherwise it [carries](#audio-between-computers) the group's audio from the source. The source needs an audio source chosen for that.
- AudioMux has no controls for a wired headset, so there's no battery, noise control, lock or **Exclusive**. The WH-CH720N works the same way on its cable: it shows up as the headphone jack, not as the Sony.
- A wired headset in a subgroup keeps its place while unplugged, shows as offline, and plays again when you plug it back in. One that isn't in a subgroup disappears when unplugged.
- AudioMux finds USB outputs, and the built-in jack only while it reports headphones. If headphones and speakers share one output (Windows reports it as **Speakers**), it's left out so private audio never falls back to the speakers. On Macs and Linux, where the jack can switch back to the speakers, AudioMux stops playing to it within a couple of seconds of unplugging.

#### Audio between computers

A device doesn't need to be connected to the source. If the source is connected to it, the source plays it. Otherwise a desktop member that is connected to it **carries** it: the source streams its capture to that member, which plays it like a local group. If several members are connected, the one with the lowest member ID carries the device, so every member reaches the same answer. The map shows **Playing from** the source **via** the carrier, with the link in use.

- **Local network first.** When computers share a network, the source serves its group over TCP, using an encrypted TLS 1.3 connection whose identities come from the group code. It accepts only private-network addresses, uncompressed 16-bit stereo, and only for the group it plays. The first time, your OS may ask whether AudioMux can accept incoming network connections. Allow it on private networks.
- **Bluetooth fallback.** While the network stream is unavailable, the carrier asks for the audio over the existing Bluetooth sync link. It arrives compressed (IMA ADPCM at half the sampling rate, about 200 kbps), and the group host relays it between two other members. Sound quality is lower, and a busy radio can drop audio while headsets share it.
- Received audio adds about 120 ms of buffering for network timing, on top of each device's **Delay**. Use **Delay** to align devices on different computers. Android can't carry devices, and members running an older version still need the device connected to the source.
- Carriers are used only while the source has a capture source. Without one, devices stay held for the source itself, and a device connected only to other members waits there, showing **Choose an audio source** on the map. If no member that can carry it is connected, the map shows **Connect it to** the source, for you to do by hand. A carrier needs a playback backend (Windows, macOS or Linux), but no capture source of its own. Any member with the group code can receive the group's audio.

#### Capturing the source's audio

To send one computer's audio to several devices at once, choose a **Sound output to copy** under **Settings → Playback → Audio source for subgroups** on that computer. AudioMux copies it only while that computer's group is active. **Stop** in the banner or tray turns the group off. Sound sent to the selected output can include notifications, meetings and other apps. AudioMux processes the stereo samples locally and saves no audio. Without an audio source chosen, locked Sony headsets still play the computer's own output.

**For private listening use a virtual output.** A physical device chosen as the source still receives sound directly from the OS, regardless of the group, playback lock, volume or mute. AudioMux labels it **Direct** and prevents a second copy from feeding back into it. **Routed** means AudioMux opened a stream to that device. A headset locked to another source is excluded from forwarding. Headsets stay registered in system settings so the audio service can reopen their outputs.

- **Windows.** Choose a stereo playback source. For example, choose the Sony in Windows and in AudioMux to mirror it to the Buds. For independent outputs, install a signed virtual cable such as [VB-CABLE](https://vb-audio.com/Cable/) separately. Choose its stereo playback endpoint (**CABLE Input**) in both places. You can rename it **AudioMux** in Windows Sound. **App volume mixer** opens the Windows controls for routing individual apps to the cable or directly to another output. [WASAPI loopback](https://learn.microsoft.com/en-us/windows/win32/coreaudio/loopback-recording) can miss protected and exclusive-mode streams.
- **Mac.** Install [BlackHole 2ch](https://github.com/ExistentialAudio/BlackHole) separately. Choose it in AudioMux and as the playback device for the system or your audio app. Allow audio input access when prompted. The mixer reads the selected virtual loopback and opens Core Audio queues for matching Bluetooth outputs. It never chooses a physical microphone for sharing. Audio MIDI Setup is also available for configuring native multi-output devices.
- **Linux.** With PipeWire-Pulse or PulseAudio running, AudioMux creates an **AudioMux** stereo output while the group plays. Select it in the system sound panel or open **Route individual apps** to move an active stream. A stream selection lasts for that stream. AudioMux removes the virtual sink when the group stops. Manual builds need libpulse and pactl with JSON support.
- **Android.** Phones can join groups as members and share their paired devices, but can't be a group's source. The Groups map labels them **Member only**. Open **Settings → Playback → Media output** for the Android output switcher or the system volume panel. Multiple simultaneous outputs depend on the phone's system software.

Set **Volume** separately for each routed copy under **Device levels**. To align two devices, play a steady beat and increase **Delay** on the one you hear first. Adjustments range from 0 to 500 ms. AudioMux tracks buffer levels and adjusts the sample rate slightly to correct clock drift. Bluetooth and OS buffering can still introduce audible timing differences.

Switch your apps back to a physical output before quitting or turning the group off. A virtual cable alone sends no sound to the headphones. The installer does not change your default device, install kernel drivers or hide physical endpoints.

Earlier versions shared playback with Broadcast, Private and Solo modes. An active share is kept as an active **Shared playback** group on the same devices. Solo keeps only the preferred headset. On a sync member, the host's groups replace it once the host is updated, so recreate it there.

### Platform notes

- **Windows:** the window uses the WebView2 runtime that ships with Windows 10 and 11. Install the app on Windows itself, not inside WSL, because WSL has no Bluetooth access.
- **macOS:** the app is ad-hoc signed, not notarized, so the first launch is blocked. Open System Settings → Privacy & Security and click **Open Anyway** (or run `xattr -cr /Applications/AudioMux.app`). Then allow Bluetooth access when macOS asks.
- **Android:** pair your headset in Android’s Bluetooth settings first. Uses the same dashboard and Sony/Galaxy Buds protocols as desktop. While a headset is connected or the phone is in a Bluetooth group, AudioMux keeps running after you leave the app and shows an **AudioMux is running** notification (allow notifications on Android 13 and later to see it). **Quit** there disconnects until you open the app again. Desktop sign-in and tray options are not included. Android hides the phone’s Bluetooth MAC, so select the phone explicitly in the headset’s device list to switch playback to it. Release APKs use a persistent signing key so updates install over earlier releases.
- **Linux:** needs BlueZ, GTK 3 and WebKitGTK (the .deb pulls them in). Without WebKitGTK the app opens the dashboard in your browser instead.

Command-line options: `--address AC:80:0A:12:34:56`, `--background` to start in the tray without opening the window, and `--headless` to skip the window and only serve the dashboard at <http://127.0.0.1:8765/> (change the port with `--port`).

## Locks and blocks

- The **Block** icon beside **Connect** or **Disconnect** in the headset panel closes AudioMux’s control connection to the selected headset and stops manual and automatic connection attempts until you unblock it. The headset stays visible. The operating system can still connect to it independently for audio.
- **Block** under **Multipoint** saves a rule for that phone or computer on that Sony headset. While connected, AudioMux tells the headset to disconnect the source, checks the result and retries if it returns. Pairing is preserved. Use **Unblock** on the device card or in **Settings → Blocked devices** for the current headset, even when offline. Unblocking allows future connections without initiating one.
- **Lock** keeps media playback on the selected device while other multipoint devices stay connected. Start playback, then press **Lock** on its card. You can still pair and connect other devices. Press **Locked** to let them take over playback. A lock ends if the target disconnects, the control link drops or the app exits.

AudioMux uses Sony’s fixed playback setting when available and retries if playback moves away. The WH-CH720N [can take calls on either connected device](https://helpguide.sony.net/mdr/2966/v1/en/contents/TP1000784093.html). Calls can interrupt media, and the headset may refuse to switch back until the call ends. On Android the controller address is hidden, so avoid blocking the phone running AudioMux.

Blocks persist locally across restarts. Source blocks are shared only when you enable [Bluetooth sync](#bluetooth-sync) for a common headset. Sony source enforcement acts on connection notifications and checks the device list every second while a rule is active. The headset can accept a connection before reporting it, and may refuse a disconnect during a call. A brief interruption is possible. For protection while AudioMux is closed, use **Forget** to remove pairing or disable Bluetooth on the competing device. Galaxy Buds support blocking the headset only.

### Keeping calls on the locked computer

For Sony headsets, **Settings → Playback → Hands-free during Lock** is on by default on Windows and macOS. It starts automatically when you lock playback from the computer that controls the headset to that same computer. For group locks, approve hands-free mode on the playing computer. If you switch it off, AudioMux remembers your choice across restarts. Check the status under **Multipoint**. The **Hands-free** label on the locked device means the stream opened. A headset can still give another call priority.

- Windows opens a silent, shared [communications output](https://learn.microsoft.com/en-us/windows-hardware/drivers/bluetooth/bluetooth-classic-audio) on the locked headset. This feature leaves the Windows microphone alone.
- A Mac uses the [headset microphone](https://support.apple.com/en-ca/102217) with your permission. AudioMux discards the audio locally and only shares status. If it cannot identify the Sony input by Bluetooth address, it leaves other microphones alone.
- Hands-free mode reduces playback to mono call quality. **Before joining a meeting**, choose **Use stereo** in the tray or turn off **Hands-free during Lock**. The media lock stays in place. Turning off the setting also affects future locks.
- To keep Android phone calls off the headset while using stereo, open the headset’s Bluetooth settings on the phone, disable **Calls** and leave **Audio** enabled if separate switches are available. AudioMux leaves phone settings unchanged.

### Locking playback from another device

Use the same [Bluetooth group](#bluetooth-sync) for Windows to Mac, Mac to Mac, or other group members. Update AudioMux on all participating devices, including the group host. No Wi-Fi or second pairing code is needed.

1. Select **Connect** for the same Sony headset in each app. Start playback on the Mac or Windows PC you want to keep playing.
2. In **Multipoint** on any member, select **Lock** on the playing computer’s card. This locks media immediately.
3. For hands-free mode, open AudioMux on the playing computer, select the headset and choose **Allow microphone** on Mac or **Use hands-free** on Windows. If the option is missing, check **Settings → Playback → Hands-free during Lock** on that computer. Allow microphone access in macOS if prompted.

Approval applies to this lock only. **Use stereo** stops the group’s hands-free stream while keeping the media lock and your saved preference. Unlocking, leaving the group or losing the group connection also stops the stream. A new lock needs fresh approval.

## Galaxy Buds

Pick the earbuds in the sidebar and press **Connect**, just as with the Sony; AudioMux tries the Sony control service and then Samsung's (`2E73A4AD-332D-41FC-90E2-16BEF06523F2`) on its own. For Buds it shows battery per earbud and for the case, the model and firmware build, noise cancelling / ambient / off with the ambient level, and the six equalizer presets. Buds don't share their paired-device list, so the Multipoint panel is hidden, and they can't be switched off remotely. The Buds Core ignores ambient-level commands, so it gets no level slider. Buds only switch noise modes with both earbuds in, unless "noise controls with one earbud" is on in Galaxy Wearable; AudioMux says so when that's why a mode didn't change. The protocol and byte layouts come from [GalaxyBudsClient](https://github.com/timschneeb/GalaxyBudsClient). Buds+, Buds Live and the original Buds use different layouts and aren't supported.

## Bluetooth control and audio routing

Bluetooth control uses the operating system’s existing drivers. Virtual audio routing is optional. AudioMux manages Sony headset settings over a separate RFCOMM serial channel (service `956C7B26-D49A-4BA8-B03F-B17D393CB6E2`). The byte layouts come from the reverse-engineering work in [Gadgetbridge](https://codeberg.org/Freeyourgadget/Gadgetbridge) and [mos9527/SonyHeadphonesClient](https://github.com/mos9527/SonyHeadphonesClient), checked against a real WH-CH720N on firmware 1.1.4. It ignores the noise-control query the docs describe (sub-type `0x15`) and answers `0x17`, so the app asks for both.

## Build and test

The desktop app needs no C compiler or cgo: macOS (AppKit, WebKit, IOBluetooth) and Linux (GTK, WebKitGTK) are reached through [purego](https://github.com/ebitengine/purego), and Windows through [go-webview2](https://github.com/jchv/go-webview2), so the desktop platforms cross-compile from one Linux machine. Packaging needs Go 1.26+, [go-winres](https://github.com/tc-hib/go-winres) (`go install github.com/tc-hib/go-winres@v0.3.3`), `makensis` (NSIS), `zip` and `dpkg-deb`. [rcodesign](https://github.com/indygreg/apple-platform-rs) is optional and ad-hoc signs the Mac app; without a signature, Apple-silicon Macs call a downloaded app "damaged".

```sh
go test -race ./...    # protocol, routing, simulated clock drift, policy and HTTP tests
sh scripts/test-playback.sh  # Linux, isolated PulseAudio sinks and per-app routing
node scripts/test-mixer.cjs  # Dashboard interactions, requires Playwright with Chromium
./build.sh      # writes the Windows installers, Mac zips and Linux .debs to dist/
```

For Android, install Java 17, Gradle 8.13, and the Android SDK (`platforms;android-36`, `build-tools;35.0.0`, `ndk;28.2.13676358`), set `ANDROID_HOME`, and run `sh android/build.sh` on Linux. This builds the Go backend as ARM64 and x86_64 JNI libraries and packages them with Android’s WebView and Bluetooth APIs into `dist/audiomux-0.0.1-android.apk`. Local builds without `ANDROID_KEYSTORE` use a debug key. Publishing requires GitHub Actions secrets `ANDROID_KEYSTORE_B64` (a base64-encoded keystore with alias `audiomux`) and `ANDROID_KEYSTORE_PASSWORD`; CI refuses to publish a debug-signed APK. Keep the keystore backed up: installed copies require the same key for updates.

CI (`.github/workflows/build.yml`) builds Android independently, checks lint, APK signing and 16 KB alignment, then runs an emulator smoke test covering JNI, authenticated API access, the dashboard, settings, and app lifecycle. It also runs `build.sh` on Linux, then tests the packages on Windows (install, upgrade, launch, uninstall) and macOS (signature, launch, plus the `.dmg`s). A push to `main` republishes the **Latest build** prerelease; pushing a `v*` tag whose version matches `VERSION` in `build.sh` (e.g. `v1.0.0-rc.1`) publishes that release.

Installed apps then show it: the dashboard checks GitHub's releases API at most every six hours (or right away with **Check for updates**) and offers an **Update** button when a newer release is out. **Update** downloads this platform's package, checks it against the SHA-256 digest GitHub publishes for the asset, and installs it: Windows runs the installer silently and reopens AudioMux; macOS replaces `AudioMux.app` in place and reopens it (the app's folder must be writable); Linux installs the `.deb` through `pkexec apt-get` after your password, then reopens; Android shows its installer, which asks you to confirm (and, the first time, to allow installs from AudioMux) and closes the app when it's done. **Settings → General → About** shows the version and platform, and its **Updates** row picks the channel: **Stable** offers releases only; **Preview** also offers prereleases (tags with a suffix, the default for prerelease builds). The app reports the tag it was built from, passed to `build.sh` and `android/build.sh` as `RELEASE_TAG`. Builds without a tag, including **Latest build**, are `dev` builds and don't check for updates.

The Go code is one command, `audiomux`, in `cmd/audiomux/`; the dashboard it embeds lives in `web/`.

| Path | What it does |
| --- | --- |
| `cmd/audiomux/protocol.go` | Sony frame format, commands, and parsing of replies |
| `cmd/audiomux/buds.go` | The same for Galaxy Buds, plus their session start-up |
| `cmd/audiomux/headsets.go` | Desktop controller registry, saved connections and per-headset commands |
| `cmd/audiomux/broadcast.go` | Broadcast subgroup plans, member reports, group holds and the source grace period |
| `cmd/audiomux/playback*.go` | Capture and per-device routing, and WASAPI, Core Audio and PipeWire-Pulse adapters |
| `cmd/audiomux/stream.go` | Group audio between computers: codecs, LAN TLS streams, Bluetooth audio frames and resampling |
| `cmd/audiomux/mixer.go` | Per-device gain, delay, clock drift compensation and saved routing choices |
| `cmd/audiomux/headset.go` | Connection loop, keepalive, reconnect, playback lock and ACK/sequence handling |
| `cmd/audiomux/call_output*.go` | Hands-free lock lifecycle, Windows shared output and macOS input |
| `cmd/audiomux/sync*.go` | Bluetooth group pairing, platform listeners, shared headset state and command forwarding |
| `cmd/audiomux/policy.go` | Saved headset and source blocks, automatic disconnection of blocked sources |
| `cmd/audiomux/transport_*.go` | Bluetooth RFCOMM per OS: BlueZ sockets, Winsock, IOBluetooth |
| `cmd/audiomux/main.go` | Local HTTP server on a random loopback port (DNS-rebinding and CSRF guards) |
| `cmd/audiomux/gui_*.go` | Native window and tray icon per OS (WebView2, WKWebView, WebKitGTK), and the single-instance lock |
| `android/`, `cmd/audiomux/bridge_android.c` | Android app, BluetoothSocket bridge, APK packaging and emulator smoke test |
| `web/dashboard.html` | The UI, embedded into the binary; `/?tray` is the tray popup's compact layout |
| `web/models.js` | Offline headset and earbud geometry, rendering and rotation controls |
| `packaging/`, `assets/` | Installer script, Info.plist, .desktop entry, icons. `assets/icon.svg` is the master: the dashboard serves it, Android's adaptive icon redraws it, and `icon.png`, `.ico` and `.icns` are renders of it |
| `scripts/` | Playback and dashboard test harnesses |
| `build.sh`, `.github/workflows/` | Desktop packaging and CI |

## Status

- **Bluetooth sync** has automated tests with three app instances, simulated headset links, and a private D-Bus session for Linux profile registration. Physical Bluetooth connections between apps have not been tested yet.
- **Broadcast subgroups** have automated tests for plan rules, Sony holds, exclusive mode, edits through the host, the grace period and wired headsets, using simulated headsets and links. Audio between computers is tested with simulated audio devices: codecs, LAN streaming over loopback, Bluetooth relay through the host and carrier selection. None of this has been run on real hardware.
- **Windows:** tested end to end against a real WH-CH720N (firmware 1.1.4), including the installer, the native window and the single-instance check. Status, battery, codec, firmware, noise control, EQ and the paired-device list all work.
- **Galaxy Buds:** tested on Windows against a real Buds Core (firmware R410XXU0AYI2): connection, model, firmware, battery, noise modes and EQ presets work. Other Buds models follow GalaxyBudsClient's layouts and haven't been run against hardware.
- **Android:** builds the shared Go protocol engine and native Bluetooth bridge. CI checks launch and API behavior on an emulator; physical headset connections have not been verified on Android.
- **Linux and macOS:** build and pass the same protocol tests, but haven't been run against the headset or shown a window yet. macOS is the least proven. If something fails, the error shows in the dashboard's red banner.
