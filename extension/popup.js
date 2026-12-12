const $ = (id) => document.getElementById(id);
const labelRule = /^[A-Za-z0-9._+-]{1,64}$/;

// px answers GET / on its own port with its instance name. A check for a
// port no longer in the field is dropped, so typing can't show a stale answer.
async function check(port) {
  const show = (text) => Number($("port").value) === port && ($("status").textContent = text);
  try {
    const r = await fetch(`http://127.0.0.1:${port}/`, { cache: "no-store" });
    show(`px instance ${(await r.json()).instance} on 127.0.0.1:${port}`);
  } catch {
    show(`nothing answers on 127.0.0.1:${port}: run px ps, then px start NAME`);
  }
}

chrome.storage.local.get(["on", "port", "label"]).then((s) => {
  s = { on: true, port: 8090, label: "chrome", ...s };
  $("label").value = s.label;
  $("port").value = s.port;
  $("on").checked = s.on;
  onNote();
  check(s.port);
});

$("label").oninput = () => {
  const ok = labelRule.test($("label").value);
  $("label").classList.toggle("bad", !ok);
  $("label-note").textContent = ok
    ? "A new label applies after quitting Chrome (⌘Q) or opening chrome://restart, which restarts every profile."
    : "1 to 64 of A-Z a-z 0-9 . _ + - (no @)";
  if (ok) chrome.storage.local.set({ label: $("label").value });
};
$("port").oninput = () => {
  const port = Number($("port").value);
  if (!Number.isInteger(port) || port < 1 || port > 65535) return;
  chrome.storage.local.set({ port });
  check(port);
};
const onNote = () => ($("on-note").textContent = $("on").checked
  ? "Every request from this Chrome profile goes through px. Untick to browse directly."
  : "Off: this profile browses directly and px sees nothing.");
$("on").onchange = () => { onNote(); chrome.storage.local.set({ on: $("on").checked }); };
