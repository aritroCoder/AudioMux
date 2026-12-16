// Run from the project root with Playwright and its Chromium browser installed.
// The page uses the real dashboard assets. No audio device or server is used.
const { chromium } = require("playwright");
const assert = require("node:assert/strict");

const sony = "10:20:30:40:50:6A", buds = "10:20:30:40:50:6B", speaker = "10:20:30:40:50:6C", hyperx = "06:20:30:40:50:6D";
const paired = [
  { address: sony, kind: "sony", name: "WH-CH720N" },
  { address: buds, kind: "galaxy", name: "Buds Core" }
];
const mix = { devices: {} };
const playback = { source: "", platform: "windows", mix };
const self = "pcmember", studio = "macmember";
const broadcast = { self, version: 0, editable: true, groups: [], members: [
  { id: self, name: "PC", platform: "windows", devices: [
    { address: sony, name: "WH-CH720N", kind: "sony", connected: true, control: true },
    { address: buds, name: "Buds Core", kind: "galaxy", connected: true }
  ] },
  { id: studio, name: "Studio Mac", platform: "darwin", address: "00:11:22:33:44:66", devices: [
    { address: speaker, name: "Speaker <u>x</u>", connected: true },
    { address: sony, name: "WH-CH720N", kind: "sony" },
    { address: hyperx, name: "HyperX Cloud Core", connected: true, wired: true }
  ] }
] };

// This computer captures only while its own group is active.
function broadcastPlayback() {
  const mine = broadcast.groups.find(g => g.source === self && g.active);
  playback.source = mine && playback.capture || "";
  playback.outputs = Object.fromEntries((playback.source ? mine.devices : []).map(a =>
    [a, playback.source === "physical" && a === sony ? "Direct" : "Routed"]));
  for (const d of broadcast.members[0].devices) d.route = playback.outputs[d.address];
}
const app = { id: "7:42:Music", name: "Music <app>", output: "speakers" };
const groupCode = "AABBCCDDEEFF-ABCDEFGHIJKLMNOPQRSTUVWXYZ";
let startup = true, staleEdit = false, host = { platform: "windows", arch: "amd64" };
const state = {
  call_output: { platform:"windows", enabled:false },
  bluetooth_sync: { can_host:true, count:0, common:0 },
  ...paired[0], enabled: true, status: "connected", playback, broadcast,
  other_headsets: { [buds]: { ...paired[1], enabled: true, status: "connected" } }
};

async function respond(route) {
  const req = route.request();
  const path = new URL(req.url()).pathname;
  if (path === "/") return route.fulfill({ path: "web/dashboard.html" });
  if (path === "/models.js") return route.fulfill({ path: "web/models.js" });
  if (path === "/icon.svg") return route.fulfill({ path: "assets/icon.svg" });
  if (path === "/api/paired") return route.fulfill({ json: paired });
  if (path === "/api/state") return route.fulfill({ json: state });
  if (path === "/api/settings") return route.fulfill({ json: {start_on_boot:startup, ...host} });
  if (path === "/api/update") return route.fulfill({ json: {version:"1.2.0", channel:"stable"} });
  if (path === "/api/streams") return route.fulfill({ json: {
    apps: [app], outputs: [{ id: "speakers", name: "Speakers" }, { id: "audiomux", name: "AudioMux" }]
  } });
  if (path === "/api/playback") return route.fulfill({ json: playback.platform === "darwin" ? [] :
    playback.platform === "linux" ? [{ id: "audiomux", name: "AudioMux · Virtual output" }] : [
    { id: "virtual", name: "Cable <audio>" }, { id: "physical", name: "Sony" }
  ] });
  if (path === "/api/command") {
    const a = req.postDataJSON();
    if (a.action === "connect") {
      assert.equal(a.address, sony);
      Object.assign(state, { status: "connected", error: "" });
    } else if (a.action === "theme") {
      state.theme = a.theme;
    } else if (a.action === "start_on_boot") {
      startup = a.on;
    } else if (a.action === "hands_free") {
      state.call_output.enabled = a.on;
    } else if (a.action === "group_hands_free") {
      assert.equal(a.address, sony);
      assert.equal(a.code, "local-approval");
      state.call_output.status = a.on ? "active" : "";
    } else if (a.action === "auto_reconnect") {
      state.auto_reconnect = a.on;
    } else if (a.action === "bluetooth_sync") {
      const sync = state.bluetooth_sync;
      if (a.op === "host") Object.assign(sync, { mode:"host", code:groupCode });
      else if (a.op === "join") {
        assert.equal(a.code, groupCode);
        Object.assign(sync, { mode:"join", count:1, common:1 });
        state.remote = true;
      } else {
        assert.equal(a.op, "stop");
        state.bluetooth_sync = { can_host:sync.can_host, count:0, common:0 };
        state.remote = false;
      }
    } else if (a.action === "playback") {
      playback.capture = a.source;
      broadcastPlayback();
    } else if (a.action === "broadcast") {
      if (staleEdit || a.version !== broadcast.version) {
        staleEdit = false;
        return route.fulfill({ status: 400, json: { error: "broadcast subgroups changed on another device" } });
      }
      if (a.op === "save") {
        const g = { ...a.group, devices: [...a.group.devices].sort(), online: true }, i = broadcast.groups.findIndex(x => x.id === g.id);
        assert.ok(g.name && g.source && Array.isArray(g.devices));
        if (i < 0) broadcast.groups.push({ ...g, id: "g" + (broadcast.version + 1) });
        else broadcast.groups[i] = g;
      } else if (a.op === "activate") broadcast.groups.find(g => g.id === a.code).active = a.on;
      else {
        assert.equal(a.op, "delete");
        broadcast.groups = broadcast.groups.filter(g => g.id !== a.code);
      }
      broadcast.version++;
      broadcastPlayback();
    } else if (a.action === "move_stream") {
      assert.equal(a.code, app.id);
      app.output = a.source;
    } else if (a.action === "mix") {
      assert.ok(a.op === "volume" || a.op === "delay");
      (mix.devices[a.address] ||= { volume: 100, delay: 0 })[a.op] = a.level;
    } else throw new Error("Unexpected action " + a.action);
  }
  return route.fulfill({ json: {} });
}

async function run() {
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({ reducedMotion: "reduce" });
    const errors = [];
    page.on("pageerror", e => errors.push(e));
    await page.route("http://localhost/**", respond);
    page.setDefaultTimeout(6000);
    Object.assign(state, { status: "disconnected", auto_reconnect: true, error: "Bluetooth is connected, but headset controls are unavailable." });
    await page.goto("http://localhost/");
    await page.click("#retryControl");
    await page.waitForSelector("#banner", { state: "hidden" });
    assert.equal(state.status, "connected");
    await page.click("#settingsBtn");
    assert.equal(await page.textContent("#prefTitle"), "General");
    assert.equal(await page.locator("#quickTheme").count(), 0);
    assert.deepEqual(await page.locator('[data-panel="general"] h3').allTextContents(), ["Application", "Home", "Connections", "About"]);
    await page.waitForFunction(() => document.querySelector("#aboutPlatform").textContent === "Windows · x64");
    assert.equal(await page.textContent("#aboutVersion"), "Version 1.2.0");
    assert.equal(await page.textContent("#updateStatus"), "AudioMux 1.2.0 is up to date.");
    assert.equal(await page.isVisible("#checkUpdate"), true);
    assert.equal(await page.isVisible("#releaseNotes"), true);
    assert.equal(await page.isVisible("#hfEnabled"), false);
    await page.keyboard.press("/");
    await page.keyboard.type("reconnect");
    assert.equal(await page.isVisible("#autoRe"), true);
    assert.equal(await page.isVisible("#boot"), false);
    await page.fill("#prefSearch", "version");
    assert.equal(await page.isVisible("#aboutVersion"), true);
    assert.equal(await page.isVisible("#autoRe"), false);
    await page.fill("#prefSearch","nothing matches this");
    assert.equal(await page.isVisible("#noSettings"), true);
    await page.keyboard.press("Escape");
    await page.waitForSelector("#boot");
    await page.uncheck("#autoRe");
    await page.click('[data-page="appearance"]');
    await page.click('[data-theme="dark"]');
    await page.waitForFunction(() => document.documentElement.classList.contains("dark"));
    await page.click("#prefReset");
    await page.click("#cancelReset");
    assert.equal(state.theme, "dark");
    await page.click("#prefReset");
    await page.click("#applyReset");
    await page.waitForFunction(() => primary.theme === "" && primary.auto_reconnect && primary.call_output.enabled);
    assert.equal(startup, false);
    await page.keyboard.press("Escape");
    await page.waitForSelector("#settings", {state:"hidden"});
    await page.click("#settingsBtn");
    assert.deepEqual(await page.locator("#prefNav button").allTextContents(),
      ["General", "Appearance", "Playback", "Bluetooth sync", "Blocked devices"]);
    assert.match(await page.textContent("#syncLock"), /Approve hands-free mode on that computer/);
    await page.click('[data-page="sync"]');
    assert.match(await page.textContent("#syncStatus"), /Have AudioMux installed on multiple devices\? Sync them here\./);
    await page.click("#hostSync");
    await page.click("#revealSync");
    assert.equal(await page.inputValue("#syncCode"), groupCode);
    assert.equal(await page.isEditable("#syncCode"), false);
    await page.click('[data-page="general"]');
    assert.equal(await page.inputValue("#syncCode"), "");
    await page.click('[data-page="sync"]');
    assert.equal(await page.isVisible("#syncCode"), false);
    await page.click("#done");
    await page.click("#settingsBtn");
    await page.click('[data-page="sync"]');
    assert.equal(await page.isVisible("#syncCode"), false);
    await page.click("#endSync");
    await page.waitForSelector("#joinSync");
    state.bluetooth_sync.can_host = false;
    await page.evaluate(() => poll());
    await page.waitForSelector("#hostSync", { state: "hidden" });
    await page.fill("#syncCode", groupCode);
    await page.click('[data-page="blocked"]');
    await page.click('[data-page="sync"]');
    await page.evaluate(() => poll());
    assert.equal(await page.inputValue("#syncCode"), groupCode);
    await page.click("#joinSync");
    await page.waitForFunction(() => document.querySelector("#syncStatus").textContent.includes("2 devices linked · 1 of 2 headsets synced"));
    await page.click("#done");
    assert.match(await page.textContent("#linkState"), /Synced/);
    assert.equal(await page.isVisible("#powerBtn"), false);
    assert.equal(await page.isVisible("#pairBtn"), false);
    state.lock = state.local = "00:11:22:33:44:55";
    Object.assign(state.call_output, { platform:"darwin", approval:"local-approval" });
    await page.evaluate(() => poll());
    assert.equal(await page.textContent("#groupCallAction"), "Allow microphone");
    await page.click("#groupCallAction");
    await page.waitForFunction(() => document.querySelector("#groupCallAction").textContent === "Use stereo");
    await page.click("#groupCallAction");
    await page.waitForFunction(() => !primary.call_output.status);
    assert.equal(state.call_output.enabled, true);
    assert.equal(state.lock, state.local);
    delete state.lock;
    delete state.local;
    state.call_output = {platform:"windows", enabled:true};
    await page.evaluate(() => poll());
    await page.waitForSelector("#groupCall", {state:"hidden"});
    await page.click("#settingsBtn");
    await page.click('[data-page="sync"]');
    await page.click("#endSync");
    await page.waitForSelector("#joinSync");
    assert.equal(await page.inputValue("#syncCode"), "");
    await page.click('[data-page="playback"]');
    assert.equal(await page.isVisible("#hfEnabled"), true);
    assert.equal(await page.locator("[data-mix-mode], [data-mix=include]").count(), 0);
    await page.selectOption("#routeSource", "virtual");
    await page.click("#startRoute");
    await page.waitForSelector("#clearRoute");
    assert.equal(await page.locator("#routeSource audio").count(), 0);
    assert.equal(playback.source, "", "captured without an active group");
    assert.match(await page.textContent("#routeHint"), /Create a broadcast subgroup/);
    await page.click("#showGroups");
    await page.waitForSelector("#groupsView");
    assert.equal(await page.isVisible("#controls"), false);
    assert.equal(await page.locator("#mapNodes u").count(), 0);
    // Pinching zooms around the fingers' midpoint; lifting one finger carries on panning.
    const mapBox = await page.locator("#map").boundingBox(), cdp = await page.context().newCDPSession(page);
    const touch = (type, ...points) => cdp.send("Input.dispatchTouchEvent", { type, touchPoints: points.map(([x, y, id], i) => ({ x: mapBox.x + x, y: mapBox.y + y, id: id ?? i })) });
    const mapView = () => page.evaluate(() => ({ ...mapT })), mid = mapBox.width / 2, low = mapBox.height - 20;
    const fitted = await mapView();
    await touch("touchStart", [mid - 40, low], [mid + 40, low]);
    await touch("touchMove", [mid - 80, low], [mid + 80, low]);
    const pinched = await mapView();
    assert.ok(Math.abs(pinched.s / fitted.s - 2) < 1e-6, "pinch zoom " + JSON.stringify([fitted, pinched]));
    assert.ok(Math.abs((mid - pinched.x) / pinched.s - (mid - fitted.x) / fitted.s) < 1e-6, "pinch keeps its midpoint");
    await touch("touchEnd", [mid + 80, low, 1]);
    await touch("touchMove", [mid - 50, low]);
    await touch("touchEnd", [mid - 50, low]);
    const panned = await mapView();
    assert.equal(panned.s, pinched.s);
    assert.equal(panned.x, pinched.x + 30);
    assert.equal(await page.locator("#map.panning").count(), 0);
    await page.click("#zoomFit");
    for (const name of ["PC", "Studio Mac", "WH-CH720N", "Buds Core", "Speaker <u>x</u>", "HyperX Cloud Core"])
      assert.equal(await page.locator("#mapNodes .node b", { hasText: name }).count(), 1, name);
    assert.equal(await page.locator('[data-device="' + speaker + '"] .tags').textContent(), "Not lockable");
    // A wired headset's address is made up, so only its name shows.
    assert.equal(await page.locator('[data-device="' + hyperx + '"] .tags').textContent(), "Wired");
    assert.equal(await page.locator('[data-device="' + hyperx + '"] .menu code').count(), 0);
    await page.click('#mapNodes .plus[data-new="' + self + '"]');
    // Android's Back closes the editor, then the groups view, then has nothing left to close.
    await page.evaluate(() => backStep()());
    assert.equal(await page.isVisible("#groupEditor"), false);
    assert.equal(await page.isVisible("#groupsView"), true);
    await page.evaluate(() => backStep()());
    assert.equal(await page.isVisible("#groupsView"), false);
    assert.equal(await page.evaluate(() => backStep()), undefined);
    await page.click("#groupsBtn");
    await page.click('#mapNodes .plus[data-new="' + self + '"]');
    assert.equal(await page.inputValue("#groupSource"), self);
    assert.match(await page.textContent("#groupSourceNote"), /Audio source for groups.*this computer/);
    await page.fill("#groupName", "Desk");
    await page.check('#groupDevices input[value="' + sony + '"]');
    await page.check('#groupDevices input[value="' + buds + '"]');
    await page.click("#saveGroup");
    await page.waitForSelector("#groupEditor", { state: "hidden" });
    assert.deepEqual(broadcast.groups[0].devices, [sony, buds]);
    assert.equal(playback.source, "virtual");
    await page.waitForFunction(() => document.querySelectorAll("#mapLinks path.use").length === 3);
    await page.fill("#mapFind", "buds");
    assert.equal(await page.locator("#mapNodes .node.hit").count(), 1);
    assert.match(await page.locator("#mapNodes .node.hit").textContent(), /Buds Core/);
    await page.fill("#mapFind", "");
    await page.click('[data-plus="' + speaker + '"]');
    await page.click('[data-add="' + speaker + '"]');
    await page.waitForFunction(() => primary.broadcast.groups[0].devices.length === 3);
    assert.match(await page.locator('[data-device="' + speaker + '"] small').first().textContent(), /On Studio Mac · Connect it to this computer/);
    // A newer Studio Mac can carry the speaker, so it stays there and waits for the stream.
    const studioMember = broadcast.members[1], speakerText = text => page.waitForFunction(([a, t]) =>
      document.querySelector('[data-device="' + a + '"] small')?.textContent.includes(t), [speaker, text]);
    studioMember.audio = broadcast.members[0].audio = 1;
    await speakerText("On Studio Mac · Choose an audio source on this computer");
    broadcast.members[0].capture = true;
    await speakerText("On Studio Mac · Waiting for audio from this computer");
    delete broadcast.members[0].capture;
    delete broadcast.members[0].audio;
    // It carries the speaker and plays this computer's stream.
    Object.assign(studioMember, { audio: 1, links: { g1: "lan" } });
    studioMember.devices[0].route = "Routed";
    await page.waitForFunction(a => document.querySelector('[data-device="' + a + '"] small')?.textContent.includes("via Studio Mac · LAN"), speaker);
    for (const key of ["audio", "links"]) delete studioMember[key];
    delete studioMember.devices[0].route;
    await page.click("#newGroup");
    assert.deepEqual(await page.locator("#groupSource option").allTextContents(), ["Studio Mac"]);
    assert.match(await page.textContent("#groupSourceNote"), /Audio source for groups.*Studio Mac/);
    assert.equal(await page.isDisabled('#groupDevices input[value="' + sony + '"]'), true);
    await page.click("#cancelGroup");
    // An edit based on an old plan is refused and the switch flips back.
    staleEdit = true;
    await page.click('[data-activate="g1"]');
    await page.waitForFunction(() => document.querySelector("#toast").textContent.includes("changed on another device"));
    assert.equal(await page.isChecked('[data-activate="g1"]'), true);
    await page.uncheck('[data-activate="g1"]');
    await page.waitForFunction(() => !primary.broadcast.groups[0].active);
    assert.equal(playback.source, "");
    await page.waitForFunction(() => !document.querySelector("#mapLinks path.use"));
    await page.check('[data-activate="g1"]');
    await page.waitForFunction(() => primary.playback.source === "virtual");
    Object.assign(state, { hold: "Desk", lock: "00:11:22:33:44:55", local: "00:11:22:33:44:55",
      devices: [{ mac: "00:11:22:33:44:55", name: "PC", connected: true, playing: true }, { mac: "00:11:22:33:44:77", name: "Phone", connected: true }] });
    await page.click('#paired .pick[data-addr="' + sony + '"]');
    await page.waitForSelector("#routeBanner");
    assert.match(await page.textContent("#routeSummary"), /Broadcasting “Desk”/);
    await page.waitForFunction(() => document.querySelector("#policy").textContent.includes("Held by the broadcast subgroup “Desk”"));
    assert.equal(await page.locator('#devices [data-act="play_here"], #devices [data-act="lock"]').count(), 0);
    await page.click("#devices [data-groups]");
    await page.waitForSelector("#groupsView");
    for (const key of ["hold", "lock", "local", "devices"]) delete state[key];
    await page.click("#settingsBtn");
    await page.click('[data-page="playback"]');
    const row = page.locator('[data-output="' + buds + '"]');
    await row.locator('[data-mix="volume"]').press("ArrowLeft");
    await page.waitForFunction(a => primary.playback.mix.devices[a]?.volume === 99, buds);
    await row.locator('[data-mix="delay"]').press("ArrowRight");
    await page.waitForFunction(a => primary.playback.mix.devices[a]?.delay === 5, buds);
    assert.equal(mix.devices[sony], undefined);
    for (const width of [320, 390, 760, 1150, 1450]) {
      await page.setViewportSize({ width, height: 850 });
      if (width >= 1150) {
        const ratio = await page.evaluate(() => document.querySelector("#settings").getBoundingClientRect().width / innerWidth);
        assert.ok(ratio < 0.82, "settings modal fills the window: " + ratio);
      }
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), 0);
      assert.equal(await page.evaluate(() => {
        const box = document.querySelector("#prefScroll");
        return box.scrollWidth - box.clientWidth;
      }), 0);
    }
    await page.selectOption("#routeSource", "physical");
    await page.evaluate(() => poll());
    assert.equal(await page.inputValue("#routeSource"), "physical");
    await page.click("#startRoute");
    await page.waitForFunction(() => primary.playback.source === "physical");
    assert.equal(await page.locator('[data-output="' + sony + '"] .mixTrim').isVisible(), false);
    await page.setViewportSize({ width: 380, height: 420 });
    await page.goto("http://localhost/?tray");
    await page.click("#trayStop");
    await page.waitForFunction(() => primary.playback?.source === "");
    assert.equal(broadcast.groups[0].active, false);
    playback.platform = "linux";
    await page.setViewportSize({ width: 850, height: 950 });
    await page.goto("http://localhost/");
    await page.click("#groupsBtn");
    await page.check('[data-activate="g1"]');
    await page.click("#settingsBtn");
    await page.click('[data-page="playback"]');
    await page.selectOption("#routeSource", "audiomux");
    await page.click("#startRoute");
    await page.click("#appRouting summary");
    await page.selectOption("#routeApps select", "audiomux");
    await page.waitForFunction(() => document.querySelector("#routeApps option[selected]")?.value === "audiomux");
    assert.equal(app.output, "audiomux");
    assert.equal(await page.locator("#routeApps app").count(), 0);
    await page.click("#clearRoute");
    await page.waitForFunction(() => !primary.playback.source);
    assert.equal(await page.locator("#appRouting").isVisible(), false);
    await page.click("#done");
    await page.click('[data-edit="g1"]');
    page.once("dialog", d => d.accept());
    await page.click("#deleteGroup");
    await page.waitForFunction(() => !primary.broadcast.groups.length);
    await page.waitForSelector('#mapNodes [data-key="first"]');
    playback.platform = "darwin";
    await page.goto("http://localhost/");
    await page.click("#settingsBtn");
    await page.click('[data-page="playback"]');
    await page.waitForSelector("#macLoopback");
    assert.equal(await page.isDisabled("#startRoute"), true);
    assert.equal(await page.isVisible("#appMixer"), false);
    assert.equal(await page.textContent("#openSound"), "Audio MIDI Setup");

    // Simulate the Android WebView's onPageFinished adjustments.
    delete state.playback;
    delete state.call_output;
    host = { platform: "android", arch: "arm64" };
    await page.setViewportSize({ width: 360, height: 780 });
    await page.goto("http://localhost/");
    await page.evaluate(() => {
      document.querySelector("#androidOutput").hidden = false;
      document.querySelector("#boot").closest(".opt").hidden = true;
    });
    // Phones switch sections from the bottom tab bar, which stays usable while Settings is open.
    const tab = name => '.tabbar [data-tab="' + name + '"]', current = name => page.getAttribute(tab(name), "aria-current");
    assert.equal(await page.isVisible("#settingsBtn"), false);
    assert.equal(await current("home"), "page");
    await page.click(tab("groups"));
    assert.equal(await page.isVisible("#groupsView"), true);
    assert.equal(await current("groups"), "page");
    await page.click(tab("settings"));
    assert.equal(await current("settings"), "page");
    assert.equal(await page.evaluate(() => document.querySelector("#settings").matches(":modal")), false);
    assert.equal(await page.isVisible("#boot"), false);
    assert.equal(await page.isVisible("#hfEnabled"), false);
    assert.equal(await page.locator("#mobileOutputLabel").count(), 0);
    // Settings pages are tabs that scroll sideways.
    assert.ok(await page.evaluate(() => { const n = document.querySelector("#prefNav"); return n.scrollWidth > n.clientWidth; }), "settings tabs scroll sideways");
    await page.click('#prefNav [data-page="playback"]');
    assert.equal(await page.getAttribute('#prefNav [data-page="playback"]', "aria-current"), "page");
    assert.equal(await page.isVisible("#androidOutput"), true);
    assert.equal(await page.isVisible("#routeSource"), false);
    await page.fill("#prefSearch", "Windows");
    assert.equal(await page.isVisible("#noSettings"), true);
    assert.equal(await page.locator("#prefNav [aria-current]").count(), 0);
    await page.click('#prefNav [data-page="sync"]');
    assert.equal(await page.isVisible("#joinSync"), true);
    assert.equal(await page.isVisible("#hostSync"), false);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), 0);
    await page.click(tab("home"));
    assert.equal(await page.isVisible("#settings"), false);
    assert.equal(await page.isVisible("#groupsView"), false);
    assert.equal(await current("home"), "page");
    assert.deepEqual(errors, []);
    console.log("Settings navigation, search, restore, sync, playback, tray and Android layout passed");
  } finally {
    await browser.close();
  }
}
run().catch(err => { console.error(err); process.exitCode = 1; });
