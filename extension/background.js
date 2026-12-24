// On sends every request through px at 127.0.0.1:8090 with this profile's
// target and label; off clears the setting. With fallback ticked, the
// profile browses directly while px doesn't answer.
importScripts("names.js");
// px names its proxy's port on the control port (connect, below); until it
// has, 8090 is px's default. The old popup's per-profile "port" is dropped.
const defaults = { on: true, proxyPort: 8090, fallback: false, target: "" };
// cyrb53, a 53-bit string hash, in base 36.
const hash = (str) => {
  let h1 = 0xdeadbeef, h2 = 0x41c6ce57;
  for (let i = 0; i < str.length; i++) {
    const c = str.charCodeAt(i);
    h1 = Math.imul(h1 ^ c, 2654435761);
    h2 = Math.imul(h2 ^ c, 1597334677);
  }
  h1 = Math.imul(h1 ^ (h1 >>> 16), 2246822507) ^ Math.imul(h2 ^ (h2 >>> 13), 3266489909);
  h2 = Math.imul(h2 ^ (h2 >>> 16), 2246822507) ^ Math.imul(h1 ^ (h1 >>> 13), 3266489909);
  return (4294967296 * (2097151 & h2) + (h1 >>> 0)).toString(36);
};
const settings = async () => {
  const s = { ...defaults, ...(await chrome.storage.local.get(["on", "proxyPort", "fallback", "target"])) };
  // Chrome caches proxy credentials per proxy host:port and only asks again
  // after a 407, so a new label would never be sent. The proxy's name comes
  // from the target and label (pHASH.localhost always means loopback), so
  // each pair has its own cached credentials and a changed one gets a fresh
  // host. Back to an old pair, its cache holds just that pair.
  const label = await savedLabel();
  return { ...s, port: s.proxyPort, label, host: `p${hash(`${s.target}\0${label}`)}.localhost` };
};
chrome.runtime.onInstalled.addListener(() => chrome.storage.local.remove("port"));

// px answers GET / on its own port with {"px": version, ...}.
async function answers(port) {
  try {
    const r = await fetch(`http://127.0.0.1:${port}/`, { cache: "no-store", signal: AbortSignal.timeout(2000) });
    return "px" in (await r.json());
  } catch {
    return false;
  }
}

let direct = false; // on, with fallback, while px doesn't answer
async function applyNow() {
  const s = await settings();
  direct = s.on && s.fallback && !(await answers(s.port));
  if (s.on && !direct) {
    await chrome.proxy.settings.set({
      value: { mode: "fixed_servers", rules: { singleProxy: { scheme: "http", host: s.host, port: s.port } } },
      scope: "regular",
    });
  } else {
    // Not {mode: "system"}: that would override another proxy extension.
    await chrome.proxy.settings.clear({ scope: "regular" });
  }
  const badge = !s.on ? "" : direct ? "DOWN" : !s.target ? "SET" : "ON";
  await chrome.action.setBadgeText({ text: badge });
  await chrome.action.setTitle({
    title: badge === "DOWN" ? `px: nothing answers on 127.0.0.1:${s.port}, so this profile browses directly`
      : badge === "SET" ? "px: type a target in the popup; until then pages fail" : "px",
  });
  if (s.on && s.fallback) (await chrome.alarms.get("check")) ?? chrome.alarms.create("check", { periodInMinutes: 0.5 });
  else await chrome.alarms.clear("check");
  await report();
}
// One apply at a time; calls made while one waits share it.
let last = Promise.resolve(), next = null;
const apply = () => (next ??= last.then(() => { next = null; return (last = applyNow().catch(console.error)); }));

chrome.storage.onChanged.addListener(apply);
chrome.alarms.onAlarm.addListener((a) => (a.name === "connect" ? connect() : apply()));
apply();

// px's control port, the same whatever port its proxy has. On it px names the
// proxy's port, and px ext reads and changes this profile's settings. Without
// it, as with an older px, everything else works the same.
const controlPort = 8089;
let socket = null, queue = Promise.resolve();
function connect() {
  if (socket) return;
  const s = (socket = new WebSocket(`ws://127.0.0.1:${controlPort}/ext`));
  // One change at a time, so each answer shows its own change.
  s.onmessage = (e) => { queue = queue.then(() => change(JSON.parse(e.data), s)).catch(console.error); };
  s.onclose = () => { socket = null; setTimeout(connect, 1000); };
}
async function change({ id, set, proxyPort }, from) {
  if (!set && !proxyPort) return; // px's ping, which keeps this worker running
  await chrome.storage.local.set(set ?? { proxyPort });
  await apply();
  await report(id, from); // not to a px that started since: it numbers its own changes
}
// A random id that stays when the label changes, so px ext can name the profile.
let profileRead = null;
const profileId = () => (profileRead ??= chrome.storage.local.get("profile").then(async ({ profile }) => {
  if (!profile) await chrome.storage.local.set({ profile: (profile = crypto.randomUUID().slice(0, 4)) });
  return profile;
}));
async function report(id, to = socket) {
  const { on, fallback, target, label } = await settings();
  const state = { id, profile: await profileId(), on, fallback, target, label, badge: await chrome.action.getBadgeText({}) };
  if (to?.readyState === WebSocket.OPEN) to.send(JSON.stringify(state));
}
// Chrome starts no worker by itself when it opens, and stops an idle one, its
// timers with it: these start it.
chrome.runtime.onStartup.addListener(connect);
chrome.alarms.get("connect").then((a) => a ?? chrome.alarms.create("connect", { periodInMinutes: 0.5 }));
connect();

// With fallback, a request px couldn't take checks px again, and a page load
// that failed that way loads again, directly once px is found down. While
// direct, each page load checks whether px is back, and so does the alarm
// every 30 s. The failed URL is loaded, not the tab reloaded: a reload would
// load the page the tab last showed.
chrome.webRequest.onErrorOccurred.addListener(async (d) => {
  if (d.error !== "net::ERR_PROXY_CONNECTION_FAILED" || !(await settings()).fallback) return;
  await apply();
  if (direct && d.type === "main_frame" && d.method === "GET" && d.tabId >= 0) chrome.tabs.update(d.tabId, { url: d.url });
}, { urls: ["<all_urls>"] });
chrome.webRequest.onBeforeRequest.addListener(() => { connect(); direct && apply(); }, { urls: ["<all_urls>"], types: ["main_frame"] });

// The target is the proxy username and the label the password. With no
// target the request is cancelled. Each request id is answered once, then
// cancelled, so a rejected target or label can't loop.
const answered = new Set();
chrome.webRequest.onAuthRequired.addListener(
  (d, callback) => {
    settings().then((s) => {
      if (!d.isProxy || d.challenger.host !== s.host || d.challenger.port !== s.port) return callback({});
      if (!s.target || answered.has(d.requestId)) return callback({ cancel: true });
      answered.add(d.requestId);
      callback({ authCredentials: { username: s.target, password: s.label } });
    });
  },
  { urls: ["<all_urls>"] },
  ["asyncBlocking"],
);
