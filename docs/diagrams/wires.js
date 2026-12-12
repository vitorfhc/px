// Draws arrows between cards once fonts have settled the layout.
// wire(from, side, to, side, {label, at, color, both, dash, dy1, dy2})
function drawWires(wires) {
  const shot = document.getElementById("shot");
  const box = shot.getBoundingClientRect();
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("class", "wires");
  svg.setAttribute("width", box.width);
  svg.setAttribute("height", box.height);
  svg.innerHTML = `<defs>
    <marker id="a-grey" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#8a93a8"/></marker>
    <marker id="a-purple" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#a78bfa"/></marker>
    <marker id="a-teal" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#5eead4"/></marker>
  </defs>`;
  shot.appendChild(svg);
  const colors = { grey: "#8a93a8", purple: "#a78bfa", teal: "#5eead4" };
  const pt = (id, side, d = 0) => {
    const r = document.getElementById(id).getBoundingClientRect();
    const x = r.left - box.left, y = r.top - box.top;
    return {
      l: [x, y + r.height / 2 + d, -1, 0], r: [x + r.width, y + r.height / 2 + d, 1, 0],
      t: [x + r.width / 2 + d, y, 0, -1], b: [x + r.width / 2 + d, y + r.height, 0, 1],
    }[side];
  };
  for (const [a, sa, b, sb, o = {}] of wires) {
    const [x1, y1, dx1, dy1] = pt(a, sa, o.d1 || 0), [x2, y2, dx2, dy2] = pt(b, sb, o.d2 || 0);
    const gap = 6, k = Math.max(40, Math.hypot(x2 - x1, y2 - y1) * 0.4);
    const p1 = [x1 + dx1 * gap, y1 + dy1 * gap], p2 = [x2 + dx2 * (gap + 2), y2 + dy2 * (gap + 2)];
    const c = o.color || "grey";
    const path = document.createElementNS("http://www.w3.org/2000/svg", "path");
    path.setAttribute("d", `M${p1} C${p1[0] + dx1 * k},${p1[1] + dy1 * k} ${p2[0] + dx2 * k},${p2[1] + dy2 * k} ${p2}`);
    path.setAttribute("fill", "none");
    path.setAttribute("stroke", colors[c]);
    path.setAttribute("stroke-width", o.w || 1.8);
    if (o.dash) path.setAttribute("stroke-dasharray", "5 5");
    path.setAttribute("marker-end", `url(#a-${c})`);
    if (o.both) path.setAttribute("marker-start", `url(#a-${c})`);
    svg.appendChild(path);
    if (o.label) {
      const len = path.getTotalLength(), m = path.getPointAtLength(len * (o.at ?? 0.5));
      const el = document.createElement("div");
      el.className = "wl";
      el.innerHTML = o.label;
      shot.appendChild(el);
      const r = el.getBoundingClientRect();
      el.style.left = `${m.x - r.width / 2 + (o.lx || 0)}px`;
      el.style.top = `${m.y - r.height / 2 + (o.ly || 0)}px`;
    }
  }
}
