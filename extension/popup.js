const $ = (id) => document.getElementById(id);
const labelRule = /^[A-Za-z0-9._+-]{1,64}$/;
const targetRule = /^(?!\.\.?$)[A-Za-z0-9._-]{1,64}$/;
let port = 8090;

// px answers GET / with its targets, so the popup can say whether this
// profile's target exists.
async function check() {
  const target = $("target").value;
  const show = (text) => $("target").value === target && ($("status").textContent = text);
  try {
    const r = await fetch(`http://127.0.0.1:${port}/`, { cache: "no-store" });
    const { targets } = await r.json();
    show(!target ? "type a target: px ps lists them"
      : targets.includes(target) ? `px target ${target} on 127.0.0.1:${port}`
      : `px has no target ${target}: px target add ${target}`);
  } catch {
    show(`nothing answers on 127.0.0.1:${port}: run px start`);
  }
}

chrome.storage.local.get(["on", "testPort", "fallback", "target"]).then(async (s) => {
  s = { on: true, testPort: 8090, fallback: false, target: "", ...s };
  port = s.testPort;
  $("label").value = await savedLabel();
  $("target").value = s.target;
  $("on").checked = s.on;
  $("fallback").checked = s.fallback;
  notes();
  check();
});

// Saves a field once it passes its rule; an empty target is saved too.
const field = (id, rule, bad, after) => ($(id).oninput = () => {
  const v = $(id).value, ok = rule.test(v) || (id === "target" && v === "");
  $(id).classList.toggle("bad", !ok);
  $(id + "-note").textContent = ok ? $(id + "-note").dataset.text : bad;
  if (ok) chrome.storage.local.set({ [id]: v }).then(after);
});
for (const id of ["target", "label"]) $(id + "-note").dataset.text = $(id + "-note").textContent;
field("target", targetRule, "1 to 64 of A-Z a-z 0-9 . _ -", check);
field("label", labelRule, "1 to 64 of A-Z a-z 0-9 . _ + - (no @)");
const notes = () => {
  $("on-note").textContent = $("on").checked
    ? "Every request from this Chrome profile goes through px. Untick to browse directly."
    : "Off: this profile browses directly and px sees nothing.";
  $("fallback-note").textContent = $("fallback").checked
    ? "While px doesn't answer, this profile browses directly and px sees nothing (badge DOWN). It goes back through px at the next page load once px answers, or within 30 s."
    : "Off: while px isn't running, pages fail to load instead of going around px.";
};
$("on").onchange = () => { notes(); chrome.storage.local.set({ on: $("on").checked }); };
$("fallback").onchange = () => { notes(); chrome.storage.local.set({ fallback: $("fallback").checked }); };
