"use strict";
const $ = id => document.getElementById(id);
const el = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text !== undefined) e.textContent = text; return e; };
let spec;
function curl(method, path, body) {
  return `curl -X ${method} "${location.origin}${path}" \\\n  -H "Authorization: Bearer $OPENUPI_KEY"` + (body ? ` \\\n  -H "Content-Type: application/json" \\\n  -d '${JSON.stringify(body)}'` : "");
}
function render(filter) {
  const ops = $("ops"), nav = $("nav");
  ops.replaceChildren(); nav.replaceChildren();
  const byTag = new Map();
  for (const [path, item] of Object.entries(spec.paths)) {
    for (const [m, o] of Object.entries(item)) {
      if (m === "parameters") continue;
      const tag = (o.tags || ["Other"])[0];
      const text = (path + " " + m + " " + (o.summary || "") + " " + (o.description || "") + " " + tag).toLowerCase();
      if (filter && !text.includes(filter)) continue;
      if (!byTag.has(tag)) byTag.set(tag, []);
      byTag.get(tag).push([path, m.toUpperCase(), o]);
    }
  }
  const order = (spec.tags || []).map(t => t.name);
  for (const tag of [...byTag.keys()].sort((a, b) => (order.indexOf(a) + 1 || 99) - (order.indexOf(b) + 1 || 99))) {
    const id = "t-" + tag.toLowerCase();
    const a = el("a", null, tag); a.href = "#" + id; nav.append(a);
    const h = el("h2", null, tag); h.id = id; ops.append(h);
    for (const [path, method, o] of byTag.get(tag)) {
      const d = el("details", "op"), s = el("summary");
      s.append(el("span", "m " + method, method), el("span", "path", path), el("span", "sum", o.summary || ""));
      d.append(s);
      if (o.description) d.append(el("p", "muted", o.description));
      const params = [...(spec.paths[path].parameters || []), ...(o.parameters || [])];
      const ex = o.requestBody && o.requestBody.content && o.requestBody.content["application/json"] && o.requestBody.content["application/json"].example;
      d.append(el("pre", null, curl(method, path.replace(/\{(\w+)\}/g, ":$1"), ex)));
      // Try it: path parameters, an optional body, and Send with the test key.
      const inputs = {};
      for (const p of params.filter(p => p.in === "path" || p.in === "query")) {
        const l = el("label", null, p.name + (p.in === "query" ? " (query, optional)" : "")); const i = el("input"); inputs[p.name] = [i, p.in]; l.append(i); d.append(l);
      }
      let bodyBox = null;
      if (method === "POST") { const l = el("label", null, "Body (JSON)"); bodyBox = el("textarea"); bodyBox.value = ex ? JSON.stringify(ex, null, 2) : "{}"; l.append(bodyBox); d.append(l); }
      const send = el("button", null, "Send"); send.type = "button";
      const out = el("pre", null, ""); out.hidden = true;
      send.onclick = async () => {
        const key = $("key").value.trim();
        out.hidden = false;
        if (!/^(gk|rk)_test_/.test(key)) { out.textContent = "Paste a test key (gk_test_… or rk_test_…) at the top first."; return; }
        let url = path, query = new URLSearchParams();
        for (const [name, [i, where]] of Object.entries(inputs)) {
          if (where === "path") url = url.replace("{" + name + "}", encodeURIComponent(i.value.trim()));
          else if (i.value.trim()) query.set(name, i.value.trim());
        }
        if (query.toString()) url += "?" + query;
        let body;
        if (bodyBox) { try { body = JSON.stringify(JSON.parse(bodyBox.value || "{}")); } catch (e) { out.textContent = "The body is not valid JSON."; return; } }
        try {
          const r = await fetch(url, { method, headers: { "Authorization": "Bearer " + key, ...(body ? { "Content-Type": "application/json" } : {}) }, body, cache: "no-store" });
          const type = r.headers.get("Content-Type") || "", text = /json/.test(type) ? JSON.stringify(await r.json(), null, 2) : "(" + type + ", " + (await r.blob()).size + " bytes)";
          out.textContent = r.status + " " + r.statusText + "\n" + text;
        } catch (e) { out.textContent = "The request did not get an answer: " + e.message; }
      };
      d.append(send, out);
      ops.append(d);
    }
  }
  if (!byTag.size) ops.append(el("p", "muted", "Nothing matches."));
}
fetch("/openapi.json").then(r => r.json()).then(j => { spec = j; $("desc").textContent = j.info.description; render(""); });
let searchTimer = 0;
$("q").oninput = () => { clearTimeout(searchTimer); searchTimer = setTimeout(() => render($("q").value.trim().toLowerCase()), 150); };
