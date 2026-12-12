// On sends every request through px at 127.0.0.1:8090 with this profile's
// target and label; off clears the setting. With fallback ticked, the
// profile browses directly while px doesn't answer.
importScripts("names.js");
// testPort has no field: gate 4 runs px on another port. The old popup's
// per-profile "port" is dropped, as px listens on 8090 only.
const defaults = { on: true, testPort: 8090, fallback: false, target: "", flip: 0 };
const settings = async () => {
  const s = { ...defaults, ...(await chrome.storage.local.get(["on", "testPort", "fallback", "target", "flip"])) };
  // Chrome caches proxy credentials per proxy host:port and only asks again
  // after a 407, so a new label would never be sent. Each label or target
  // change swaps between two names for the same px, which drops the cache.
  return { ...s, port: s.testPort, label: await savedLabel(), host: s.flip % 2 ? "localhost" : "127.0.0.1" };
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

chrome.storage.onChanged.addListener(async (changes, area) => {
  if (area === "local" && (changes.label || changes.target) && !(changes.flip)) {
    const { flip = 0 } = await chrome.storage.local.get("flip");
    return chrome.storage.local.set({ flip: flip + 1 }); // fires this listener again, which applies
  }
  apply();
});
chrome.alarms.onAlarm.addListener(apply);
apply();

// With fallback, a request px couldn't take checks px again, and a page load
// that failed that way reloads, directly once px is found down. While direct,
// each page load checks whether px is back, and so does the alarm every 30 s.
chrome.webRequest.onErrorOccurred.addListener(async (d) => {
  if (d.error !== "net::ERR_PROXY_CONNECTION_FAILED" || !(await settings()).fallback) return;
  await apply();
  if (direct && d.type === "main_frame" && d.method === "GET" && d.tabId >= 0) chrome.tabs.reload(d.tabId);
}, { urls: ["<all_urls>"] });
chrome.webRequest.onBeforeRequest.addListener(() => { direct && apply(); }, { urls: ["<all_urls>"], types: ["main_frame"] });

// The target is the proxy username and the label the password. With no
// target the request is cancelled. Each request id is answered once, then
// cancelled, so a rejected target or label can't loop.
const answered = new Set();
chrome.webRequest.onAuthRequired.addListener(
  (d, callback) => {
    settings().then((s) => {
      if (!d.isProxy || !["127.0.0.1", "localhost"].includes(d.challenger.host) || d.challenger.port !== s.port) return callback({});
      if (!s.target || answered.has(d.requestId)) return callback({ cancel: true });
      answered.add(d.requestId);
      callback({ authCredentials: { username: s.target, password: s.label } });
    });
  },
  { urls: ["<all_urls>"] },
  ["asyncBlocking"],
);
