// On sends every request through px at 127.0.0.1:PORT; off clears the setting.
const defaults = { on: false, port: 8090, label: "chrome" };
const settings = async () => ({ ...defaults, ...(await chrome.storage.local.get(["on", "port", "label"])) });

async function apply() {
  const s = await settings();
  if (s.on) {
    await chrome.proxy.settings.set({
      value: { mode: "fixed_servers", rules: { singleProxy: { scheme: "http", host: "127.0.0.1", port: s.port } } },
      scope: "regular",
    });
  } else {
    // Not {mode: "system"}: that would override another proxy extension.
    await chrome.proxy.settings.clear({ scope: "regular" });
  }
  await chrome.action.setBadgeText({ text: s.on ? "ON" : "" });
}

chrome.storage.onChanged.addListener(apply);
apply();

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
