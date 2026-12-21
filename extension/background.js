// On sends every request through px at 127.0.0.1:8090 with this profile's
// target and label; off clears the setting. With fallback ticked, the
// profile browses directly while px doesn't answer.
importScripts("names.js");
// testPort has no field: gate 4 runs px on another port. The old popup's
// per-profile "port" is dropped, as px listens on 8090 only.
const defaults = { on: true, testPort: 8090, fallback: false, target: "" };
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
  const s = { ...defaults, ...(await chrome.storage.local.get(["on", "testPort", "fallback", "target"])) };
  // Chrome caches proxy credentials per proxy host:port and only asks again
  // after a 407, so a new label would never be sent. The proxy's name comes
  // from the target and label (pHASH.localhost always means loopback), so
  // each pair has its own cached credentials and a changed one gets a fresh
  // host. Back to an old pair, its cache holds just that pair.
  const label = await savedLabel();
  return { ...s, port: s.testPort, label, host: `p${hash(`${s.target}\0${label}`)}.localhost` };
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
}
// One apply at a time; calls made while one waits share it.
let last = Promise.resolve(), next = null;
const apply = () => (next ??= last.then(() => { next = null; return (last = applyNow().catch(console.error)); }));

chrome.storage.onChanged.addListener(apply);
chrome.alarms.onAlarm.addListener(apply);
apply();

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
chrome.webRequest.onBeforeRequest.addListener(() => { direct && apply(); }, { urls: ["<all_urls>"], types: ["main_frame"] });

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
