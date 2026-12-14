// Run from the project root with Playwright and its Chromium browser installed.
// The page uses the real dashboard assets. No audio device or server is used.
const { chromium } = require("playwright");
const assert = require("node:assert/strict");

const sony = "10:20:30:40:50:6A", buds = "10:20:30:40:50:6B";
const paired = [
  { address: sony, kind: "sony", name: "WH-CH720N" },
  { address: buds, kind: "galaxy", name: "Buds Core" }
];
const mix = { mode: "broadcast", devices: {} };
const playback = { source: "", platform: "windows", mix };
const app = { id: "7:42:Music", name: "Music <app>", output: "speakers" };
const groupCode = "AABBCCDDEEFF-ABCDEFGHIJKLMNOPQRSTUVWXYZ";
let startup = true;
const state = {
  call_output: { platform:"windows", enabled:false },
  bluetooth_sync: { can_host:true, count:0, common:0 },
  ...paired[0], enabled: true, status: "connected", playback,
  other_headsets: { [buds]: { ...paired[1], enabled: true, status: "connected" } }
};

async function respond(route) {
  const req = route.request();
  const path = new URL(req.url()).pathname;
  if (path === "/") return route.fulfill({ path: "dashboard.html" });
  if (path === "/models.js") return route.fulfill({ path: "models.js" });
  if (path === "/api/paired") return route.fulfill({ json: paired });
  if (path === "/api/state") return route.fulfill({ json: state });
  if (path === "/api/settings") return route.fulfill({ json: {start_on_boot:startup} });
  if (path === "/api/streams") return route.fulfill({ json: {
    apps: [app], outputs: [{ id: "speakers", name: "Speakers" }, { id: "audiomux", name: "audiomux" }]
  } });
  if (path === "/api/playback") return route.fulfill({ json: playback.platform === "darwin" ? [] :
    playback.platform === "linux" ? [{ id: "audiomux", name: "audiomux" }] : [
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
      playback.source = a.source;
      playback.outputs = a.source ? { [sony]: a.source === "physical" ? "Direct" : "Routed", [buds]: "Routed" } : {};
    } else if (a.action === "move_stream") {
      assert.equal(a.code, app.id);
      app.output = a.source;
    } else if (a.action === "mix") {
      if (a.op === "mode") Object.assign(mix, { mode: a.mode, target: a.mac, fallback: a.on });
      else {
        const level = mix.devices[a.address] ||= { volume: 100, delay: 0 };
        level[a.op] = a.op === "include" ? a.on : a.level;
      }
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
    assert.deepEqual(await page.locator('[data-panel="general"] h3').allTextContents(), ["Application", "Connections"]);
    assert.equal(await page.isVisible("#hfEnabled"), false);
    await page.keyboard.press("/");
    await page.keyboard.type("reconnect");
    assert.equal(await page.isVisible("#autoRe"), true);
    assert.equal(await page.isVisible("#boot"), false);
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
    assert.equal(await page.isVisible("#hostSync"), false);
    await page.fill("#syncCode", groupCode);
    await page.click('[data-page="blocked"]');
    await page.click('[data-page="sync"]');
    await page.evaluate(() => poll());
    assert.equal(await page.inputValue("#syncCode"), groupCode);
    await page.click("#joinSync");
    await page.waitForFunction(() => document.querySelector("#syncStatus").textContent.includes("1 shared headset"));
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
    await page.selectOption("#routeSource", "virtual");
    await page.click("#startRoute");
    await page.waitForSelector("#routing [data-stop-route]");
    assert.equal(await page.locator("#routeSource audio").count(), 0);
    await page.click('[data-mix-mode="private"]');
    const row = page.locator('[data-output="' + buds + '"]');
    await row.locator('[data-mix="include"]').check();
    await page.waitForFunction(a => primary.playback.mix.devices[a]?.include, buds);
    await row.locator('[data-mix="volume"]').press("ArrowLeft");
    await page.waitForFunction(a => primary.playback.mix.devices[a]?.volume === 99, buds);
    await row.locator('[data-mix="delay"]').press("ArrowRight");
    await page.waitForFunction(a => primary.playback.mix.devices[a]?.delay === 5, buds);
    assert.equal(mix.devices[sony], undefined);
    await page.click('[data-mix-mode="solo"]');
    await page.waitForSelector("#soloTarget");
    assert.equal(mix.target, sony);
    await page.check("#soloFallback");
    await page.waitForFunction(() => primary.playback.mix.fallback);
    assert.equal(await row.locator('[data-mix="include"]').isChecked(), true);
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
    playback.platform = "linux";
    await page.setViewportSize({ width: 850, height: 950 });
    await page.goto("http://localhost/");
    await page.click("#settingsBtn");
    await page.click('[data-page="playback"]');
    await page.click("#startRoute");
    await page.click("#appRouting summary");
    await page.selectOption("#routeApps select", "audiomux");
    await page.waitForFunction(() => document.querySelector("#routeApps option[selected]")?.value === "audiomux");
    assert.equal(app.output, "audiomux");
    assert.equal(await page.locator("#routeApps app").count(), 0);
    await page.click("#routing [data-stop-route]");
    await page.waitForFunction(() => !primary.playback.source);
    assert.equal(await page.locator("#appRouting").isVisible(), false);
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
    await page.setViewportSize({ width: 360, height: 780 });
    await page.goto("http://localhost/");
    await page.evaluate(() => {
      document.querySelector("#androidOutput").hidden = false;
      document.querySelector("#boot").closest(".opt").hidden = true;
    });
    await page.click("#settingsBtn");
    assert.equal(await page.isVisible("#boot"), false);
    assert.equal(await page.isVisible("#hfEnabled"), false);
    assert.equal(await page.locator("#mobileOutputLabel").count(), 0);
    await page.selectOption("#prefSelect", "playback");
    assert.equal(await page.isVisible("#androidOutput"), true);
    assert.equal(await page.isVisible("#routeSource"), false);
    await page.fill("#prefSearch", "Windows");
    assert.equal(await page.isVisible("#noSettings"), true);
    await page.selectOption("#prefSelect", "sync");
    assert.equal(await page.isVisible("#joinSync"), true);
    assert.equal(await page.isVisible("#hostSync"), false);
    assert.deepEqual(errors, []);
    console.log("Settings navigation, search, restore, sync, playback, tray and Android layout passed");
  } finally {
    await browser.close();
  }
}
run().catch(err => { console.error(err); process.exitCode = 1; });
