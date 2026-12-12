// On sends every request through px at 127.0.0.1:PORT; off clears the setting.
// With fallback ticked, the profile browses directly while px doesn't answer.
importScripts("names.js");
const defaults = { on: true, port: 8090, fallback: false };
const settings = async () =>
  ({ ...defaults, ...(await chrome.storage.local.get(["on", "port", "fallback"])), label: await savedLabel() });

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
      value: { mode: "fixed_servers", rules: { singleProxy: { scheme: "http", host: "127.0.0.1", port: s.port } } },
      scope: "regular",
    });
  } else {
    // Not {mode: "system"}: that would override another proxy extension.
    await chrome.proxy.settings.clear({ scope: "regular" });
  }
  await chrome.action.setBadgeText({ text: !s.on ? "" : direct ? "DOWN" : "ON" });
  await chrome.action.setTitle({ title: direct ? `px: nothing answers on 127.0.0.1:${s.port}, so this profile browses directly` : "px" });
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
// that failed that way reloads, directly once px is found down. While direct,
// each page load checks whether px is back, and so does the alarm every 30 s.
chrome.webRequest.onErrorOccurred.addListener(async (d) => {
  if (d.error !== "net::ERR_PROXY_CONNECTION_FAILED" || !(await settings()).fallback) return;
  await apply();
  if (direct && d.type === "main_frame" && d.method === "GET" && d.tabId >= 0) chrome.tabs.reload(d.tabId);
}, { urls: ["<all_urls>"] });
chrome.webRequest.onBeforeRequest.addListener(() => { direct && apply(); }, { urls: ["<all_urls>"], types: ["main_frame"] });

// The label is the proxy username. Each request id is answered once, then
// cancelled, so a rejected label can't loop.
const answered = new Set();
chrome.webRequest.onAuthRequired.addListener(
  (d, callback) => {
    settings().then((s) => {
      if (!d.isProxy || d.challenger.host !== "127.0.0.1" || d.challenger.port !== s.port) return callback({});
      if (answered.has(d.requestId)) return callback({ cancel: true });
      answered.add(d.requestId);
      callback({ authCredentials: { username: s.label, password: "px" } });
    });
  },
  { urls: ["<all_urls>"] },
  ["asyncBlocking"],
);
